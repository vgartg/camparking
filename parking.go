package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Parking works per camera, for any building with Dom.ru cameras.
//
// Markup (where cars stand) belongs to a camera, not to a user: everyone who
// has the camera in their Dom.ru account shares it. A camera nobody marked is
// tried by the browser of whoever opens the parking tab: if cars are seen, it
// is a street camera and lanes are drawn automatically from where cars stand;
// they improve with every check. The owner's markup is locked; other markup
// may be corrected by anyone who has the camera.
//
// DropMarkup forgets the markup: the camera is tried again automatically.
func (p *ParkingStore) DropMarkup(ctx context.Context, id int) {
	p.mu.Lock()
	p.load(ctx)
	delete(p.markup, id)
	p.mu.Unlock()
	if p.store != nil && p.store.rdb != nil {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.store.rdb.HDel(cctx, markupRedisKey, strconv.Itoa(id))
	}
}

// Results (counts and the annotated frame) are shared per camera as well, and
// residents may re-check a camera only once in a while. The recognition runs
// in the browser of whoever starts the check.

const (
	markupRedisKey   = "domofon:pk:markup"
	resultRedisKey   = "domofon:pk:result"
	migratedRedisKey = "domofon:pk:migrated"
	parkingCooldown  = 5 * time.Minute // residents: minimum age of a camera's last check
	parkingClaimTTL  = 3 * time.Minute // a started check must report back within this
	parkingResultTTL = 24 * time.Hour
	notStreetRecheck = 3 * 24 * time.Hour // a camera without cars is tried again after this
	parkingBodyLimit = 5 << 20
	parkingMaxImg    = 700 << 10
	seenMax          = 200
)

// CamMarkup is the parking markup of one camera.
type CamMarkup struct {
	Parking bool          `json:"parking"`          // a street camera shown on the parking tab
	Auto    bool          `json:"auto,omitempty"`   // lanes are drawn automatically from seen cars
	Locked  bool          `json:"locked,omitempty"` // set by the owner: only the owner may change it
	Lanes   []ParkingLane `json:"lanes,omitempty"`  // Cam is empty here
	Seen    [][5]float64  `json:"seen,omitempty"`   // places where cars were seen: x, y, w, h, times
	Checks  int           `json:"checks,omitempty"` // how many checks fed Seen
	At      int64         `json:"at"`               // last change
}

// CamResult is the latest check of one camera.
type CamResult struct {
	At    int64  `json:"at"`
	Free  int    `json:"free"`
	Maybe int    `json:"maybe,omitempty"` // "probably free" (yellow)
	Cars  int    `json:"cars"`
	Img   string `json:"img,omitempty"` // data:image/jpeg;base64,...
}

type pkClaim struct {
	token string
	by    string
	till  time.Time
}

type ParkingStore struct {
	mu      sync.Mutex
	loaded  bool
	markup  map[int]CamMarkup
	results map[int]CamResult
	claims  map[int]pkClaim
	store   *Store
	migrate sync.Mutex
}

func newParkingStore(s *Store) *ParkingStore {
	return &ParkingStore{store: s, markup: map[int]CamMarkup{}, results: map[int]CamResult{}, claims: map[int]pkClaim{}}
}

func (p *ParkingStore) load(ctx context.Context) {
	if p.loaded {
		return
	}
	p.loaded = true
	if p.store == nil || p.store.rdb == nil {
		return
	}
	if vals, err := p.store.rdb.HGetAll(ctx, markupRedisKey).Result(); err == nil {
		for k, v := range vals {
			id, _ := strconv.Atoi(k)
			var m CamMarkup
			if id > 0 && json.Unmarshal([]byte(v), &m) == nil {
				p.markup[id] = m
			}
		}
	}
	if vals, err := p.store.rdb.HGetAll(ctx, resultRedisKey).Result(); err == nil {
		for k, v := range vals {
			id, _ := strconv.Atoi(k)
			var r CamResult
			if id > 0 && json.Unmarshal([]byte(v), &r) == nil && time.Since(time.Unix(r.At, 0)) < parkingResultTTL {
				p.results[id] = r
			}
		}
	}
}

