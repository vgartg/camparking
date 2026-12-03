package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"
)

// Parking history: every analysis on the parking tab reports where parked cars
// were seen (normalised boxes). Over time this shows where cars usually stand,
// so free places can be found without hand-drawn zones.

const (
	parkingRedisKey   = "domofon:parking"
	parkingMaxObs     = 400
	parkingMaxBoxes   = 80
	parkingMaxCams    = 40
	parkingMinObsGap  = 45 * time.Second
	parkingBodyLimit  = 64 << 10
	parkingRedisWrite = 5 * time.Second
)

type ParkingObs struct {
	T int64        `json:"t"`
	B [][4]float32 `json:"b"`
}

type ParkingHistory struct {
	mu     sync.Mutex
	data   map[string][]ParkingObs
	loaded bool
	store  *Store
}

func (h *ParkingHistory) load(ctx context.Context) {
	if h.loaded {
		return
	}
	h.loaded = true
	h.data = map[string][]ParkingObs{}
	if h.store.rdb == nil {
		return
	}
	val, err := h.store.rdb.Get(ctx, parkingRedisKey).Bytes()
	if err == nil {
		_ = json.Unmarshal(val, &h.data)
	}
}

func (h *ParkingHistory) snapshot(ctx context.Context) map[string][]ParkingObs {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.load(ctx)
	out := make(map[string][]ParkingObs, len(h.data))
	for k, v := range h.data {
		out[k] = v
	}
	return out
}

// add records one observation; returns false if it came too soon after the previous one.
func (h *ParkingHistory) add(ctx context.Context, cam string, boxes [][4]float32) bool {
	h.mu.Lock()
	h.load(ctx)
	list := h.data[cam]
	now := time.Now()
	if n := len(list); n > 0 && now.Sub(time.Unix(list[n-1].T, 0)) < parkingMinObsGap {
		h.mu.Unlock()
		return false
	}
	if _, ok := h.data[cam]; !ok && len(h.data) >= parkingMaxCams {
		h.mu.Unlock()
		return false
	}
	list = append(list, ParkingObs{T: now.Unix(), B: boxes})
	if len(list) > parkingMaxObs {
		list = list[len(list)-parkingMaxObs:]
	}
	h.data[cam] = list
	blob, _ := json.Marshal(h.data)
	h.mu.Unlock()
	h.persist(blob)
	return true
}

func (h *ParkingHistory) reset(cam string) {
	h.mu.Lock()
	h.load(context.Background())
	if cam == "" {
		h.data = map[string][]ParkingObs{}
	} else {
		delete(h.data, cam)
	}
	blob, _ := json.Marshal(h.data)
	h.mu.Unlock()
	h.persist(blob)
}

func (h *ParkingHistory) persist(blob []byte) {
	if h.store.rdb == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), parkingRedisWrite)
	defer cancel()
	if err := h.store.rdb.Set(ctx, parkingRedisKey, blob, 0).Err(); err != nil {
		slog.Warn("parking history save failed", "err", err)
	}
}

func validBoxes(in [][4]float32) ([][4]float32, error) {
	if len(in) > parkingMaxBoxes {
		return nil, errors.New("слишком много машин")
	}
	out := make([][4]float32, 0, len(in))
	for _, b := range in {
		for _, v := range b {
			if math.IsNaN(float64(v)) || v < 0 || v > 1.001 {
				return nil, errors.New("координаты вне кадра")
			}
		}
		if b[2] <= 0 || b[3] <= 0 || b[0]+b[2] > 1.001 || b[1]+b[3] > 1.001 {
			return nil, errors.New("координаты вне кадра")
		}
		for i := range b {
			b[i] = float32(math.Round(float64(b[i])*1000) / 1000)
		}
		out = append(out, b)
	}
	return out, nil
}

func (a *App) apiParkingHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.parking.snapshot(r.Context()))
}

func (a *App) apiParkingObserve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cam   string       `json:"c"`
		Boxes [][4]float32 `json:"b"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, parkingBodyLimit)).Decode(&req); err != nil || req.Cam == "" || len(req.Cam) > 40 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	boxes, err := validBoxes(req.Boxes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"saved": a.parking.add(r.Context(), req.Cam, boxes)})
}

func (a *App) apiParkingReset(w http.ResponseWriter, r *http.Request) {
	a.parking.reset(r.URL.Query().Get("c"))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
