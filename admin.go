package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// ---------- owner's admin page: residents, limits, traffic ----------

func (a *App) adminPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, "admin", map[string]any{"Nav": "admin", "Admin": true})
}

type residentView struct {
	ID       string `json:"id"`
	Login    string `json:"login"`
	Name     string `json:"name"`
	Created  int64  `json:"created"`
	Disabled bool   `json:"disabled"`
	LastSeen int64  `json:"last_seen,omitempty"`
}

func (a *App) apiAdminState(w http.ResponseWriter, r *http.Request) {
	list, _ := a.users.List(r.Context())
	a.seenMu.Lock()
	views := make([]residentView, 0, len(list))
	for _, u := range list {
		v := residentView{ID: u.ID, Login: u.Login, Name: u.Name, Created: u.Created, Disabled: u.Disabled}
		if t, ok := a.seen[u.ID]; ok {
			v.LastSeen = t.Unix()
		}
		views = append(views, v)
	}
	a.seenMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"residents": views,
		"backup":    a.users.Backup(r.Context()),
		"live":      a.gate.Stats(),
		"traffic":   a.traffic.Month(r.Context()),
		"parking":   a.parking.state(r.Context(), false),
		"now":       time.Now().Unix(),
	})
}

func (a *App) apiAdminCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	res, pw, err := a.users.Create(r.Context(), req.Login, req.Name, a.cfg.Username)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"login": res.Login, "password": pw, "backup": a.users.Backup(r.Context())})
}

func (a *App) apiAdminAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	var err error
	out := map[string]any{}
	switch action {
	case "reset":
		var pw string
		pw, err = a.users.ResetPassword(r.Context(), id)
		out["password"] = pw
	case "disable":
		err = a.users.SetDisabled(r.Context(), id, true)
	case "enable":
		err = a.users.SetDisabled(r.Context(), id, false)
	case "delete":
		err = a.users.Delete(r.Context(), id)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown action"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	out["backup"] = a.users.Backup(r.Context())
	writeJSON(w, http.StatusOK, out)
}

// apiAdminRestore brings residents back after the free Key Value lost its data.
func (a *App) apiAdminRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Blob string `json:"blob"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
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
