package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Once a day every resident's own Dom.ru account is asked for its devices. If it
// no longer has this building's apartment (moved out, contract ended), the
// account is blocked and the owner gets a notice. Signing in through Dom.ru
// again with access restored unblocks it. Network or Dom.ru failures never block.

const noticesRedisKey = "domofon:notices"

type Notice struct {
	At   int64  `json:"at"`
	Text string `json:"text"`
}

type NoticeStore struct {
	mu    sync.Mutex
	mem   []Notice
	store *Store
}

func (n *NoticeStore) load(ctx context.Context) []Notice {
	if n.store.rdb == nil {
		return append([]Notice(nil), n.mem...)
	}
	var out []Notice
	if v, err := n.store.rdb.Get(ctx, noticesRedisKey).Result(); err == nil {
		json.Unmarshal([]byte(v), &out)
	}
	return out
}

func (n *NoticeStore) save(ctx context.Context, list []Notice) {
	if n.store.rdb == nil {
		n.mem = list
		return
	}
	b, _ := json.Marshal(list)
	n.store.rdb.Set(ctx, noticesRedisKey, b, 0)
}

func (n *NoticeStore) Add(ctx context.Context, text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	list := append(n.load(ctx), Notice{At: time.Now().Unix(), Text: text})
	if len(list) > 50 {
		list = list[len(list)-50:]
	}
	n.save(ctx, list)
	slog.Info("owner notice", "text", text)
}

func (n *NoticeStore) List(ctx context.Context) []Notice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.load(ctx)
}

func (n *NoticeStore) Clear(ctx context.Context) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.save(ctx, nil)
}

func residentLabel(r Resident) string {
	return fmt.Sprintf("%s (подъезд %d, кв. %d)", r.Name, r.Entrance, r.Apt)
}

// checkResident: lost=true only when Dom.ru answered and the apartment is gone.
func (a *App) checkResident(ctx context.Context, r Resident) (lost bool, err error) {
	acc := a.account(r.ID)
	if acc.store.Get(ctx) == nil {
		return false, ErrNotLoggedIn
	}
	doors, cams, err := acc.domru.Devices(ctx)
	if err != nil {
		return false, err
	}
	hasPlace := slices.ContainsFunc(doors, func(d Door) bool { return d.PlaceID == r.Place })
	if !hasPlace {
		return true, nil
	}
	same, err := a.sameBuilding(ctx, doors, cams)
	if err != nil {
		return false, err
	}
	return !same, nil
}

func (a *App) checkAllResidents(ctx context.Context) (checked, blocked int) {
	list, _ := a.users.List(ctx)
	for _, r := range list {
		if r.Demo || r.Disabled {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		lost, err := a.checkResident(cctx, r)
		cancel()
		if err != nil {
			if !errors.Is(err, ErrNotLoggedIn) {
				slog.Warn("resident access check skipped", "err", err)
			}
			continue
		}
		checked++
		if !lost {
			continue
		}
		if _, err := a.users.update(ctx, r.ID, func(x *Resident) { x.Disabled, x.AutoOff = true, true; x.Ver++ }); err != nil {
			continue
		}
		a.account(r.ID).store.Clear(ctx)
		a.notices.Add(ctx, "Жилец "+residentLabel(r)+" больше не имеет доступа к камерам дома в Дом.ру — аккаунт заблокирован автоматически. Если он снова войдёт через Дом.ру с доступом, блокировка снимется сама.")
		blocked++
	}
	return
}

func (a *App) accessLoop(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(10 * time.Minute):
	}
	for {
		checked, blocked := a.checkAllResidents(ctx)
		slog.Info("resident access checked", "checked", checked, "blocked", blocked)
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

func (a *App) apiAdminNotices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"notices": a.notices.List(r.Context()), "now": time.Now().Unix()})
}

func (a *App) apiAdminNoticesClear(w http.ResponseWriter, r *http.Request) {
	a.notices.Clear(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) apiAdminCheckAccess(w http.ResponseWriter, r *http.Request) {
	if !a.win.allow("access-check", 6, time.Hour) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Проверку можно запускать не чаще 6 раз в час"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	checked, blocked := a.checkAllResidents(ctx)
	writeJSON(w, http.StatusOK, map[string]int{"checked": checked, "blocked": blocked})
}
