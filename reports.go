package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Residents report parking mistakes: a point on the analysed picture, what is
// wrong there and an optional comment. The owner sees them in the admin panel
// and fixes the markup.

const (
	reportsRedisKey = "domofon:reports"
	reportsMax      = 25
	reportsTTL      = 30 * 24 * time.Hour
	reportMaxImg    = 300 << 10
	reportMaxText   = 500
)

var reportKinds = map[string]bool{"taken": true, "missed": true, "other": true}

type ParkingReport struct {
	ID       string       `json:"id"`
	At       int64        `json:"at"`
	By       string       `json:"by"`
	UserID   string       `json:"uid"`
	Cam      string       `json:"cam"`
	Camera   int          `json:"camera,omitempty"`
	Auto     bool         `json:"auto,omitempty"`   // the camera had automatic markup
	Locked   bool         `json:"locked,omitempty"` // the owner's markup
	CamName  string       `json:"cam_name"`
	Kind     string       `json:"kind"`
	Points   [][2]float64 `json:"points,omitempty"`
	HasPoint bool         `json:"has_point"`
	Comment  string       `json:"comment,omitempty"`
	ResultAt int64        `json:"result_at,omitempty"`
	Img      string       `json:"img"`
}

type ReportsStore struct {
	mu     sync.Mutex
	list   []ParkingReport
	loaded bool
	store  *Store
}

func (s *ReportsStore) load(ctx context.Context) {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.store == nil || s.store.rdb == nil {
		return
	}
	if val, err := s.store.rdb.Get(ctx, reportsRedisKey).Bytes(); err == nil {
		_ = json.Unmarshal(val, &s.list)
	}
}

func (s *ReportsStore) save() {
	if s.store == nil || s.store.rdb == nil {
		return
	}
	blob, _ := json.Marshal(s.list)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.rdb.Set(ctx, reportsRedisKey, blob, reportsTTL).Err(); err != nil {
		slog.Warn("reports save failed", "err", err)
	}
}

func (s *ReportsStore) add(ctx context.Context, r ParkingReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load(ctx)
	s.list = append([]ParkingReport{r}, s.list...)
	if len(s.list) > reportsMax {
		s.list = s.list[:reportsMax]
	}
	s.save()
}

func (s *ReportsStore) all(ctx context.Context) []ParkingReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load(ctx)
	return slices.Clone(s.list)
}

func (s *ReportsStore) remove(ctx context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load(ctx)
	s.list = slices.DeleteFunc(s.list, func(r ParkingReport) bool { return r.ID == id })
	s.save()
}

// cleanText keeps a comment printable and short: it is shown only to the
// owner and always as text, never as HTML.
func cleanText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || (!unicode.IsControl(r) && r != utf8.RuneError) {
			return r
		}
		return -1
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max])
	}
	return s
}

func (a *App) apiParkingReport(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	var req struct {
		Cam      string       `json:"cam"`
		Kind     string       `json:"kind"`
		Points   [][2]float64 `json:"points"`
		Comment  string       `json:"comment"`
		ResultAt int64        `json:"result_at"`
		Img      string       `json:"img"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, reportMaxImg+8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	badPt := len(req.Points) > 5
	for _, p := range req.Points {
		badPt = badPt || p[0] < 0 || p[0] > 1 || p[1] < 0 || p[1] > 1
	}
	if !reportKinds[req.Kind] || badPt || req.Img == "" || len(req.Img) > reportMaxImg || !isJPEGDataURL(req.Img) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверные данные"})
		return
	}
	var item Item
	if items, _ := a.userCams(r.Context(), pr); true {
		for _, it := range items {
			if it.Key == req.Cam {
				item = it
			}
		}
	}
	if item.CameraID == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "это не ваша камера"})
		return
	}
	who := "a"
	if !pr.Admin {
		who = pr.ID
	}
	if !a.win.allow("report:"+who, 10, 24*time.Hour) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Слишком много сообщений за день, попробуйте завтра"})
		return
	}
	name := item.Name
	mk, _ := a.parking.Markup(r.Context(), item.CameraID)
	a.reports.add(r.Context(), ParkingReport{
		ID: randomToken(9), At: time.Now().Unix(), By: pr.Display(), UserID: who,
		Cam: req.Cam, Camera: item.CameraID, CamName: name, Auto: mk.Auto, Locked: mk.Locked, Kind: req.Kind, Points: req.Points, HasPoint: len(req.Points) > 0,
		Comment: cleanText(req.Comment, reportMaxText), ResultAt: req.ResultAt, Img: req.Img,
	})
	slog.Info("parking report", "cam", req.Cam, "kind", req.Kind)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) apiAdminReports(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"reports": a.reports.all(r.Context())})
}

func (a *App) apiAdminReportDelete(w http.ResponseWriter, r *http.Request) {
	a.reports.remove(r.Context(), r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
