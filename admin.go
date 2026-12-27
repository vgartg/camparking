package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// ---------- owner's page: residents, entrances, limits, traffic ----------

func (a *App) adminPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, "admin", a.pageData(r, "admin", map[string]any{}))
}

type residentView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Entrance int    `json:"entrance"`
	Apt      int    `json:"apt"`
	Login    string `json:"login"`
	Created  int64  `json:"created"`
	Disabled bool   `json:"disabled"`
	AutoOff  bool   `json:"auto_off,omitempty"`
	LastSeen int64  `json:"last_seen,omitempty"`
	Traffic  int64  `json:"traffic"`
	Demo     bool   `json:"demo,omitempty"`
}

func (a *App) apiAdminState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, _ := a.users.List(ctx)
	seen, traffic := a.lastSeen(ctx), a.traffic.Users(ctx)
	views := make([]residentView, 0, len(list))
	for _, u := range list {
		views = append(views, residentView{ID: u.ID, Name: u.Name, Entrance: u.Entrance, Apt: u.Apt, Login: u.Login,
			Created: u.Created, Disabled: u.Disabled, AutoOff: u.AutoOff, LastSeen: seen[u.ID], Traffic: traffic[u.ID], Demo: u.Demo})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"residents":     views,
		"backup":        a.users.Backup(ctx),
		"live":          a.gate.Stats(),
		"traffic":       a.traffic.Month(ctx),
		"owner_traffic": traffic["a"],
		"last_backup":   a.lastBackupAt(r.Context()),
		"now":           time.Now().Unix(),
		"totp":          a.totp.Enabled(ctx),
	})
}

func (a *App) apiAdminAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, action := r.PathValue("id"), r.PathValue("action")
	var err error
	switch action {
	case "block":
		_, err = a.users.SetDisabled(ctx, id, true)
	case "unblock":
		_, err = a.users.SetDisabled(ctx, id, false)
	case "delete":
		if err = a.users.Delete(ctx, id); err == nil {
			a.forgetAccount(ctx, id)
			a.traffic.Forget(id)
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown action"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backup": a.users.Backup(ctx)})
}

// apiAdminRestore brings residents back after the free Key Value lost its data.
func (a *App) apiAdminRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Blob string `json:"blob"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	ok, err := a.users.Restore(r.Context(), req.Blob)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"restored": ok})
}
