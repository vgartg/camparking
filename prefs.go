package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// Prefs are the owner's view settings: order, hidden cameras, custom names,
// the main camera and parking cameras. Not secret; kept in Redis and mirrored in
// a cookie so a restart of the free Key Value doesn't lose them.
type Prefs struct {
	Order  []string          `json:"o,omitempty"`
	Hidden []string          `json:"h,omitempty"`
	Names  map[string]string `json:"n,omitempty"`
	Main   string            `json:"m,omitempty"`
	// ParkingCams are the street cameras analysed on the parking tab.
	ParkingCams []string `json:"pc,omitempty"`
	// ParkingLanes are the lines where cars stand (curbs, rows) on those cameras.
	ParkingLanes []ParkingLane `json:"pl,omitempty"`
	// Entrance1/2: camera ids hidden by default for residents of that entrance.
	Entrance1 []int `json:"e1,omitempty"`
	Entrance2 []int `json:"e2,omitempty"`
}

// ParkingLane is a polyline (frame fractions, left to right) along the wheels of
// parked cars. L0/L1 are the car length along the lane at its ends (fraction of
// frame width); Kind is "p" for parallel parking, "f" for cars facing the camera.
type ParkingLane struct {
	Cam  string       `json:"c"`
	Kind string       `json:"k"`
	Pts  [][2]float64 `json:"p"`
	L0   float64      `json:"l0"`
	L1   float64      `json:"l1"`
	// stretches of the lane always hidden from the camera (a pillar, a pole):
	// pairs of x from 0 to 1; nothing there is ever counted as free
	Occl [][2]float64 `json:"o,omitempty"`
	// a car parked here may get in the way of others: places are shown as
	// "probably free" (yellow), never as plainly free
	Maybe bool `json:"y,omitempty"`
}

const (
	prefsRedisKey = "domofon:prefs"
	prefsCookie   = "dw_prefs"
	maxCookieLen  = 3800
)

func (p *Prefs) validate() error {
	if len(p.Order) > 200 || len(p.Hidden) > 200 || len(p.Names) > 200 || len(p.ParkingCams) > 40 || len(p.Entrance1) > 100 || len(p.Entrance2) > 100 {
		return errors.New("слишком много элементов")
	}
	for _, list := range [][]string{p.Order, p.Hidden, {p.Main}} {
		for _, k := range list {
			if len(k) > 40 {
				return errors.New("слишком длинный ключ камеры")
			}
		}
	}
	for k, v := range p.Names {
		v = strings.TrimSpace(v)
		if len(k) > 40 || utf8.RuneCountInString(v) > 40 {
			return errors.New("слишком длинное название")
		}
		if v == "" {
			delete(p.Names, k)
		} else {
			p.Names[k] = v
		}
	}
	if len(p.ParkingLanes) > 60 {
		return errors.New("слишком много полос")
	}
	for i, l := range p.ParkingLanes {
		if len(l.Cam) > 40 || (l.Kind != "p" && l.Kind != "f") || len(l.Pts) < 2 || len(l.Pts) > 16 {
			return fmt.Errorf("полоса %d: неверные данные", i+1)
		}
		for j, pt := range l.Pts {
			if pt[0] < 0 || pt[0] > 1 || pt[1] < 0 || pt[1] > 1 || (j > 0 && pt[0] <= l.Pts[j-1][0]) {
				return fmt.Errorf("полоса %d: точки вне кадра или не слева направо", i+1)
			}
		}
		if l.L0 <= 0.005 || l.L0 > 0.6 || l.L1 <= 0.005 || l.L1 > 0.6 {
			return fmt.Errorf("полоса %d: неверная длина машины", i+1)
		}
		if len(l.Occl) > 8 {
			return fmt.Errorf("полоса %d: слишком много помех", i+1)
		}
		for _, o := range l.Occl {
			if o[0] < 0 || o[1] > 1 || o[0] >= o[1] {
				return fmt.Errorf("полоса %d: неверная помеха", i+1)
			}
		}
	}
	for _, k := range p.ParkingCams {
		if len(k) > 40 {
			return errors.New("слишком длинный ключ камеры")
		}
	}
	return nil
}

type PrefsStore struct {
	mu     sync.RWMutex
	prefs  *Prefs
	store  *Store // reuse its redis client
	loaded bool
}

func (s *PrefsStore) Get(ctx context.Context) Prefs {
	s.mu.RLock()
	p, loaded := s.prefs, s.loaded
	s.mu.RUnlock()
	if p != nil {
		return *p
	}
	if loaded || s.store.rdb == nil {
		return Prefs{}
	}
	val, err := s.store.rdb.Get(ctx, prefsRedisKey).Result()
	var out Prefs
	if err == nil && json.Unmarshal([]byte(val), &out) == nil {
		s.mu.Lock()
		s.prefs, s.loaded = &out, true
		s.mu.Unlock()
		return out
	}
	if errors.Is(err, redis.Nil) {
		s.mu.Lock()
		s.loaded = true
		s.mu.Unlock()
	}
	return Prefs{}
}

