package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTrainFramesClosed(t *testing.T) {
	t.Setenv("BACKUP_REPO_ID", "12345")
	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40), InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []string{"", "Bearer x.y.z", "Basic abc"} {
		req := httptest.NewRequest("GET", "/api/train-frames", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		app.routes().ServeHTTP(rec, req)
		if rec.Code != 404 || rec.Body.Len() > 20 {
			t.Fatalf("train frames open with %q: %d", auth, rec.Code)
		}
	}
}
