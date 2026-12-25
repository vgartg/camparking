package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCanonicalRedirect(t *testing.T) {
	c := &canonical{host: "camparking.ru", instance: "x"}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	h := c.middleware(ok)
	get := func(host, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if get("domofon-web.onrender.com", "/parking").Code != 200 {
		t.Fatal("redirected before the domain was checked")
	}
	c.ready.Store(true)
	if w := get("domofon-web.onrender.com", "/parking?x=1"); w.Code != 302 || w.Header().Get("Location") != "https://camparking.ru/parking?x=1" {
		t.Fatalf("no redirect: %d %s", w.Code, w.Header().Get("Location"))
	}
	for _, p := range []string{"/healthz", "/api/backup"} {
		if get("domofon-web.onrender.com", p).Code != 200 {
			t.Fatalf("%s must stay on the old host", p)
		}
	}
	if get("camparking.ru", "/parking").Code != 200 {
		t.Fatal("redirect loop on the canonical host")
	}
}
