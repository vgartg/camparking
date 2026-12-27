package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Automatic backups.
//
// A scheduled GitHub Actions workflow in the owner's PRIVATE backup repository
// asks GET /api/backup with a GitHub OIDC token. Only a workflow of that one
// repository (pinned by its numeric id) on its main branch can get such a
// token, so no shared password exists anywhere. The answer is encrypted to
// the owner's public key (X25519 + AES-256-GCM): the private key lives only on
// the owner's computer, so neither GitHub nor anyone who gets the file can
// read it. Restoring: decrypt locally (`go run . decrypt-backup KEYFILE < in > out.json`)
// and upload the JSON on the residents page.

const (
	backupMagic       = "CPB1"
	backupAudience    = "camparking-backup"
	backupOIDCIssuer  = "https://token.actions.githubusercontent.com"
	backupJWKSURL     = backupOIDCIssuer + "/.well-known/jwks"
	backupLastKey     = "domofon:backup:last"
	defaultBackupPub  = "JFBNm1l8Z53HpA7h5oBvVLbpGLP0wFY7wgp265NjNQs="
	defaultBackupRepo = "1511779485"
)

type backupData struct {
	V         int                        `json:"v"`
	At        int64                      `json:"at"`
	Version   string                     `json:"site_version"`
	Users     usersBlob                  `json:"users"`
	Prefs     Prefs                      `json:"prefs"`
	Residents map[string]json.RawMessage `json:"resident_prefs,omitempty"`
	// parking markup of every camera
	Markup map[int]CamMarkup `json:"parking_markup,omitempty"`
}

func backupPubKey() string {
	if v := os.Getenv("BACKUP_PUBKEY"); v != "" {
		return v
	}
	return defaultBackupPub
}

func backupRepoID() string {
	if v := os.Getenv("BACKUP_REPO_ID"); v != "" {
		return v
	}
	return defaultBackupRepo
}

// ---------- collecting and restoring ----------

func (a *App) collectBackup(ctx context.Context) backupData {
	a.users.mu.Lock()
	a.users.load(ctx)
	ub := usersBlob{Rev: a.users.rev, List: append([]Resident(nil), a.users.list...), Gone: append([]string(nil), a.users.gone...)}
	a.users.mu.Unlock()
	d := backupData{V: 1, At: time.Now().Unix(), Version: appVersion(), Users: ub, Prefs: a.prefs.Get(ctx), Residents: map[string]json.RawMessage{}}
	for _, r := range ub.List {
		if p, ok := a.residentPrefs(ctx, r.ID); ok {
			b, _ := json.Marshal(p)
			d.Residents[r.ID] = b
		}
	}
	d.Markup = a.parking.allMarkup(ctx)
	return d
}

// restoreBackup merges a backup in: residents missing now come back (unless
// deleted since), nothing current is overwritten. The owner's view and
// parking markup come back only if they are gone now.
func (a *App) restoreBackup(ctx context.Context, d backupData) (added int, prefs bool, err error) {
	if d.V != 1 {
		return 0, false, errors.New("неизвестный формат копии")
	}
	a.users.mu.Lock()
	a.users.load(ctx)
	have := map[string]bool{}
	for _, r := range a.users.list {
		have[r.ID] = true
		have["login:"+r.Login] = true
	}
	gone := map[string]bool{}
	for _, id := range a.users.gone {
		gone[id] = true
	}
	for _, r := range d.Users.List {
		if r.ID == "" || have[r.ID] || have["login:"+r.Login] || gone[r.ID] {
			continue
		}
		a.users.list = append(a.users.list, r)
		added++
	}
	if added > 0 {
		a.users.rev = max(a.users.rev, d.Users.Rev) + 1
		a.users.save()
	}
	a.users.mu.Unlock()
	cur := a.prefs.Get(ctx)
	if len(cur.Order) == 0 && len(cur.ParkingLanes) == 0 && (len(d.Prefs.Order) > 0 || len(d.Prefs.ParkingLanes) > 0) {
		if err := d.Prefs.validate(); err == nil {
			a.prefs.Set(ctx, d.Prefs)
			prefs = true
		}
	}
	for id, raw := range d.Residents {
		if _, ok := a.residentPrefs(ctx, id); ok {
			continue
		}
		var p Prefs
		if json.Unmarshal(raw, &p) == nil {
			a.setResidentPrefs(ctx, id, p)
		}
	}
	marks := 0
	for id, m := range d.Markup {
		if _, ok := a.parking.Markup(ctx, id); ok || id <= 0 || validLanes(m.Lanes) != nil {
			continue
		}
		a.parking.SetMarkup(ctx, id, m)
		marks++
	}
	slog.Info("backup restored", "residents_added", added, "prefs", prefs, "markup", marks)
	return added, prefs, nil
}

