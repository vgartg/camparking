package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"os"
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
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Sessions) clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
}

// refresh re-issues a session that is more than a day old, so anyone who
// visits at least once a month stays signed in.
func (s *Sessions) refresh(w http.ResponseWriter, r *http.Request) {
	subj, exp, ok := s.parse(r)
	if !ok || time.Until(time.Unix(exp, 0)) > sessionTTL-24*time.Hour {
		return
	}
	s.issue(w, subj)
}

func (s *Sessions) valid(r *http.Request) bool {
	_, ok := s.subject(r)
	return ok
}

// subject returns who the session belongs to: "a" (owner) or "r:<id>:<ver>".
func (s *Sessions) subject(r *http.Request) (string, bool) {
	subj, _, ok := s.parse(r)
	if ok && !strings.HasPrefix(subj, "r:") {
		subj = "a" // owner (older cookies carry the owner's login here)
	}
	return subj, ok
}

// parse checks the cookie and returns its raw subject and expiry.
func (s *Sessions) parse(r *http.Request) (string, int64, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", 0, false
	}
	enc, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return "", 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", 0, false
	}
	payload := string(raw)
	if !hmac.Equal([]byte(sig), []byte(s.sign(payload))) {
		return "", 0, false
	}
	subj, expStr, ok := strings.Cut(payload, "|")
	if !ok {
		return "", 0, false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() >= exp {
		return "", 0, false
	}
	return subj, exp, true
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

// Limiter blocks an IP after perIP failures, a login after perLogin failures
// and everyone after global failures inside window. The global cap is high
// enough that a stranger can't lock the owner out, but stops mass guessing.
type Limiter struct {
	mu       sync.Mutex
	window   time.Duration
	perIP    int
	perLogin int
	global   int
	byIP     map[string][]time.Time
	byLogin  map[string][]time.Time
	allFail  []time.Time
}

func newLimiter() *Limiter {
	return &Limiter{window: 15 * time.Minute, perIP: 5, perLogin: 10, global: 100,
		byIP: map[string][]time.Time{}, byLogin: map[string][]time.Time{}}
}

func prune(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	return ts[i:]
}

func (l *Limiter) allowed(ip, login string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	l.allFail = prune(l.allFail, cutoff)
	for _, m := range []map[string][]time.Time{l.byIP, l.byLogin} {
		for k, v := range m {
			if v = prune(v, cutoff); len(v) == 0 {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
	}
	return len(l.allFail) < l.global && len(l.byIP[ip]) < l.perIP && len(l.byLogin[login]) < l.perLogin
}

func (l *Limiter) fail(ip, login string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.allFail = append(l.allFail, now)
	l.byIP[ip] = append(l.byIP[ip], now)
	l.byLogin[login] = append(l.byLogin[login], now)
}

// trustedHops is how many proxies append to X-Forwarded-For in front of the app.
// On Render: Cloudflare adds the visitor's address, then Render adds Cloudflare's
// and its own internal one. Entries before that can be made up by the visitor.
// Behind a single reverse proxy (Caddy on a VPS) set TRUSTED_HOPS=1.
var trustedHops = func() int {
	if n, err := strconv.Atoi(os.Getenv("TRUSTED_HOPS")); err == nil && n >= 1 && n <= 5 {
		return n
	}
	return 3
}()

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		i := len(parts) - trustedHops
		if i < 0 {
			i = 0
		}
		return strings.TrimSpace(parts[i])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------- who is asking ----------

type Principal struct {
	Admin    bool
	ID       string
	Login    string
	Name     string
	Entrance int
	TempPW   bool
	ViaDomru bool // signed in through Dom.ru: may set a password without the old one
	Demo     bool // test account: sees the owner's cameras, never opens doors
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
