package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "dw_session"
	sessionTTL    = 30 * 24 * time.Hour
)

// ---------- sessions: stateless HMAC-signed cookie, survives restarts ----------

type Sessions struct {
	key    []byte
	secure bool
}

func (s *Sessions) issue(w http.ResponseWriter, user string) {
	exp := time.Now().Add(sessionTTL).Unix()
	payload := user + "|" + strconv.FormatInt(exp, 10)
	value := base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + s.sign(payload)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteStrictMode,
	})
}

func (s *Sessions) clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteStrictMode})
}

func (s *Sessions) valid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	enc, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return false
	}
	payload := string(raw)
	if !hmac.Equal([]byte(sig), []byte(s.sign(payload))) {
		return false
	}
	_, expStr, ok := strings.Cut(payload, "|")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	return err == nil && time.Now().Unix() < exp
}

func (s *Sessions) sign(payload string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// ---------- credentials check ----------

func constantEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// ---------- TOTP (RFC 6238, SHA1, 30 s, 6 digits) ----------

func decodeBase32(s string) ([]byte, error) {
	s = strings.TrimRight(strings.ToUpper(s), "=")
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}

func totpCode(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	m := hmac.New(sha1.New, key)
	m.Write(buf[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1000000)
}

type TOTP struct {
	key      []byte
	mu       sync.Mutex
	lastUsed uint64 // replay protection: a code is accepted once
}

func (t *TOTP) verify(code string, now time.Time) bool {
	code = strings.TrimSpace(code)
	if len(code) != 6 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := uint64(now.Unix() / 30)
	for _, c := range []uint64{cur - 1, cur, cur + 1} {
		if c > t.lastUsed && subtle.ConstantTimeCompare([]byte(totpCode(t.key, c)), []byte(code)) == 1 {
			t.lastUsed = c
			return true
		}
	}
	return false
}

// ---------- brute-force limiter ----------

// Limiter blocks an IP after perIP failures and everyone after global failures
// inside window. The global cap can't be bypassed by spoofing headers.
type Limiter struct {
	mu      sync.Mutex
	window  time.Duration
	perIP   int
	global  int
	byIP    map[string][]time.Time
	allFail []time.Time
}

func newLimiter() *Limiter {
	return &Limiter{window: 15 * time.Minute, perIP: 5, global: 15, byIP: map[string][]time.Time{}}
}

func prune(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	return ts[i:]
}

func (l *Limiter) allowed(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	l.allFail = prune(l.allFail, cutoff)
	l.byIP[ip] = prune(l.byIP[ip], cutoff)
	if len(l.byIP[ip]) == 0 {
		delete(l.byIP, ip)
	}
	return len(l.allFail) < l.global && len(l.byIP[ip]) < l.perIP
}

func (l *Limiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.allFail = append(l.allFail, now)
	l.byIP[ip] = append(l.byIP[ip], now)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		return strings.TrimSpace(first)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