func (p *ParkingStore) persist(key string, id int, v any) {
	if p.store == nil || p.store.rdb == nil {
		return
	}
	blob, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.store.rdb.HSet(ctx, key, strconv.Itoa(id), blob).Err(); err != nil {
		slog.Warn("parking save failed", "err", err)
	}
}

func (p *ParkingStore) Markup(ctx context.Context, id int) (CamMarkup, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	m, ok := p.markup[id]
	return m, ok
}

func (p *ParkingStore) SetMarkup(ctx context.Context, id int, m CamMarkup) {
	m.At = time.Now().Unix()
	p.mu.Lock()
	p.load(ctx)
	p.markup[id] = m
	p.mu.Unlock()
	p.persist(markupRedisKey, id, m)
}

func (p *ParkingStore) Result(ctx context.Context, id int) (CamResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	r, ok := p.results[id]
	if ok && time.Since(time.Unix(r.At, 0)) > parkingResultTTL {
		return CamResult{}, false
	}
	return r, ok
}

// allMarkup: the markup of every camera, for the backup.
func (p *ParkingStore) allMarkup(ctx context.Context) map[int]CamMarkup {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	out := map[int]CamMarkup{}
	for id, m := range p.markup {
		if id > 0 {
			out[id] = m
		}
	}
	return out
}

// LastAt is the time of the latest check of any camera (for the status page).
func (p *ParkingStore) LastAt(ctx context.Context) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	var last int64
	for _, r := range p.results {
		last = max(last, r.At)
	}
	return last
}

// claim reserves cameras for a check by one user. Residents get only cameras
// whose last check is old enough, and nobody gets a camera someone else is
// checking right now. Cameras without markup can always be tried (that is how
// a street camera is found).
func (p *ParkingStore) claim(ctx context.Context, ids []int, who string, admin bool) (string, []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ctx)
	now := time.Now()
	token := randomToken(12)
	var got []int
	for _, id := range ids {
		if c, ok := p.claims[id]; ok && now.Before(c.till) && c.by != who {
			continue
		}
		m, marked := p.markup[id]
		if !admin && marked && m.Parking {
			if r, ok := p.results[id]; ok && now.Sub(time.Unix(r.At, 0)) < parkingCooldown {
				continue
			}
		}
		p.claims[id] = pkClaim{token: token, by: who, till: now.Add(parkingClaimTTL)}
		got = append(got, id)
	}
	return token, got
}

func (p *ParkingStore) claimedBy(id int, token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.claims[id]
	return ok && token != "" && c.token == token && time.Now().Before(c.till)
}

func (p *ParkingStore) submit(id int, token string, r CamResult) error {
	p.mu.Lock()
	c, ok := p.claims[id]
	if !ok || token == "" || c.token != token || time.Now().After(c.till) {
		p.mu.Unlock()
		return errors.New("проверка устарела, запустите заново")
	}
	r.At = time.Now().Unix()
	p.results[id] = r
	delete(p.claims, id)
	p.mu.Unlock()
	p.persist(resultRedisKey, id, r)
	return nil
}

// nextAllowed: when a resident may check the camera again (0 = now).
func (p *ParkingStore) nextAllowed(id int, admin bool) (int64, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var running string
	if c, ok := p.claims[id]; ok && now.Before(c.till) {
		running = c.by
	}
	if admin {
		return 0, running
	}
	if r, ok := p.results[id]; ok {
		if next := time.Unix(r.At, 0).Add(parkingCooldown); now.Before(next) {
			return next.Unix(), running
		}
	}
	return 0, running
}

// ---------- the owner's markup from the old global settings ----------

