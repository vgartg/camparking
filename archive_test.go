package main

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Without a session the archive answers nothing; a resident never gets a
// camera that is not theirs.
func TestArchiveClosed(t *testing.T) {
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

func TestArchiveOffForResidents(t *testing.T) {
	c := Config{}
	t.Setenv("RENDER", "true")
	t.Setenv("ARCHIVE_ALL", "")
	t.Setenv("TRAFFIC_CAP_GB", "")
	t.Setenv("APP_PASSWORD", "0123456789abcdef")
	t.Setenv("SESSION_SECRET", "0123456789abcdef0123456789abcdef")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.ArchiveAll || c.TrafficCapGB != 70 {
		t.Fatalf("on Render: archive %v, cap %d", c.ArchiveAll, c.TrafficCapGB)
	}
	t.Setenv("RENDER", "")
	if c, _ = loadConfig(); !c.ArchiveAll || c.TrafficCapGB != 0 {
		t.Fatalf("own server: archive %v, cap %d", c.ArchiveAll, c.TrafficCapGB)
	}
}
