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
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// Residents register themselves by signing in to their own Dom.ru account; one
// site account per apartment (Dom.ru place). They can then sign in with the
// login and password the site gave them, or again through Dom.ru.
//
// The list lives in Redis. Because the free Key Value may lose data on restart,
// it is also kept as a server-signed backup in the owner's browser, and every
// resident's browser keeps an encrypted copy of their own record.

const (
	usersRedisKey  = "domofon:users"
	pbkdfIter      = 60000
	maxResidents   = 500
	consentVersion = "2026-12-26"
	minPasswordLen = 8
)

type Resident struct {
	ID       string   `json:"id"`
	Place    int      `json:"p"`            // Dom.ru place: the apartment
	Login    string   `json:"l"`            // main login (phone or contract number)
	Alt      []string `json:"al,omitempty"` // other phones/contracts used to sign in via Dom.ru
	Name     string   `json:"n"`
	Entrance int      `json:"e"`
	Apt      int      `json:"a"`
	Hash     string   `json:"h"`
	TempPW   bool     `json:"t,omitempty"` // still the password the site generated
	Ver      int      `json:"v"`
	Created  int64    `json:"c"`
	Consent  string   `json:"cs"` // version and time of the consent to data processing
	Disabled bool     `json:"d,omitempty"`
	AutoOff  bool     `json:"ao,omitempty"`   // blocked by the daily Dom.ru access check
	Demo     bool     `json:"demo,omitempty"` // test account of the owner
}

func (r Resident) hasLogin(l string) bool {
	if r.Login == l {
		return true
	}
	for _, a := range r.Alt {
		if a == l {
			return true
		}
	}
	return false
}

type UsersStore struct {
	mu      sync.Mutex
	list    []Resident
	gone    []string // deleted ids: never restored from a resident's own copy
	rev     int64    // bumps on every change; newer backups win
	loaded  bool
	store   *Store
	signKey []byte
}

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
	out := make([]byte, 0, 14)
	for i := 0; i < 12; i++ {
		if i == 4 || i == 8 {
			out = append(out, '-')
		}
		out = append(out, alphabet[randInt(len(alphabet))])
	}
	return string(out)
}

// randInt returns a uniform random number in [0, n).
func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err)
	}
	return int(v.Int64())
}

// normLogin turns what people type into the stored form: phones become +7XXXXXXXXXX.
func normLogin(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if strings.ContainsAny(s, "abcdefghijklmnopqrstuvwxyz") {
		return s
	}
	if p, err := normalizePhone(s); err == nil {
		return p
	}
	return s
}

var nameRe = regexp.MustCompile(`^[А-Яа-яЁё]+(?:[ -][А-Яа-яЁё]+)*$`)

// Profile is what a resident tells about themselves.
type Profile struct {
	Name     string
	Entrance int
	Apt      int
}

func parseProfile(name, entrance, apt string) (Profile, error) {
	name = strings.Join(strings.Fields(name), " ")
	if n := utf8.RuneCountInString(name); n < 2 || n > 40 || !nameRe.MatchString(name) {
		return Profile{}, errors.New("Имя: от 2 до 40 русских букв, можно пробел или дефис")
	}
	e, err := strconv.Atoi(entrance)
	if err != nil || (e != 1 && e != 2) {
		return Profile{}, errors.New("Выберите подъезд: 1 или 2")
	}
	n, err := strconv.Atoi(strings.TrimSpace(apt))
	if err != nil || n < 1 || n > 2000 {
		return Profile{}, errors.New("Номер квартиры — целое число больше нуля")
	}
	return Profile{Name: name, Entrance: e, Apt: n}, nil
}

func checkNewPassword(pw, again string) error {
	if utf8.RuneCountInString(pw) < minPasswordLen {
		return errors.New("Пароль должен быть не короче 8 символов")
	}
	if len(pw) > 128 {
		return errors.New("Слишком длинный пароль")
	}
	if pw != again {
		return errors.New("Пароли не совпадают")
	}
	return nil
}

type usersBlob struct {
	Rev  int64      `json:"rev"`
	List []Resident `json:"list"`
	Gone []string   `json:"gone,omitempty"`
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
		u.list, u.rev, u.gone = b.List, b.Rev, b.Gone
	}
}

func (u *UsersStore) save() {
	if u.store.rdb == nil {
		return
	}
	blob, _ := json.Marshal(usersBlob{Rev: u.rev, List: u.list, Gone: u.gone})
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].Entrance != out[j].Entrance {
			return out[i].Entrance < out[j].Entrance
		}
		return out[i].Apt < out[j].Apt
	})
	return out, u.rev
}

func (u *UsersStore) find(fn func(r Resident) bool) (Resident, bool) {
	for _, r := range u.list {
		if fn(r) {
			return r, true
		}
	}
	return Resident{}, false
}

func (u *UsersStore) Get(ctx context.Context, id string) (Resident, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	return u.find(func(r Resident) bool { return r.ID == id })
}

func (u *UsersStore) ByPlace(ctx context.Context, place int) (Resident, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	return u.find(func(r Resident) bool { return r.Place == place })
}