func (p Prefs) isEmpty() bool {
	return len(p.Order) == 0 && len(p.Hidden) == 0 && len(p.Names) == 0 && p.Main == "" && len(p.ParkingCams) == 0 &&
		len(p.ParkingLanes) == 0 && len(p.Entrance1) == 0 && len(p.Entrance2) == 0
}

func (s *PrefsStore) empty(ctx context.Context) bool { return s.Get(ctx).isEmpty() }

func (s *PrefsStore) Set(ctx context.Context, p Prefs) {
	s.mu.Lock()
	s.prefs, s.loaded = &p, true
	s.mu.Unlock()
	if s.store.rdb != nil {
		b, _ := json.Marshal(p)
		if err := s.store.rdb.Set(ctx, prefsRedisKey, b, 0).Err(); err != nil {
			slog.Warn("redis prefs set failed", "err", err)
		}
	}
}

func encodePrefsCookie(p Prefs) string {
	b, _ := json.Marshal(p)
	v := base64.RawURLEncoding.EncodeToString(b)
	if len(v) > maxCookieLen {
		return ""
	}
	return v
}

func decodePrefsCookie(v string) (Prefs, bool) {
	var p Prefs
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || json.Unmarshal(b, &p) != nil || p.validate() != nil {
		return Prefs{}, false
	}
	return p, true
}

func (a *App) setPrefsCookie(w http.ResponseWriter, p Prefs) {
	v := encodePrefsCookie(p)
	if v == "" || p.isEmpty() {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: prefsCookie, Value: v, Path: "/", MaxAge: 365 * 24 * 3600,
		HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteLaxMode})
}

func (a *App) restorePrefs(r *http.Request) {
	if !a.prefs.empty(r.Context()) {
		return
	}
	c, err := r.Cookie(prefsCookie)
	if err != nil {
		return
	}
	if p, ok := decodePrefsCookie(c.Value); ok && !p.isEmpty() {
		slog.Info("restored prefs from browser backup")
		a.prefs.Set(r.Context(), p)
	}
}

// ---------- view model ----------

type Item struct {
	Key       string
	Name      string // display name
	OrigName  string
	Address   string
	PlaceID   int
	DoorID    int
	CameraID  int
	AllowOpen bool
	Hidden    bool
	Main      bool
}

func doorKey(d Door) string  { return fmt.Sprintf("d%d-%d", d.PlaceID, d.ID) }
func camKey(c Camera) string { return fmt.Sprintf("c%d", c.ID) }

// buildItems merges devices with prefs: main first, then the saved order,
// then anything new in the original order.
func buildItems(doors []Door, cams []Camera, p Prefs) []Item {
	var items []Item
	for _, d := range doors {
		items = append(items, Item{Key: doorKey(d), OrigName: d.Name, Address: d.Address, PlaceID: d.PlaceID,
			DoorID: d.ID, CameraID: d.CameraID, AllowOpen: d.AllowOpen})
	}
	for _, c := range cams {
		items = append(items, Item{Key: camKey(c), OrigName: c.Name, CameraID: c.ID})
	}
	hidden := map[string]bool{}
	for _, k := range p.Hidden {
		hidden[k] = true
	}
	rank := map[string]int{}
	for i, k := range p.Order {
		rank[k] = i
	}
	mainKey := p.Main
	exists := func(k string) bool {
		for _, it := range items {
			if it.Key == k {
				return true
			}
		}
		return false
	}
	if mainKey == "" || !exists(mainKey) {
		mainKey = ""
		// default: the first visible door with video that can open (a resident's
		// own entrance), then any door with video that can open
		for _, it := range items {
			if it.AllowOpen && it.CameraID > 0 && !hidden[it.Key] {
				mainKey = it.Key
				break
			}
		}
		for _, it := range items {
			if mainKey == "" && it.AllowOpen && it.CameraID > 0 {
				mainKey = it.Key
			}
		}
	}
	for i := range items {
		it := &items[i]
		it.Name = it.OrigName
		if n, ok := p.Names[it.Key]; ok {
			it.Name = n
		}
		it.Hidden = hidden[it.Key] && it.Key != mainKey
		it.Main = it.Key == mainKey
	}
	orig := map[string]int{}
	for i, it := range items {
		orig[it.Key] = i
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Main != b.Main {
			return a.Main
		}
		ra, oka := rank[a.Key]
		rb, okb := rank[b.Key]
		switch {
		case oka && okb:
			return ra < rb
		case oka != okb:
			return oka
		default:
			return orig[a.Key] < orig[b.Key]
		}
	})
	return items
}
