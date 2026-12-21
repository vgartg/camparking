package main

import (
	"encoding/json"
	"net/http"
	"slices"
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
	LastSeen int64  `json:"last_seen,omitempty"`
	Traffic  int64  `json:"traffic"`
	Demo     bool   `json:"demo,omitempty"`
}

type entranceCam struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	E1   bool   `json:"e1"`
	E2   bool   `json:"e2"`
}

func (a *App) apiAdminState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, _ := a.users.List(ctx)
	seen, traffic := a.lastSeen(ctx), a.traffic.Users(ctx)
	views := make([]residentView, 0, len(list))
	for _, u := range list {
		views = append(views, residentView{ID: u.ID, Name: u.Name, Entrance: u.Entrance, Apt: u.Apt, Login: maskLogin(u.Login),
			Created: u.Created, Disabled: u.Disabled, LastSeen: seen[u.ID], Traffic: traffic[u.ID], Demo: u.Demo})
	}
	prefs := a.prefs.Get(ctx)
	var cams []entranceCam
	if doors, cs, err := a.devices(ctx, false); err == nil {
		for _, it := range buildItems(doors, cs, prefs) {
			if it.CameraID == 0 {
				continue
			}
			cams = append(cams, entranceCam{ID: it.CameraID, Name: it.Name,
				E1: slices.Contains(prefs.Entrance1, it.CameraID), E2: slices.Contains(prefs.Entrance2, it.CameraID)})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"residents": views,
		"cameras":   cams,
		"backup":    a.users.Backup(ctx),
		"live":      a.gate.Stats(),
		"traffic":   a.traffic.Month(ctx),
		"now":       time.Now().Unix(),
	})
}

// maskLogin hides most of a phone or contract number on the owner's screen.
func maskLogin(l string) string {
	r := []rune(l)
	if len(r) <= 4 {
		return l
	}
	out := make([]rune, len(r))
	for i, c := range r {
		if i < 2 || i >= len(r)-2 || c == '+' {
			out[i] = c
		} else {
			out[i] = '•'
		}
	}
	return string(out)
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

// apiAdminEntrances sets which cameras are hidden by default for each entrance.
func (a *App) apiAdminEntrances(w http.ResponseWriter, r *http.Request) {
	var req struct {
		E1 []int `json:"e1"`
		E2 []int `json:"e2"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || len(req.E1) > 100 || len(req.E2) > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "неверный запрос"})
		return
	}
	p := a.prefs.Get(r.Context())
	p.Entrance1, p.Entrance2 = req.E1, req.E2
	a.prefs.Set(r.Context(), p)
	a.setPrefsCookie(w, p)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
