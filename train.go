package main

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Frames for training the parking network. The same private workflow that
// takes backups asks GET /api/train-frames every half hour in the daytime
// (GitHub OIDC token pinned to that repository, like /api/backup). The frames
// of the parking cameras come back sealed to the owner's backup key: only the
// owner can open them, GitHub keeps them three days.

type trainFrame struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	JPEG string `json:"jpeg"`
}

func (a *App) apiTrainFrames(w http.ResponseWriter, r *http.Request) {
	if !a.win.allow("train", 6, time.Hour) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.Contains(backupRepoID(), "PLACEHOLDER") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, err := verifyGitHubToken(r.Context(), tok, githubJWKS.key, time.Now()); err != nil {
		slog.Warn("train frames request rejected", "err", err)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	prefs := a.prefs.Get(r.Context())
	doors, cams, err := a.devices(r.Context(), false)
	if err != nil {
		http.Error(w, "unavailable", http.StatusBadGateway)
		return
	}
	out := struct {
		At     int64        `json:"at"`
		Frames []trainFrame `json:"frames"`
	}{At: time.Now().Unix()}
	for _, it := range buildItems(doors, cams, prefs) {
		if it.CameraID == 0 || !slices.Contains(prefs.ParkingCams, it.Key) {
			continue
		}
		data, err := a.sharedSnapshot(r.Context(), a.domru, 0, 0, it.CameraID, true)
		if err != nil {
			slog.Warn("train frame unavailable", "cam", it.Key, "err", err)
			continue
		}
		out.Frames = append(out.Frames, trainFrame{Key: it.Key, Name: it.Name, JPEG: base64.StdEncoding.EncodeToString(data)})
	}
	if len(out.Frames) == 0 {
		http.Error(w, "frames unavailable", http.StatusBadGateway)
		return
	}
	plain, _ := json.Marshal(out)
	enc, err := encryptBackup(plain, backupPubKey())
	if err != nil {
		slog.Error("train frames encryption failed", "err", err)
		http.Error(w, "failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(enc)
}
