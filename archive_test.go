package main

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The archive is the owner's only: without a session, or with a resident's,
// the endpoints answer nothing.
func TestArchiveOwnerOnly(t *testing.T) {
	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40), InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-time.Hour).Unix()
	paths := []string{"/api/archive/123?ts=" + itoa64(ts), "/api/archive/123/events?from=" + itoa64(ts) + "&to=" + itoa64(ts+600)}
	resident := httptest.NewRecorder()
	app.sessions.issue(resident, "r:abc:1:p")
	for _, p := range paths {
		rec := httptest.NewRecorder()
		app.routes().ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 401 {
			t.Fatalf("%s without session: %d", p, rec.Code)
		}
		req := httptest.NewRequest("GET", p, nil)
		for _, c := range resident.Result().Cookies() {
			req.AddCookie(c)
		}
		rec = httptest.NewRecorder()
		app.routes().ServeHTTP(rec, req)
		if rec.Code == 200 {
			t.Fatalf("%s open to a resident", p)
		}
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
