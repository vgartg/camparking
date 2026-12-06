package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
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
	_, ok := s.subject(r)
	return ok
}

// subject returns who the session belongs to: "a" (owner) or "r:<id>:<ver>".
func (s *Sessions) subject(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	enc, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", false
	}
	payload := string(raw)
	if !hmac.Equal([]byte(sig), []byte(s.sign(payload))) {
		return "", false
	}
	subj, expStr, ok := strings.Cut(payload, "|")
	if !ok {
		return "", false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() >= exp {
		return "", false
	}
	if !strings.HasPrefix(subj, "r:") {
		subj = "a" // owner (older cookies carry the owner's login here)
	}
	return subj, true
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

// ---------- who is asking ----------

type Principal struct {
	Admin bool
	ID    string
	Login string
	Name  string
}

func (p Principal) Display() string {
	if p.Admin {
		return "владелец"
	}
	if p.Name != "" {
		return p.Name
	}
	return p.Login
}

type principalKey struct{}

func principalFrom(r *http.Request) Principal {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	return p
}
