package main

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// A test way through registration for the owner, who has no second Dom.ru
// account. The owner turns it on on the residents page and gets a one-time
// code; the test phone number then works without a real SMS. The test account
// sees the owner's cameras, its door button never opens anything, and the code
// stops working after a few wrong tries or half an hour.

const (
	demoPhone    = "+70000000000"
	demoPlace    = -1
	demoTTL      = 30 * time.Minute
	demoMaxFails = 5
)

type demoGate struct {
	mu    sync.Mutex
	code  string
	until time.Time
	fails int
}

func (d *demoGate) start() (string, time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.code = fmt.Sprintf("%06d", randInt(1000000))
	d.until, d.fails = time.Now().Add(demoTTL), 0
	return d.code, d.until
}

func (d *demoGate) active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.code != "" && time.Now().Before(d.until)
}

func (d *demoGate) check(code string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.code == "" || time.Now().After(d.until) {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(d.code)) == 1 {
		return true
	}
	if d.fails++; d.fails >= demoMaxFails {
		d.code = "" // too many guesses: the owner has to turn it on again
	}
	return false
}

func (a *App) joinDemoPhone(w http.ResponseWriter, r *http.Request) {
	if !a.demo.active() {
		a.joinFail(w, "start", errors.New("Тестовый вход выключен. Владелец включает его на странице «Жители»"), nil)
		return
	}
	id := "TEST"
	accounts := []Account{{AccountID: &id, Address: "Тестовый договор (проверка регистрации)", PlaceID: demoPlace}}
	tok, err := a.joins.put(&joinState{Phone: demoPhone, Accounts: accounts, Demo: true})
	if err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	a.setCookie(w, joinCookie, tok, joinTTL)
	a.joinRender(w, "accounts", map[string]any{"Phone": demoPhone, "Accounts": accounts, "Demo": true})
}

func (a *App) apiAdminDemo(w http.ResponseWriter, r *http.Request) {
	code, until := a.demo.start()
	writeJSON(w, http.StatusOK, map[string]any{"phone": "+7 000 000-00-00", "code": code, "until": until.Unix()})
}
