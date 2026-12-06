package main

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// Residents are neighbours the owner invites: they may watch cameras and the
// parking tab, nothing else. The list lives in Redis and, because the free Key
// Value can lose data on restart, also in a server-signed backup that the
// owner's browser keeps and hands back after a restart.

const (
	usersRedisKey = "domofon:users"
	pbkdfIter     = 60000
	maxResidents  = 300
)

type Resident struct {
	ID       string `json:"id"`
	Login    string `json:"l"`
	Name     string `json:"n,omitempty"`
	Hash     string `json:"h"`
	Ver      int    `json:"v"`
	Created  int64  `json:"c"`
	Disabled bool   `json:"d,omitempty"`
}

type UsersStore struct {
	mu      sync.RWMutex
	list    []Resident
	rev     int64 // bumps on every change; newer backups win
	loaded  bool
	store   *Store
	signKey []byte
}

var loginRe = regexp.MustCompile(`^[a-z0-9._-]{3,32}$`)

func hashPassword(pw string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	key, _ := pbkdf2.Key(sha256.New, pw, salt, pbkdfIter, 32)
	return base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key)
}

func checkPassword(hash, pw string) bool {
	s, k, ok := strings.Cut(hash, "$")
	if !ok {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(s)
	want, err2 := base64.RawStdEncoding.DecodeString(k)
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, pbkdfIter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash keeps login timing equal whether or not the login exists.
var dummyHash = hashPassword("no-such-user-password")

func randomToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// newPassword returns an easy-to-type password without look-alike characters.
func newPassword() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, 12)
	rand.Read(b)
	out := make([]byte, 0, 14)
	for i, v := range b {
		if i == 4 || i == 8 {
			out = append(out, '-')
		}
		out = append(out, alphabet[int(v)%len(alphabet)])
	}
	return string(out)
}

type usersBlob struct {
	Rev  int64      `json:"rev"`
	List []Resident `json:"list"`
}

func (u *UsersStore) load(ctx context.Context) {
	if u.loaded {
		return
	}
	u.loaded = true
	if u.store.rdb == nil {
		return
	}
	val, err := u.store.rdb.Get(ctx, usersRedisKey).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			u.loaded = false // try again later
		}
		return
	}
	var b usersBlob
	if json.Unmarshal(val, &b) == nil {
		u.list, u.rev = b.List, b.Rev
	}
}

func (u *UsersStore) save() {
	blob, _ := json.Marshal(usersBlob{Rev: u.rev, List: u.list})
	if u.store.rdb == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := u.store.rdb.Set(ctx, usersRedisKey, blob, 0).Err(); err != nil {
		slog.Warn("users save failed", "err", err)
	}
}

func (u *UsersStore) List(ctx context.Context) ([]Resident, int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	out := append([]Resident(nil), u.list...)
	sort.Slice(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out, u.rev
}

func (u *UsersStore) Get(ctx context.Context, id string) (Resident, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	for _, r := range u.list {
		if r.ID == id {
			return r, true
		}
	}
	return Resident{}, false
}

// Authenticate checks a resident login; always spends the same hashing time.
func (u *UsersStore) Authenticate(ctx context.Context, login, pw string) (Resident, bool) {
	login = strings.ToLower(strings.TrimSpace(login))
	u.mu.Lock()
	u.load(ctx)
	var found *Resident
	for i := range u.list {
		if u.list[i].Login == login {
			r := u.list[i]
			found = &r
		}
	}
	u.mu.Unlock()
	if found == nil {
		checkPassword(dummyHash, pw)
		return Resident{}, false
	}
	if !checkPassword(found.Hash, pw) || found.Disabled {
		return Resident{}, false
	}
	return *found, true
}

func (u *UsersStore) mutate(ctx context.Context, fn func() error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	if err := fn(); err != nil {
		return err
	}
	u.rev = time.Now().UnixNano()
	u.save()
	return nil
}

func (u *UsersStore) Create(ctx context.Context, login, name, reserved string) (Resident, string, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	name = strings.TrimSpace(name)
	if !loginRe.MatchString(login) {
		return Resident{}, "", errors.New("логин: 3–32 символа, латиница, цифры, точка, дефис")
	}
	if strings.EqualFold(login, reserved) {
		return Resident{}, "", errors.New("этот логин занят")
	}
	if utf8.RuneCountInString(name) > 60 {
		return Resident{}, "", errors.New("слишком длинное имя")
	}
	pw := newPassword()
	r := Resident{ID: randomToken(9), Login: login, Name: name, Hash: hashPassword(pw), Ver: 1, Created: time.Now().Unix()}
	err := u.mutate(ctx, func() error {
		if len(u.list) >= maxResidents {
			return errors.New("слишком много аккаунтов")
		}
		for _, x := range u.list {
			if x.Login == login {
				return errors.New("такой логин уже есть")
			}
		}
		u.list = append(u.list, r)
		return nil
	})
	return r, pw, err
}

func (u *UsersStore) update(ctx context.Context, id string, fn func(r *Resident)) error {
	return u.mutate(ctx, func() error {
		for i := range u.list {
			if u.list[i].ID == id {
				fn(&u.list[i])
				return nil
			}
		}
		return errors.New("аккаунт не найден")
	})
}

// ResetPassword sets a new password and logs the resident out everywhere.
func (u *UsersStore) ResetPassword(ctx context.Context, id string) (string, error) {
	pw := newPassword()
	return pw, u.update(ctx, id, func(r *Resident) { r.Hash = hashPassword(pw); r.Ver++ })
}

func (u *UsersStore) SetDisabled(ctx context.Context, id string, off bool) error {
	return u.update(ctx, id, func(r *Resident) { r.Disabled = off; r.Ver++ })
}

func (u *UsersStore) Delete(ctx context.Context, id string) error {
	return u.mutate(ctx, func() error {
		for i := range u.list {
			if u.list[i].ID == id {
				u.list = append(u.list[:i], u.list[i+1:]...)
				return nil
			}
		}
		return errors.New("аккаунт не найден")
	})
}

// ---------- signed backup kept by the owner's browser ----------

func (u *UsersStore) Backup(ctx context.Context) string {
	list, rev := u.List(ctx)
	payload, _ := json.Marshal(usersBlob{Rev: rev, List: list})
	m := hmac.New(sha256.New, u.signKey)
	m.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Restore accepts only backups this server signed and only if they are newer.
func (u *UsersStore) Restore(ctx context.Context, blob string) (bool, error) {
	enc, sig, ok := strings.Cut(blob, ".")
	if !ok {
		return false, errors.New("bad backup")
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(enc)
	gotSig, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return false, errors.New("bad backup")
	}
	m := hmac.New(sha256.New, u.signKey)
	m.Write(payload)
	if !hmac.Equal(gotSig, m.Sum(nil)) {
		return false, errors.New("bad signature")
	}
	var b usersBlob
	if err := json.Unmarshal(payload, &b); err != nil {
		return false, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	if b.Rev <= u.rev {
		return false, nil
	}
	u.list, u.rev = b.List, b.Rev
	u.save()
	slog.Info("residents restored from owner's backup", "count", len(b.List))
	return true, nil
}
