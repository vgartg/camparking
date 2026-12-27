package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// One parking check serves everybody: the latest result (counts and annotated
// frames) is shared, and residents may start a new check only once in a while.
// The recognition itself runs in the browser of whoever starts the check.

const (
	parkingRedisKey  = "domofon:parking:last"
	parkingCooldown  = 5 * time.Minute // residents: minimum age of the last check
	parkingClaimTTL  = 3 * time.Minute // a started check must report back within this
	parkingBodyLimit = 5 << 20
	parkingMaxImg    = 700 << 10
)

type ParkingCamResult struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Free  int    `json:"free"`
	Maybe int    `json:"maybe,omitempty"` // "probably free" (yellow)
	Cars  int    `json:"cars"`
	Note  string `json:"note,omitempty"`
	Img   string `json:"img,omitempty"` // data:image/jpeg;base64,...
}

type ParkingResult struct {
	At    int64              `json:"at"`
	Total int                `json:"total"`
	By    string             `json:"by,omitempty"`
	Cams  []ParkingCamResult `json:"cams"`
}

type ParkingShared struct {
	mu        sync.Mutex
	last      *ParkingResult
	loaded    bool
	claim     string
	claimBy   string
	claimTill time.Time
	store     *Store
}

func (p *ParkingShared) load(ctx context.Context) {
	if p.loaded {
		return
	}
	p.loaded = true
	if p.store.rdb == nil {
		return
	}
	if val, err := p.store.rdb.Get(ctx, parkingRedisKey).Bytes(); err == nil {
		var r ParkingResult
		if json.Unmarshal(val, &r) == nil {
			p.last = &r
		}
	}
}

type parkingState struct {
	Last        *ParkingResult `json:"last"`
	NextAllowed int64          `json:"next_allowed"` // unix; 0 = now
	RunningBy   string         `json:"running_by,omitempty"`
	RunningTill int64          `json:"running_till,omitempty"`
	CanCheck    bool           `json:"can_check"`
}

func (p *ParkingShared) state(ctx context.Context, admin bool) parkingState {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	now := time.Now()
	st := parkingState{Last: p.last}
	if p.claim != "" && now.Before(p.claimTill) {
		st.RunningBy, st.RunningTill = p.claimBy, p.claimTill.Unix()
	}
	if !admin && p.last != nil {
		if next := time.Unix(p.last.At, 0).Add(parkingCooldown); now.Before(next) {
			st.NextAllowed = next.Unix()
		}
	}
	st.CanCheck = admin || (st.NextAllowed == 0 && st.RunningBy == "")
	return st
}

func (p *ParkingShared) tryClaim(ctx context.Context, who string, admin bool) (string, parkingState, bool) {
	st := p.state(ctx, admin)
	if !st.CanCheck {
		return "", st, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.claim, p.claimBy, p.claimTill = randomToken(12), who, time.Now().Add(parkingClaimTTL)
	return p.claim, st, true
}

func (p *ParkingShared) submit(token string, r ParkingResult) error {
	p.mu.Lock()
	if token == "" || token != p.claim || time.Now().After(p.claimTill) {
		p.mu.Unlock()
		return errors.New("проверка устарела, запустите заново")
	}
	r.At = time.Now().Unix()
	p.last, p.claim = &r, ""
	p.mu.Unlock()
	if p.store.rdb != nil {
		blob, _ := json.Marshal(r)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.store.rdb.Set(ctx, parkingRedisKey, blob, 24*time.Hour).Err(); err != nil {
			slog.Warn("parking result save failed", "err", err)
		}
	}
	return nil
}

func (a *App) apiParkingState(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	writeJSON(w, http.StatusOK, a.parking.state(r.Context(), pr.Admin))
}

func (a *App) apiParkingClaim(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	token, st, ok := a.parking.tryClaim(r.Context(), pr.Display(), pr.Admin)
	if !ok {
		writeJSON(w, http.StatusTooManyRequests, st)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

func (a *App) apiParkingResult(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		ParkingResult
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, parkingBodyLimit)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	if len(req.Cams) > 20 || req.Total < 0 || req.Total > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные"})
		return
	}
	// only the owner's parking cameras, under their real names
	names := map[string]string{}
	prefs := a.prefs.Get(r.Context())
	if doors, cams, err := a.devices(r.Context(), false); err == nil {
		for _, it := range buildItems(doors, cams, prefs) {
			if slices.Contains(prefs.ParkingCams, it.Key) {
				names[it.Key] = it.Name
			}
		}
	}
	total := 0
	for i := range req.Cams {
		c := &req.Cams[i]
		name, ok := names[c.Key]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "камера не из списка парковки"})
			return
		}
		c.Name = name
		c.Note = "" // shown to everyone: nothing free-form from a browser
		if c.Free < 0 || c.Free > 200 || c.Maybe < 0 || c.Maybe > 200 || c.Cars < 0 || c.Cars > 500 || len(c.Key) > 40 || len(c.Name) > 80 || len(c.Note) > 200 ||
			len(c.Img) > parkingMaxImg || !isJPEGDataURL(c.Img) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные камеры"})
			return
		}
		total += c.Free
	}
	req.Total = total
	req.By = principalFrom(r).Display()
	if err := a.parking.submit(req.Token, req.ParkingResult); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// isJPEGDataURL accepts only a real base64 JPEG (or nothing): this picture is
// shown to every resident, so no other content may get through.
func isJPEGDataURL(s string) bool {
	if s == "" {
		return true
	}
	const prefix = "data:image/jpeg;base64,"
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(s[len(prefix):])
	return err == nil && len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF
}