// migrateParking moves the owner's markup (kept in the owner's view settings
// by item key) to per-camera markup, locked, once. The owner's other cameras
// are marked as not parking, as the owner chose.
func (a *App) migrateParking(ctx context.Context) {
	p := a.parking
	p.migrate.Lock()
	defer p.migrate.Unlock()
	p.mu.Lock()
	p.load(ctx)
	done := p.markup[0].At != 0
	p.mu.Unlock()
	if done {
		return
	}
	if p.store != nil && p.store.rdb != nil {
		if n, err := p.store.rdb.Exists(ctx, migratedRedisKey).Result(); err == nil && n > 0 {
			p.mu.Lock()
			p.markup[0] = CamMarkup{At: 1}
			p.mu.Unlock()
			return
		} else if err != nil {
			return
		}
	}
	if a.store.Get(ctx) == nil {
		return
	}
	prefs := a.prefs.Get(ctx)
	doors, cams, err := a.devices(ctx, false)
	if err != nil {
		return
	}
	on := map[string]bool{}
	for _, k := range prefs.ParkingCams {
		on[k] = true
	}
	seen := map[int]bool{}
	n := 0
	for _, it := range buildItems(doors, cams, prefs) {
		if it.CameraID == 0 || seen[it.CameraID] {
			continue
		}
		var lanes []ParkingLane
		for _, l := range prefs.ParkingLanes {
			if l.Cam == it.Key {
				l.Cam = ""
				lanes = append(lanes, l)
			}
		}
		parking := on[it.Key] || len(lanes) > 0
		if _, exists := a.parking.Markup(ctx, it.CameraID); exists && !parking {
			continue
		}
		seen[it.CameraID] = true
		a.parking.SetMarkup(ctx, it.CameraID, CamMarkup{Parking: parking, Locked: true, Lanes: lanes})
		n++
	}
	if p.store != nil && p.store.rdb != nil {
		p.store.rdb.Set(ctx, migratedRedisKey, time.Now().Unix(), 0)
	}
	p.mu.Lock()
	p.markup[0] = CamMarkup{At: 1}
	p.mu.Unlock()
	slog.Info("parking markup moved to cameras", "cameras", n)
}

// ---------- the cameras of one user ----------

type parkingCam struct {
	Key    string     `json:"key"`
	Name   string     `json:"name"`
	Camera int        `json:"camera"`
	Markup *CamMarkup `json:"mk,omitempty"`
	Edit   bool       `json:"edit,omitempty"` // this user may change the markup
}

// userCams: the user's cameras (from their own Dom.ru account) with their own
// names, one entry per camera.
func (a *App) userCams(ctx context.Context, pr Principal) ([]Item, error) {
	doors, cams, err := a.devicesFor(ctx, pr, false)
	if err != nil && len(doors) == 0 && len(cams) == 0 {
		return nil, err
	}
	prefs := a.viewPrefs(ctx, pr, doors)
	var out []Item
	seen := map[int]bool{}
	for _, it := range buildItems(doors, cams, prefs) {
		if it.CameraID == 0 || seen[it.CameraID] {
			continue
		}
		seen[it.CameraID] = true
		out = append(out, it)
	}
	return out, nil
}

func (a *App) userCam(ctx context.Context, pr Principal, id int) (Item, bool) {
	list, _ := a.userCams(ctx, pr)
	for _, it := range list {
		if it.CameraID == id {
			return it, true
		}
	}
	return Item{}, false
}

func (a *App) parkingCams(ctx context.Context, pr Principal) ([]parkingCam, error) {
	a.migrateParking(ctx)
	items, err := a.userCams(ctx, pr)
	var list []parkingCam
	for _, it := range items {
		pc := parkingCam{Key: it.Key, Name: it.Name, Camera: it.CameraID}
		if m, ok := a.parking.Markup(ctx, it.CameraID); ok {
			m := m
			for i := range m.Lanes {
				m.Lanes[i].Cam = it.Key // the browser works with this user's keys
			}
			pc.Markup = &m
			pc.Edit = pr.Admin || !m.Locked
		} else {
			pc.Edit = true
		}
		if pr.Demo {
			pc.Edit = false
		}
		list = append(list, pc)
	}
	return list, err
}

// ---------- API ----------

type camState struct {
	Result      *CamResult `json:"result,omitempty"`
	NextAllowed int64      `json:"next_allowed,omitempty"`
	RunningBy   string     `json:"running_by,omitempty"`
}

func (a *App) apiParkingState(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	items, _ := a.userCams(r.Context(), pr)
	out := map[string]camState{}
	for _, it := range items {
		var st camState
		if res, ok := a.parking.Result(r.Context(), it.CameraID); ok {
			st.Result = &res
		}
		st.NextAllowed, st.RunningBy = a.parking.nextAllowed(it.CameraID, pr.Admin)
		out[strconv.Itoa(it.CameraID)] = st
	}
	writeJSON(w, http.StatusOK, map[string]any{"cams": out, "cooldown": int(parkingCooldown.Seconds())})
}

