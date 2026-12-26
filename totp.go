package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"rsc.io/qr"
)

// Second step of the owner's sign-in: a 6-digit code from an authenticator app
// (RFC 6238, SHA-1, 30 s). The secret is kept sealed in the database; turning
// it on and off needs a valid code. Lost phone: `app disable-2fa` on the server.

const (
	totpRedisKey = "domofon:totp"
	totpCookie   = "dw_2fa"
	totpPending  = 5 * time.Minute
)

type totpState struct {
	Secret string `json:"s"`           // base32
	On     bool   `json:"on"`          // false while being set up
	Last   int64  `json:"l,omitempty"` // last accepted time step: a code works once
}

type TOTP struct {
	mu    sync.Mutex
	store *Store
	mem   *totpState
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func (t *TOTP) load(ctx context.Context) *totpState {
	if t.store.rdb == nil {
		return t.mem
	}
	v, err := t.store.rdb.Get(ctx, totpRedisKey).Result()
	if err != nil {
		return nil
	}
	plain, err := t.store.crypt.open(v)
	var st totpState
	if err != nil || json.Unmarshal(plain, &st) != nil {
		slog.Error("2fa record cannot be read; second step is off until set up again")
		return nil
	}
	return &st
}

func (t *TOTP) save(ctx context.Context, st *totpState) {
	if t.store.rdb == nil {
		t.mem = st
		return
	}
	if st == nil {
		t.store.rdb.Del(ctx, totpRedisKey)
		return
	}
	b, _ := json.Marshal(st)
	t.store.rdb.Set(ctx, totpRedisKey, t.store.crypt.seal(b), 0)
}

func (t *TOTP) Enabled(ctx context.Context) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.load(ctx)
	return st != nil && st.On
}

func hotp(secret []byte, counter int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(counter))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1000000)
}

// check accepts the code for the current step or one step either side and
// never the same step twice.
func checkCode(st *totpState, code string, now time.Time) bool {
	code = strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, code)
	if len(code) != 6 || st == nil {
		return false
	}
	secret, err := b32.DecodeString(st.Secret)
	if err != nil {
		return false
	}
	step := now.Unix() / 30
	for _, s := range []int64{step, step - 1, step + 1} {
		if s > st.Last && hmac.Equal([]byte(hotp(secret, s)), []byte(code)) {
			st.Last = s
			return true
		}
	}
	return false
}

// Verify checks a sign-in code against the active secret.
func (t *TOTP) Verify(ctx context.Context, code string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.load(ctx)
	if st == nil || !st.On || !checkCode(st, code, time.Now()) {
		return false
	}
	t.save(ctx, st)
	return true
}

// ---------- sign-in step ----------

func (a *App) startSecondStep(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(totpPending).Unix()
	payload := "2fa|" + strconv.FormatInt(exp, 10)
	a.setCookie(w, totpCookie, base64.RawURLEncoding.EncodeToString([]byte(payload))+"."+a.sessions.sign(payload), totpPending)
	a.render(w, "login", map[string]any{"TwoFA": true})
}

func (a *App) secondStepPending(r *http.Request) bool {
	c, err := r.Cookie(totpCookie)
	if err != nil {
		return false
	}
	enc, sig, ok := strings.Cut(c.Value, ".")
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(a.sessions.sign(string(raw)))) {
		return false
	}
	kind, expStr, _ := strings.Cut(string(raw), "|")
	exp, err := strconv.ParseInt(expStr, 10, 64)
	return kind == "2fa" && err == nil && time.Now().Unix() < exp
}

func (a *App) loginSecondStep(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	ip, now := clientIP(r), time.Now()
	if !a.secondStepPending(r) {
		w.WriteHeader(http.StatusUnauthorized)
		a.render(w, "login", map[string]any{"Error": "Время на ввод кода вышло. Войдите ещё раз."})
		return
	}
	if !a.limiter.allowed(ip, "2fa", now) {
		w.WriteHeader(http.StatusTooManyRequests)
		a.render(w, "login", map[string]any{"TwoFA": true, "Error": "Слишком много неверных кодов. Подождите 15 минут."})
		return
	}
	if !a.totp.Verify(r.Context(), r.FormValue("code")) {
		a.limiter.fail(ip, "2fa", now)
		slog.Warn("2fa failed", "ip", ip)
		time.Sleep(700 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		a.render(w, "login", map[string]any{"TwoFA": true, "Error": "Неверный код. Проверьте время на телефоне и введите новый код."})
		return
	}
	a.dropCookie(w, totpCookie)
	slog.Info("login ok", "ip", ip, "who", "a", "2fa", true)
	a.sessions.issue(w, "a")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- owner settings ----------

func (a *App) apiAdmin2FASetup(w http.ResponseWriter, r *http.Request) {
	a.totp.mu.Lock()
	defer a.totp.mu.Unlock()
	ctx := r.Context()
	if st := a.totp.load(ctx); st != nil && st.On {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Вход в два шага уже включён"})
		return
	}
	raw := make([]byte, 20)
	rand.Read(raw)
	secret := b32.EncodeToString(raw)
	a.totp.save(ctx, &totpState{Secret: secret})
	uri := "otpauth://totp/" + url.PathEscape("Camparking:владелец") + "?" + url.Values{
		"secret": {secret}, "issuer": {"Camparking"}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}.Encode()
	code, err := qr.Encode(uri, qr.M)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "не удалось сделать QR-код"})
		return
	}
	code.Scale = 6
	png := code.PNG()
	var spaced bytes.Buffer
	for i, c := range secret {
		if i > 0 && i%4 == 0 {
			spaced.WriteByte(' ')
		}
		spaced.WriteRune(c)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png), "secret": spaced.String()})
}

func (a *App) apiAdmin2FAEnable(w http.ResponseWriter, r *http.Request) {
	var body struct{ Code string }
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body)
	a.totp.mu.Lock()
	defer a.totp.mu.Unlock()
	ctx := r.Context()
	st := a.totp.load(ctx)
	if st == nil || st.On {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Начните настройку заново"})
		return
	}
	if !checkCode(st, body.Code, time.Now()) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Код не подошёл. Проверьте, что время на телефоне точное"})
		return
	}
	st.On = true
	a.totp.save(ctx, st)
	slog.Info("2fa enabled")
	writeJSON(w, http.StatusOK, map[string]bool{"on": true})
}

func (a *App) apiAdmin2FADisable(w http.ResponseWriter, r *http.Request) {
	var body struct{ Code string }
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body)
	if !a.win.allow("2fa-off", 10, time.Hour) || !a.totp.Verify(r.Context(), body.Code) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Код не подошёл"})
		return
	}
	a.totp.mu.Lock()
	a.totp.save(r.Context(), nil)
	a.totp.mu.Unlock()
	slog.Info("2fa disabled")
	writeJSON(w, http.StatusOK, map[string]bool{"on": false})
}

// runDisable2FA: `app disable-2fa` on the server when the phone is lost.
func runDisable2FA() int {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cfg.RedisURL == "" {
		fmt.Fprintln(os.Stderr, "REDIS_URL is not set")
		return 1
	}
	opt, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := redis.NewClient(opt).Del(context.Background(), totpRedisKey).Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("two-step sign-in is off; sign in with the password and set it up again")
	return 0
}