// ---------- encryption ----------

func backupKey(shared, ephPub, recPub []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, shared, append(append([]byte{}, ephPub...), recPub...), "camparking-backup v1", 32)
}

func encryptBackup(plain []byte, pubB64 string) ([]byte, error) {
	pubRaw, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		return nil, err
	}
	rec, err := ecdh.X25519().NewPublicKey(pubRaw)
	if err != nil {
		return nil, err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := eph.ECDH(rec)
	if err != nil {
		return nil, err
	}
	key, err := backupKey(shared, eph.PublicKey().Bytes(), pubRaw)
	if err != nil {
		return nil, err
	}
	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	zw.Write(plain)
	zw.Close()
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	out := append([]byte(backupMagic), eph.PublicKey().Bytes()...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, zb.Bytes(), []byte(backupMagic)), nil
}

func decryptBackup(blob []byte, privB64 string) ([]byte, error) {
	privRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(privB64))
	if err != nil {
		return nil, err
	}
	priv, err := ecdh.X25519().NewPrivateKey(privRaw)
	if err != nil {
		return nil, err
	}
	if len(blob) < 4+32+12+16 || string(blob[:4]) != backupMagic {
		return nil, errors.New("not a Camparking backup")
	}
	ephPub, err := ecdh.X25519().NewPublicKey(blob[4:36])
	if err != nil {
		return nil, err
	}
	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	key, err := backupKey(shared, blob[4:36], priv.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	z, err := gcm.Open(nil, blob[36:48], blob[48:], []byte(backupMagic))
	if err != nil {
		return nil, errors.New("wrong key or damaged file")
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(zr, 64<<20))
}

// ---------- GitHub OIDC token check ----------

type jwksCache struct {
	mu   sync.Mutex
	keys map[string]*rsa.PublicKey
	at   time.Time
}

var githubJWKS = &jwksCache{}