func (a *App) apiParkingClaim(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	var req struct {
		Cams []int `json:"cams"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || len(req.Cams) > 60 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	items, _ := a.userCams(r.Context(), pr)
	mine := map[int]bool{}
	for _, it := range items {
		mine[it.CameraID] = true
	}
	var ids []int
	for _, id := range req.Cams {
		if mine[id] {
			ids = append(ids, id)
		}
	}
	token, got := a.parking.claim(r.Context(), ids, pr.ID+"|"+pr.Display(), pr.Admin)
	if got == nil {
		got = []int{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "cams": got})
}

func (a *App) apiParkingResult(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
		Cams  []struct {
			Camera int `json:"camera"`
			CamResult
		} `json:"cams"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, parkingBodyLimit*4)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	if len(req.Cams) > 30 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные"})
		return
	}
	for _, c := range req.Cams {
		if c.Free < 0 || c.Free > 200 || c.Maybe < 0 || c.Maybe > 200 || c.Cars < 0 || c.Cars > 500 ||
			len(c.Img) > parkingMaxImg || !isJPEGDataURL(c.Img) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные камеры"})
			return
		}
		// a claim is given only for the user's own cameras
		if !a.parking.claimedBy(c.Camera, req.Token) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "проверка устарела, запустите заново"})
			return
		}
	}
	for _, c := range req.Cams {
		if err := a.parking.submit(c.Camera, req.Token, c.CamResult); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiParkingMarkup saves the markup of one of the user's cameras: drawn by hand
// in the editor, or found automatically by the browser.
func (a *App) apiParkingMarkup(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	var req struct {
		Camera  int           `json:"camera"`
		Parking bool          `json:"parking"`
		Auto    bool          `json:"auto"`
		Manual  bool          `json:"manual"` // drawn in the editor (not found automatically)
		Reset   bool          `json:"reset"`  // forget the markup and find it automatically again
		Lanes   []ParkingLane `json:"lanes"`
		Seen    [][5]float64  `json:"seen"`
		Checks  int           `json:"checks"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	if pr.Demo {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "в демо-режиме разметку менять нельзя"})
		return
	}
	if _, ok := a.userCam(r.Context(), pr, req.Camera); !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "это не ваша камера"})
		return
	}
	a.migrateParking(r.Context())
	old, exists := a.parking.Markup(r.Context(), req.Camera)
	if exists && old.Locked && !pr.Admin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "разметку этой камеры настроил владелец сайта"})
		return
	}
	who := "a"
	if !pr.Admin {
		who = pr.ID
	}
	if !a.win.allow("markup:"+who, 120, time.Hour) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "слишком часто, попробуйте позже"})
		return
	}
	if req.Reset {
		a.parking.DropMarkup(r.Context(), req.Camera)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if err := validLanes(req.Lanes); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Seen) > seenMax || req.Checks < 0 || req.Checks > 100000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные"})
		return
	}
	for _, s := range req.Seen {
		if s[0] < 0 || s[0] > 1 || s[1] < 0 || s[1] > 1 || s[2] <= 0 || s[2] > 1 || s[3] <= 0 || s[3] > 1 || s[4] < 1 || s[4] > 99 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные"})
			return
		}
	}
	m := CamMarkup{Parking: req.Parking, Auto: req.Auto, Lanes: req.Lanes, Seen: req.Seen, Checks: req.Checks, Locked: pr.Admin && req.Manual}
	for i := range m.Lanes {
		m.Lanes[i].Cam = ""
	}
	if !m.Parking {
		m.Lanes, m.Auto = nil, false
	}
	a.parking.SetMarkup(r.Context(), req.Camera, m)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func validLanes(lanes []ParkingLane) error {
	if len(lanes) > 30 {
		return errors.New("слишком много полос")
	}
	for i, l := range lanes {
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
	return nil
}

// isJPEGDataURL accepts only a real base64 JPEG (or nothing): this picture is
// shown to other users, so no other content may get through.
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
