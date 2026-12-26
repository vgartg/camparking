package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// The site lives at its own domain; the old *.onrender.com address sends
// people there. The redirect turns on only after the domain is checked to
// reach this very server (DNS and TLS done), so setting it early is safe, and
// a fork deployed elsewhere never redirects to someone else's domain.

const defaultCanonicalHost = "camparking.ru"

func canonicalHost() string {
	if v, ok := os.LookupEnv("CANONICAL_HOST"); ok {
		return strings.TrimSpace(v)
	}
	return defaultCanonicalHost
}

type canonical struct {
	host     string
	instance string
	ready    atomic.Bool
	force    bool // redirect without checking (old Render deployment after the move)
}

func newCanonical() *canonical {
	// On Render (it sets RENDER=true) the site has moved to its own server.
	return &canonical{host: canonicalHost(), instance: randomToken(12), force: os.Getenv("RENDER") != "" && canonicalHost() != ""}
}

// watch checks now and then that https://host/healthz is answered by us.
func (c *canonical) watch(ctx context.Context) {
	if c.host == "" {
		return
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for {
		ok := false
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+c.host+"/healthz", nil)
		if resp, err := client.Do(req); err == nil {
			ok = resp.StatusCode == 200 && resp.Header.Get("X-Instance") == c.instance
			resp.Body.Close()
		}
		if ok != c.ready.Load() {
			slog.Info("canonical host", "host", c.host, "ready", ok)
		}
		c.ready.Store(ok)
		wait := 10 * time.Minute
		if !ok {
			wait = 3 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (c *canonical) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if (c.ready.Load() || c.force) && host != c.host && (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			r.URL.Path != "/healthz" && r.URL.Path != "/api/backup" && r.URL.Path != "/api/train-frames" && !strings.HasPrefix(host, "localhost") && !strings.HasPrefix(host, "127.") {
			http.Redirect(w, r, "https://"+c.host+r.URL.RequestURI(), http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}