// Authenticate checks a resident login; always spends the same hashing time.
func (u *UsersStore) Authenticate(ctx context.Context, login, pw string) (Resident, bool) {
	l := normLogin(login)
	raw := strings.ToLower(strings.TrimSpace(login))
	u.mu.Lock()
	u.load(ctx)
	found, ok := u.find(func(r Resident) bool { return r.hasLogin(l) || r.hasLogin(raw) })
	u.mu.Unlock()
	if !ok {
		checkPassword(dummyHash, pw)
		return Resident{}, false
	}
	if !checkPassword(found.Hash, pw) || found.Disabled {
		return Resident{}, false
	}
	return found, true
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

// Register creates the account of an apartment and returns its temporary password.
func (u *UsersStore) Register(ctx context.Context, place int, login string, p Profile, demo bool) (Resident, string, error) {
	pw := newPassword()
	r := Resident{ID: randomToken(9), Place: place, Login: login, Name: p.Name, Entrance: p.Entrance, Apt: p.Apt,
		Hash: hashPassword(pw), TempPW: true, Ver: 1, Created: time.Now().Unix(),
		Consent: consentVersion + "@" + time.Now().UTC().Format(time.RFC3339), Demo: demo}
	err := u.mutate(ctx, func() error {
		if len(u.list) >= maxResidents {
			return errors.New("Регистрация временно закрыта")
		}
		if _, dup := u.find(func(x Resident) bool { return x.Place == place }); dup {
			return errors.New("Аккаунт этой квартиры уже есть: войдите через Дом.ру ещё раз")
		}
		u.list = append(u.list, r)
		return nil
	})
	return r, pw, err
}

func (u *UsersStore) update(ctx context.Context, id string, fn func(r *Resident)) (Resident, error) {
	var out Resident
	err := u.mutate(ctx, func() error {
		for i := range u.list {
			if u.list[i].ID == id {
				fn(&u.list[i])
				out = u.list[i]
				return nil
			}
		}
		return errors.New("аккаунт не найден")
	})
	return out, err
}

// AddLogin remembers another phone or contract that signs in to this apartment.
func (u *UsersStore) AddLogin(ctx context.Context, id, login string) (Resident, error) {
	if r, ok := u.Get(ctx, id); ok && r.hasLogin(login) {
		return r, nil
	}
	return u.update(ctx, id, func(r *Resident) {
		if len(r.Alt) < 10 {
			r.Alt = append(r.Alt, login)
		}
	})
}

// SetPassword changes the password and signs the account out everywhere else.
func (u *UsersStore) SetPassword(ctx context.Context, id, pw string) (Resident, error) {
	return u.update(ctx, id, func(r *Resident) { r.Hash = hashPassword(pw); r.TempPW = false; r.Ver++ })
}

func (u *UsersStore) SetProfile(ctx context.Context, id string, p Profile) (Resident, error) {
	return u.update(ctx, id, func(r *Resident) { r.Name, r.Entrance, r.Apt = p.Name, p.Entrance, p.Apt })
}

func (u *UsersStore) SetDisabled(ctx context.Context, id string, off bool) (Resident, error) {
	return u.update(ctx, id, func(r *Resident) { r.Disabled = off; r.AutoOff = false; r.Ver++ })
}

func (u *UsersStore) Delete(ctx context.Context, id string) error {
	return u.mutate(ctx, func() error {
		for i := range u.list {
			if u.list[i].ID == id {
				u.list = append(u.list[:i], u.list[i+1:]...)
				u.gone = append(u.gone, id)
				if len(u.gone) > 2000 {
					u.gone = u.gone[len(u.gone)-2000:]
				}
				return nil
			}
		}
		return errors.New("аккаунт не найден")
	})
}

// ---------- the resident's own encrypted copy (cookie) ----------

func (u *UsersStore) Seal(r Resident) string {
	b, _ := json.Marshal(r)
	return u.store.crypt.seal(append([]byte("resident:"), b...))
}

// RestoreOwn brings back a resident's record from their own copy after the Key
// Value lost it. A record that still exists or was deleted is never touched,
// and the list revision is kept so the owner's backup still wins.
func (u *UsersStore) RestoreOwn(ctx context.Context, sealed string) (Resident, bool) {
	plain, err := u.store.crypt.open(sealed)
	if err != nil || !strings.HasPrefix(string(plain), "resident:") {
		return Resident{}, false
	}
	var r Resident
	if json.Unmarshal(plain[len("resident:"):], &r) != nil || r.ID == "" || r.Place == 0 {
		return Resident{}, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load(ctx)
	if !u.loaded {
		return Resident{}, false
	}
	for _, g := range u.gone {
		if g == r.ID {
			return Resident{}, false
		}
	}
	if cur, ok := u.find(func(x Resident) bool { return x.ID == r.ID || x.Place == r.Place }); ok {
		return cur, cur.ID == r.ID
	}
	u.list = append(u.list, r)
	u.save()
	slog.Info("resident restored from their own copy")
	return r, true
}

// ---------- signed backup kept by the owner's browser ----------

func (u *UsersStore) Backup(ctx context.Context) string {
	u.mu.Lock()
	u.load(ctx)
	payload, _ := json.Marshal(usersBlob{Rev: u.rev, List: u.list, Gone: u.gone})
	u.mu.Unlock()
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
	u.list, u.rev, u.gone = b.List, b.Rev, b.Gone
	u.save()
	slog.Info("residents restored from owner's backup", "count", len(b.List))
	return true, nil
}
