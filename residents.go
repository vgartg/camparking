package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Every resident works with their own Dom.ru account: their own tokens, their
// own list of doors and cameras, their own view settings.

const (
	acctCookie    = "dw_acct"    // resident's encrypted copy of their record
	resBackupCook = "dw_rbackup" // resident's encrypted Dom.ru refresh token
	devicesTTL    = 10 * time.Minute
)

type account struct {
	store *Store
	domru *Domru

	mu    sync.Mutex
	devAt time.Time
	doors []Door
	cams  []Camera
	prefs *Prefs
}

func (a *App) account(id string) *account {
	a.accMu.Lock()
	defer a.accMu.Unlock()
	if acc, ok := a.accounts[id]; ok {
		return acc
	}
	st := a.store.sub(id)
	acc := &account{store: st, domru: a.domru.with(st)}
	a.accounts[id] = acc
	return acc
}

func (a *App) forgetAccount(ctx context.Context, id string) {
	acc := a.account(id)
	acc.store.Clear(ctx)
	if a.store.rdb != nil {
		a.store.rdb.Del(ctx, prefsRedisKey+":u:"+id)
	}
	a.accMu.Lock()
	delete(a.accounts, id)
	a.accMu.Unlock()
}

// domruFor returns the Dom.ru client of whoever is asking.
func (a *App) domruFor(pr Principal) *Domru {
	if pr.Admin || pr.Demo {
		return a.domru
	}
	return a.account(pr.ID).domru
}

func (a *App) credsFor(ctx context.Context, pr Principal) *Creds {
	if pr.Admin || pr.Demo {
		return a.store.Get(ctx)
	}
	return a.account(pr.ID).store.Get(ctx)
}

// devicesFor returns doors and cameras of the asking account, cached for a few
// minutes so page loads don't turn into Dom.ru requests.
func (a *App) devicesFor(ctx context.Context, pr Principal, fresh bool) ([]Door, []Camera, error) {
	if pr.Admin {
		return a.devices(ctx, fresh)
	}
	if pr.Demo { // the owner's devices, read through the shared cache
		return a.devices(ctx, false)
	}
	acc := a.account(pr.ID)
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if !fresh && acc.doors != nil && time.Since(acc.devAt) < devicesTTL {
		return acc.doors, acc.cams, nil
	}
	doors, cams, err := acc.domru.Devices(ctx)
	if err == nil {
		acc.doors, acc.cams, acc.devAt = doors, cams, time.Now()
	} else if acc.doors != nil && !errors.Is(err, ErrNotLoggedIn) {
		return acc.doors, acc.cams, nil
	}
	return doors, cams, err
}

// ---------- view settings of a resident ----------

func (a *App) residentPrefs(ctx context.Context, id string) (Prefs, bool) {
	acc := a.account(id)
	acc.mu.Lock()
	defer acc.mu.Unlock()
	if acc.prefs != nil {
		return *acc.prefs, true
	}
	if a.store.rdb == nil {
		return Prefs{}, false
	}
	val, err := a.store.rdb.Get(ctx, prefsRedisKey+":u:"+id).Bytes()
	var p Prefs
	if err != nil || json.Unmarshal(val, &p) != nil {
		return Prefs{}, false
	}
	acc.prefs = &p
	return p, true
}

func (a *App) setResidentPrefs(ctx context.Context, id string, p Prefs) {
	// residents may only arrange their own view
	p = Prefs{Order: p.Order, Hidden: p.Hidden, Names: p.Names, Main: p.Main}
	acc := a.account(id)
	acc.mu.Lock()
	acc.prefs = &p
	acc.mu.Unlock()
	if a.store.rdb != nil {
		b, _ := json.Marshal(p)
		if err := a.store.rdb.Set(ctx, prefsRedisKey+":u:"+id, b, 0).Err(); err != nil {
			slog.Warn("resident prefs save failed", "err", err)
		}
	}
}

// defaultPrefs: the owner's order and camera names (they only touch cameras the
// resident shares with the owner). Nothing is hidden: each user hides what they want.
func defaultPrefs(owner Prefs, entrance int) Prefs {
	p := Prefs{Order: owner.Order, Names: map[string]string{}}
	for k, v := range owner.Names {
		if len(k) > 0 && k[0] == 'c' { // shared cameras only, not the owner's door
			p.Names[k] = v
		}
	}
	return p
}

// viewPrefs returns the settings a resident sees: their own, or the defaults.
func (a *App) viewPrefs(ctx context.Context, pr Principal, doors []Door) Prefs {
	if pr.Admin {
		return a.prefs.Get(ctx)
	}
	if p, ok := a.residentPrefs(ctx, pr.ID); ok {
		return p
	}
	p := defaultPrefs(a.prefs.Get(ctx), pr.Entrance)
	return p
}

// owns reports whether the camera or door belongs to the asking account.
func (a *App) owns(ctx context.Context, pr Principal, place, door, cam int) bool {
	if pr.Admin {
		return true
	}
	doors, cams, err := a.devicesFor(ctx, pr, false)
	if err != nil {
		return false
	}
	for _, d := range doors {
		if place != 0 || door != 0 {
			if d.PlaceID == place && d.ID == door && (cam == 0 || cam == d.CameraID) {
				return true
			}
			continue
		}
		if cam != 0 && d.CameraID == cam {
			return true
		}
	}
	if place == 0 && door == 0 {
		for _, c := range cams {
			if c.ID == cam {
				return true
			}
		}
	}
	return false
}

// ---------- cookies ----------

func (a *App) setCookie(w http.ResponseWriter, name, value string, age time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: int(age.Seconds()),
		HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteLaxMode})
}

func (a *App) dropCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteLaxMode})
}

func (a *App) keepResidentCopies(w http.ResponseWriter, r Resident, creds *Creds) {
	a.setCookie(w, acctCookie, a.users.Seal(r), 180*24*time.Hour)
	if creds != nil {
		a.setCookie(w, resBackupCook, a.account(r.ID).store.backup(creds), 180*24*time.Hour)
	}
}

// restoreResident brings back a resident's Dom.ru session from their own cookie.
func (a *App) restoreResident(r *http.Request, id string) {
	acc := a.account(id)
	if acc.store.Get(r.Context()) != nil {
		return
	}
	c, err := r.Cookie(resBackupCook)
	if err != nil {
		return
	}
	if creds, err := acc.store.fromBackup(c.Value); err == nil {
		acc.store.Set(r.Context(), creds)
	}
}
