package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResidentAccessCheck(t *testing.T) {
	var place atomic.Int32
	place.Store(10)
	var down atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rest/v1/subscriberplaces", func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(502)
			return
		}
		if r.Header.Get("Authorization") == "Bearer owner" {
			w.Write([]byte(`{"data":[{"place":{"id":10,"address":{"visibleAddress":"ул. Тестовая, 1"},"accessControls":[{"id":20,"name":"Подъезд 1","forpostGroupId":"99","allowOpen":true,"allowVideo":true}]}}]}`))
			return
		}
		if place.Load() == 0 {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Write([]byte(`{"data":[{"place":{"id":10,"address":{"visibleAddress":"ул. Тестовая, 1"},"accessControls":[{"id":21,"name":"Подъезд 1","forpostGroupId":"99","allowOpen":true,"allowVideo":true}]}}]}`))
	})
	mux.HandleFunc("GET /rest/v1/forpost/cameras", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"ID":555,"Name":"Домофон","IsActive":1,"ParentGroups":[{"ID":99}]}]}`))
	})
	up := httptest.NewServer(mux)
	defer up.Close()

	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40),
		DomruBaseURL: up.URL, InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	app.store.Set(ctx, &Creds{AccessToken: "owner", RefreshToken: "x", OperatorID: 2})
	res, _, err := app.users.Register(ctx, 10, "+79001234567", Profile{Name: "Иван", Entrance: 1, Apt: 5}, false)
	if err != nil {
		t.Fatal(err)
	}
	app.account(res.ID).store.Set(ctx, &Creds{AccessToken: "res", RefreshToken: "y", OperatorID: 2})

	if checked, blocked := app.checkAllResidents(ctx); checked != 1 || blocked != 0 {
		t.Fatalf("with access: checked %d blocked %d", checked, blocked)
	}
	down.Store(true) // Dom.ru failing must never block anyone
	if _, blocked := app.checkAllResidents(ctx); blocked != 0 {
		t.Fatal("blocked on a Dom.ru failure")
	}
	down.Store(false)
	place.Store(0) // moved out
	if _, blocked := app.checkAllResidents(ctx); blocked != 1 {
		t.Fatal("not blocked after losing access")
	}
	got, _ := app.users.Get(ctx, res.ID)
	if !got.Disabled || !got.AutoOff {
		t.Fatalf("resident %+v", got)
	}
	if app.account(res.ID).store.Get(ctx) != nil {
		t.Fatal("Dom.ru access of a blocked resident kept")
	}
	if n := app.notices.List(ctx); len(n) != 1 || !strings.Contains(n[0].Text, "Иван") {
		t.Fatalf("notices %+v", n)
	}
	if _, err := app.users.SetDisabled(ctx, res.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := app.users.Get(ctx, res.ID); got.AutoOff {
		t.Fatal("manual unblock kept the auto flag")
	}
}