func (c *jwksCache) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k := c.keys[kid]; k != nil && time.Since(c.at) < 6*time.Hour {
		return k, nil
	}
	if time.Since(c.at) < 30*time.Second && c.keys != nil {
		return nil, errors.New("unknown key")
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", backupJWKSURL, nil)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct{ Kid, Kty, N, E string } `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	c.keys, c.at = map[string]*rsa.PublicKey{}, time.Now()
	for _, k := range set.Keys {
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if k.Kty != "RSA" || err1 != nil || err2 != nil {
			continue
		}
		c.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if k := c.keys[kid]; k != nil {
		return k, nil
	}
	return nil, errors.New("unknown key")
}

type oidcClaims struct {
	Iss          string          `json:"iss"`
	Aud          json.RawMessage `json:"aud"`
	Exp          int64           `json:"exp"`
	Nbf          int64           `json:"nbf"`
	RepositoryID string          `json:"repository_id"`
	Ref          string          `json:"ref"`
}

func verifyGitHubToken(ctx context.Context, tok string, keyFn func(context.Context, string) (*rsa.PublicKey, error), now time.Time) (oidcClaims, error) {
	var cl oidcClaims
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return cl, errors.New("malformed token")
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	pb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return cl, errors.New("malformed token")
	}
	var h struct{ Alg, Kid string }
	if json.Unmarshal(hb, &h) != nil || h.Alg != "RS256" {
		return cl, errors.New("bad algorithm")
	}
	key, err := keyFn(ctx, h.Kid)
	if err != nil {
		return cl, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return cl, errors.New("bad signature")
	}
	if json.Unmarshal(pb, &cl) != nil {
		return cl, errors.New("bad claims")
	}
	audOK := false
	var one string
	var many []string
	if json.Unmarshal(cl.Aud, &one) == nil {
		audOK = one == backupAudience
	} else if json.Unmarshal(cl.Aud, &many) == nil {
		for _, a := range many {
			audOK = audOK || a == backupAudience
		}
	}
	switch {
	case cl.Iss != backupOIDCIssuer:
		return cl, errors.New("bad issuer")
	case !audOK:
		return cl, errors.New("bad audience")
	case now.Unix() > cl.Exp || (cl.Nbf != 0 && now.Unix()+60 < cl.Nbf):
		return cl, errors.New("expired")
	case cl.RepositoryID == "" || cl.RepositoryID != backupRepoID():
		return cl, errors.New("wrong repository")
	case cl.Ref != "refs/heads/main":
		return cl, errors.New("wrong branch")
	}
	return cl, nil
}

// ---------- endpoints ----------

func (a *App) apiBackup(w http.ResponseWriter, r *http.Request) {
	if !a.win.allow("backup", 12, time.Hour) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.Contains(backupRepoID(), "PLACEHOLDER") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, err := verifyGitHubToken(r.Context(), tok, githubJWKS.key, time.Now()); err != nil {
		slog.Warn("backup request rejected", "err", err)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	plain, _ := json.Marshal(a.collectBackup(r.Context()))
	enc, err := encryptBackup(plain, backupPubKey())
	if err != nil {
		slog.Error("backup encryption failed", "err", err)
		http.Error(w, "backup failed", http.StatusInternalServerError)
		return
	}
	// lets the workflow skip unchanged copies without seeing the content
	m := hmac.New(sha256.New, a.backupHashKey)
	m.Write(plain)
	w.Header().Set("X-Content-Hash", hex.EncodeToString(m.Sum(nil))[:24])
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(enc)
	a.markBackup(r.Context())
	slog.Info("backup sent", "bytes", len(enc))
}

func (a *App) markBackup(ctx context.Context) {
	now := time.Now().Unix()
	a.lastBackup.Store(now)
	if a.store.rdb != nil {
		a.store.rdb.Set(ctx, backupLastKey, now, 0)
	}
}

func (a *App) lastBackupAt(ctx context.Context) int64 {
	if v := a.lastBackup.Load(); v != 0 {
		return v
	}
	if a.store.rdb != nil {
		if v, err := a.store.rdb.Get(ctx, backupLastKey).Int64(); err == nil {
			a.lastBackup.Store(v)
			return v
		}
	}
	return 0
}

func (a *App) apiAdminRestoreFile(w http.ResponseWriter, r *http.Request) {
	var d backupData
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&d); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "это не расшифрованная копия Camparking"})
		return
	}
	added, prefs, err := a.restoreBackup(r.Context(), d)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "prefs": prefs})
}

// runDecrypt: `go run . decrypt-backup KEYFILE < backup.cpb > backup.json`
func runDecrypt(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: decrypt-backup KEYFILE < backup.cpb > backup.json")
		return 2
	}
	keyText, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	key := ""
	for _, line := range strings.Split(string(keyText), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "BACKUP_PRIVATE_KEY="); ok {
			key = v
		}
	}
	if key == "" {
		key = strings.TrimSpace(string(keyText))
	}
	blob, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	plain, err := decryptBackup(blob, key)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var pretty bytes.Buffer
	json.Indent(&pretty, plain, "", "  ")
	os.Stdout.Write(pretty.Bytes())
	return 0
}
