package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/templates/*.html
var templateFS embed.FS

//go:embed web/static
var staticFS embed.FS

const backupCookie = "dw_backup"

type App struct {
	cfg      Config
	sessions *Sessions
	limiter  *Limiter
	store    *Store
	prefs    *PrefsStore
	parking  *ParkingHistory
	domru    *Domru
	pages    map[string]*template.Template

	pendingMu sync.Mutex
	pending   *pendingLogin

	snapMu    sync.Mutex
	snapCache map[string]snapEntry
}

type pendingLogin struct {
	Phone    string
	Accounts []Account
	Chosen   *Account
	Expires  time.Time
}

type snapEntry struct {
	data []byte
	at   time.Time
}

func newApp(cfg Config) (*App, error) {
	crypt := newCrypter(cfg.deriveKey("storage"))
	store, err := newStore(cfg.RedisURL, crypt)
	if err != nil {
		return nil, err
	}
	a := &App{
		cfg:       cfg,
		sessions:  &Sessions{key: cfg.deriveKey("session"), secure: !cfg.InsecureDev},
		limiter:   newLimiter(),
		store:     store,
		prefs:     &PrefsStore{store: store},
		parking:   &ParkingHistory{store: store},
		domru:     newDomru(cfg.DomruBaseURL, store),
		pages:     map[string]*template.Template{},
		snapCache: map[string]snapEntry{},
	}
	for _, p := range []string{"login", "setup", "home", "parking"} {
		t, err := template.New("").Funcs(template.FuncMap{"asset": assetURL}).ParseFS(templateFS, "web/templates/layout.html", "web/templates/nav.html", "web/templates/"+p+".html")
		if err != nil {
			return nil, err
		}
		a.pages[p] = t
	}
	return a, nil
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "web/static")
	files := http.StripPrefix("/static/", http.FileServer(http.FS(static)))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/models/") || strings.HasPrefix(r.URL.Path, "/static/vendor/") {
			w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
		} else {
			if r.URL.Query().Get("v") != "" {
				w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
		}
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginSubmit)

	mux.Handle("POST /logout", a.auth(a.logout))
	mux.Handle("GET /{$}", a.auth(a.home))
	mux.Handle("GET /setup", a.auth(a.setupPage))
	mux.Handle("POST /setup/phone", a.auth(a.setupPhone))
	mux.Handle("POST /setup/account", a.auth(a.setupAccount))
	mux.Handle("POST /setup/sms", a.auth(a.setupSMS))
	mux.Handle("POST /setup/password", a.auth(a.setupPassword))
	mux.Handle("POST /setup/forget", a.auth(a.setupForget))
	mux.Handle("GET /api/snapshot", a.auth(a.apiSnapshot))
	mux.Handle("POST /api/open", a.auth(a.apiOpen))
	mux.Handle("GET /api/stream/{camera}", a.auth(a.apiStream))
	mux.Handle("GET /api/diag", a.auth(a.apiDiag))
	mux.Handle("GET /api/diag/stream/{camera}", a.auth(a.apiDiagStream))
	mux.Handle("GET /api/prefs", a.auth(a.apiPrefsGet))
	mux.Handle("POST /api/prefs", a.auth(a.apiPrefsSave))
	mux.Handle("GET /parking", a.auth(a.parkingPage))
	mux.Handle("GET /api/parking/history", a.auth(a.apiParkingHistory))
	mux.Handle("POST /api/parking/observe", a.auth(a.apiParkingObserve))
	mux.Handle("POST /api/parking/reset", a.auth(a.apiParkingReset))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; style-src 'self'; script-src 'self'; connect-src 'self'; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		next.ServeHTTP(w, r)
	})
}

// auth requires a valid session; state-changing requests must come from our own origin.
func (a *App) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.sessions.valid(r) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && !sameOrigin(r) {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		a.restoreFromBackup(r)
		a.restorePrefs(r)
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	})
}

func sameOrigin(r *http.Request) bool {
	// Modern browsers say exactly where a request comes from.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // non-browser client: the session cookie (SameSite=Strict) still applies
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

func (a *App) restoreFromBackup(r *http.Request) {
	if a.store.Get(r.Context()) != nil {
		return
	}
	c, err := r.Cookie(backupCookie)
	if err != nil {
		return
	}
	if creds, err := a.store.fromBackup(c.Value); err == nil {
		slog.Info("restored Dom.ru session from browser backup")
		a.store.Set(r.Context(), creds)
	}
}

func (a *App) setBackup(w http.ResponseWriter, creds *Creds) {
	http.SetCookie(w, &http.Cookie{Name: backupCookie, Value: a.store.backup(creds), Path: "/",
		MaxAge: 180 * 24 * 3600, HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteStrictMode})
}

func (a *App) clearBackup(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: backupCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteStrictMode})
}

func (a *App) render(w http.ResponseWriter, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		slog.Error("render", "page", page, "err", err)
	}
}

// ---------- site login ----------

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	if a.sessions.valid(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	a.render(w, "login", nil)
}

func (a *App) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	now := time.Now()
	data := map[string]any{"Username": r.FormValue("username")}
	if !sameOrigin(r) {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	if !a.limiter.allowed(ip, now) {
		slog.Warn("login rate limited", "ip", ip)
		w.WriteHeader(http.StatusTooManyRequests)
		data["Error"] = "Слишком много неудачных попыток. Подождите 15 минут."
		a.render(w, "login", data)
		return
	}
	userOK := constantEqual(r.FormValue("username"), a.cfg.Username)
	passOK := constantEqual(r.FormValue("password"), a.cfg.Password)
	if !(userOK && passOK) {
		a.limiter.fail(ip, now)
		slog.Warn("login failed", "ip", ip)
		time.Sleep(700 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		data["Error"] = "Неверный логин или пароль."
		a.render(w, "login", data)
		return
	}
	slog.Info("login ok", "ip", ip)
	a.sessions.issue(w, a.cfg.Username)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	a.sessions.clear(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- home ----------

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	creds := a.store.Get(r.Context())
	if creds == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.domru.Devices(ctx)
	if errors.Is(err, ErrNotLoggedIn) {
		a.clearBackup(w)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if c := a.store.Get(r.Context()); c != nil {
		a.setBackup(w, c)
	}
	prefs := a.prefs.Get(r.Context())
	a.setPrefsCookie(w, prefs)
	items := buildItems(doors, cams, prefs)
	visible := 0
	for _, it := range items {
		if !it.Hidden {
			visible++
		}
	}
	data := map[string]any{"Items": items, "Visible": visible, "Nav": "home"}
	if err != nil {
		slog.Warn("devices", "err", err)
		data["Error"] = err.Error()
	}
	a.render(w, "home", data)
}

// ---------- Dom.ru login (setup) ----------

func (a *App) getPending() *pendingLogin {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if a.pending == nil || time.Now().After(a.pending.Expires) {
		return nil
	}
	return a.pending
}

func (a *App) setupPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, "setup", map[string]any{"Step": "phone", "LoggedIn": a.store.Get(r.Context()) != nil})
}

func (a *App) setupError(w http.ResponseWriter, step string, err error, extra map[string]any) {
	slog.Warn("setup", "step", step, "err", err)
	data := map[string]any{"Step": step, "Error": err.Error()}
	for k, v := range extra {
		data[k] = v
	}
	a.render(w, "setup", data)
}

func (a *App) setupPhone(w http.ResponseWriter, r *http.Request) {
	phone, err := normalizePhone(r.FormValue("phone"))
	if err != nil {
		a.setupError(w, "phone", err, nil)
		return
	}
	accounts, err := a.domru.Accounts(r.Context(), phone)
	if err != nil {
		a.setupError(w, "phone", err, nil)
		return
	}
	var usable []Account
	for _, acc := range accounts {
		if acc.AccountID != nil {
			usable = append(usable, acc)
		}
	}
	if len(usable) == 0 {
		a.setupError(w, "phone", errors.New("к этому номеру не привязано ни одного договора Дом.ру; попробуйте вход по номеру договора и паролю"), nil)
		return
	}
	a.pendingMu.Lock()
	a.pending = &pendingLogin{Phone: phone, Accounts: usable, Expires: time.Now().Add(15 * time.Minute)}
	a.pendingMu.Unlock()
	a.render(w, "setup", map[string]any{"Step": "accounts", "Phone": phone, "Accounts": usable})
}

func (a *App) setupAccount(w http.ResponseWriter, r *http.Request) {
	p := a.getPending()
	if p == nil {
		a.setupError(w, "phone", errors.New("сессия входа истекла, начните заново"), nil)
		return
	}
	idx, err := strconv.Atoi(r.FormValue("account"))
	if err != nil || idx < 0 || idx >= len(p.Accounts) {
		a.setupError(w, "accounts", errors.New("выберите договор"), map[string]any{"Phone": p.Phone, "Accounts": p.Accounts})
		return
	}
	acc := p.Accounts[idx]
	if err := a.domru.RequestSMS(r.Context(), p.Phone, acc); err != nil {
		a.setupError(w, "accounts", err, map[string]any{"Phone": p.Phone, "Accounts": p.Accounts})
		return
	}
	a.pendingMu.Lock()
	p.Chosen = &acc
	a.pendingMu.Unlock()
	a.render(w, "setup", map[string]any{"Step": "sms", "Phone": p.Phone})
}

func (a *App) setupSMS(w http.ResponseWriter, r *http.Request) {
	p := a.getPending()
	if p == nil || p.Chosen == nil {
		a.setupError(w, "phone", errors.New("сессия входа истекла, начните заново"), nil)
		return
	}
	creds, err := a.domru.ConfirmSMS(r.Context(), p.Phone, *p.Chosen, r.FormValue("code"))
	if err != nil {
		a.setupError(w, "sms", err, map[string]any{"Phone": p.Phone})
		return
	}
	a.finishLogin(w, r, creds)
}

func (a *App) setupPassword(w http.ResponseWriter, r *http.Request) {
	creds, err := a.domru.PasswordLogin(r.Context(), r.FormValue("login"), r.FormValue("password"))
	if err != nil {
		a.setupError(w, "phone", err, nil)
		return
	}
	a.finishLogin(w, r, creds)
}

func (a *App) finishLogin(w http.ResponseWriter, r *http.Request, creds *Creds) {
	a.pendingMu.Lock()
	a.pending = nil
	a.pendingMu.Unlock()
	a.store.Set(r.Context(), creds)
	a.setBackup(w, creds)
	slog.Info("Dom.ru login ok", "operator", creds.OperatorID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) setupForget(w http.ResponseWriter, r *http.Request) {
	a.store.Clear(r.Context())
	a.clearBackup(w)
	http.Redirect(w, r, "/setup", http.StatusSeeOther)
}

// ---------- API ----------

func qInt(r *http.Request, key string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(key))
	if n < 0 {
		return 0
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (a *App) apiSnapshot(w http.ResponseWriter, r *http.Request) {
	place, door, cam := qInt(r, "place"), qInt(r, "door"), qInt(r, "camera")
	if cam == 0 && (place == 0 || door == 0) {
		http.Error(w, "bad params", http.StatusBadRequest)
		return
	}
	key := r.URL.RawQuery
	a.snapMu.Lock()
	if e, ok := a.snapCache[key]; ok && time.Since(e.at) < 1500*time.Millisecond {
		a.snapMu.Unlock()
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(e.data)
		return
	}
	a.snapMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	hd := r.URL.Query().Get("hd") == "1"
	data, err := a.domru.Snapshot(ctx, place, door, cam, hd)
	if err != nil && cam != 0 && place != 0 && door != 0 {
		data, err = a.domru.Snapshot(ctx, place, door, 0, hd) // fall back to the door preview
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	a.snapMu.Lock()
	a.snapCache[key] = snapEntry{data: data, at: time.Now()}
	a.snapMu.Unlock()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
}

func (a *App) apiOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Place int `json:"place"`
		Door  int `json:"door"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Place <= 0 || req.Door <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	slog.Info("open door", "place", req.Place, "door", req.Door, "ip", clientIP(r))
	if err := a.domru.OpenDoor(r.Context(), req.Place, req.Door); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) apiStream(w http.ResponseWriter, r *http.Request) {
	cam, err := strconv.Atoi(r.PathValue("camera"))
	if err != nil || cam <= 0 {
		http.Error(w, "bad camera", http.StatusBadRequest)
		return
	}
	body, err := a.domru.OpenStream(r.Context(), cam, r.URL.Query().Get("light") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer body.Close()
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "video/x-flv")
	w.Header().Set("Cache-Control", "no-store")
	buf := make([]byte, 32*1024)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

func (a *App) apiDiag(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, took, err := a.domru.Ping(ctx)
	res := map[string]any{
		"domru_api_status": status,
		"domru_api_ms":     took.Milliseconds(),
		"logged_in":        a.store.Get(r.Context()) != nil,
		"redis":            a.store.rdb != nil,
	}
	if err != nil {
		res["domru_api_error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) apiDiagStream(w http.ResponseWriter, r *http.Request) {
	cam, err := strconv.Atoi(r.PathValue("camera"))
	if err != nil || cam <= 0 {
		http.Error(w, "bad camera", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, a.domru.ProbeStream(ctx, cam, r.URL.Query().Get("light") == "1"))
}

func (a *App) apiPrefsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.prefs.Get(r.Context()))
}

func (a *App) apiPrefsSave(w http.ResponseWriter, r *http.Request) {
	var p Prefs
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := p.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.prefs.Set(r.Context(), p)
	a.setPrefsCookie(w, p)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type parkingCam struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Place  int    `json:"place,omitempty"`
	Door   int    `json:"door,omitempty"`
	Camera int    `json:"camera,omitempty"`
	Hidden bool   `json:"hidden,omitempty"`
}

func (a *App) parkingPage(w http.ResponseWriter, r *http.Request) {
	if a.store.Get(r.Context()) == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.domru.Devices(ctx)
	data := map[string]any{"Nav": "parking"}
	if err != nil {
		data["Error"] = err.Error()
	}
	prefs := a.prefs.Get(r.Context())
	var list []parkingCam
	for _, it := range buildItems(doors, cams, prefs) {
		list = append(list, parkingCam{Key: it.Key, Name: it.Name, Place: it.PlaceID, Door: it.DoorID, Camera: it.CameraID, Hidden: it.Hidden})
	}
	boot, _ := json.Marshal(map[string]any{"cams": list, "prefs": prefs})
	data["Boot"] = template.JS(boot) // json.Marshal escapes <, > and &
	a.render(w, "parking", data)
}

var (
	assetMu   sync.Mutex
	assetHash = map[string]string{}
)

// assetURL returns /static/<path>?v=<content hash> so long-cached files refresh after updates.
func assetURL(path string) string {
	assetMu.Lock()
	defer assetMu.Unlock()
	h, ok := assetHash[path]
	if !ok {
		data, err := staticFS.ReadFile("web/static/" + path)
		if err == nil {
			sum := sha256.Sum256(data)
			h = hex.EncodeToString(sum[:4])
		}
		assetHash[path] = h
	}
	return "/static/" + path + "?v=" + h
}
