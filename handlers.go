package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	domru    *Domru
	pages    map[string]*template.Template

	pendingMu sync.Mutex
	pending   *pendingLogin

	snapMu    sync.Mutex
	snapCache map[string]*snapEntry

	users   *UsersStore
	gate    *StreamGate
	traffic *Traffic
	parking *ParkingShared

	devMu    sync.Mutex
	devAt    time.Time
	devDoors []Door
	devCams  []Camera

	seenMu sync.Mutex
	seen   map[string]time.Time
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
	err  error
	done chan struct{} // closed when the fetch finished; shared by concurrent viewers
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
		domru:     newDomru(cfg.DomruBaseURL, store),
		pages:     map[string]*template.Template{},
		snapCache: map[string]*snapEntry{},
		users:     &UsersStore{store: store, signKey: cfg.deriveKey("users-backup")},
		gate:      newStreamGate(3, 3*time.Minute, time.Minute, time.Duration(cfg.ResidentLiveMinutes)*time.Minute),
		traffic:   &Traffic{store: store},
		parking:   &ParkingShared{store: store},
		seen:      map[string]time.Time{},
	}
	for _, p := range []string{"login", "setup", "home", "parking", "admin"} {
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
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		data, _ := staticFS.ReadFile("web/static/favicon.ico")
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=604800")
		w.Write(data)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginSubmit)

	mux.Handle("POST /logout", a.auth(a.logout))
	mux.Handle("GET /{$}", a.auth(a.home))
	mux.Handle("GET /parking", a.auth(a.parkingPage))
	mux.Handle("GET /api/snapshot", a.auth(a.apiSnapshot))
	mux.Handle("GET /api/stream/{camera}", a.auth(a.apiStream))
	mux.Handle("GET /api/live/check", a.auth(a.apiLiveCheck))
	mux.Handle("GET /api/parking/state", a.auth(a.apiParkingState))
	mux.Handle("POST /api/parking/claim", a.auth(a.apiParkingClaim))
	mux.Handle("POST /api/parking/result", a.auth(a.apiParkingResult))

	// owner only
	mux.Handle("GET /setup", a.admin(a.setupPage))
	mux.Handle("POST /setup/phone", a.admin(a.setupPhone))
	mux.Handle("POST /setup/account", a.admin(a.setupAccount))
	mux.Handle("POST /setup/sms", a.admin(a.setupSMS))
	mux.Handle("POST /setup/password", a.admin(a.setupPassword))
	mux.Handle("POST /setup/forget", a.admin(a.setupForget))
	mux.Handle("POST /api/open", a.admin(a.apiOpen))
	mux.Handle("GET /api/diag", a.admin(a.apiDiag))
	mux.Handle("GET /api/diag/stream/{camera}", a.admin(a.apiDiagStream))
	mux.Handle("GET /api/prefs", a.admin(a.apiPrefsGet))
	mux.Handle("POST /api/prefs", a.admin(a.apiPrefsSave))
	mux.Handle("GET /admin", a.admin(a.adminPage))
	mux.Handle("GET /api/admin/state", a.admin(a.apiAdminState))
	mux.Handle("POST /api/admin/residents", a.admin(a.apiAdminCreate))
	mux.Handle("POST /api/admin/residents/{id}/{action}", a.admin(a.apiAdminAction))
	mux.Handle("POST /api/admin/restore", a.admin(a.apiAdminRestore))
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
		pr, ok := a.resolve(r)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			a.sessions.clear(w)
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && !sameOrigin(r) {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		if pr.Admin {
			a.restoreFromBackup(r)
			a.restorePrefs(r)
		} else {
			a.seenMu.Lock()
			a.seen[pr.ID] = time.Now()
			a.seenMu.Unlock()
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, pr)))
	})
}

// admin is auth plus "owner only".
func (a *App) admin(next http.HandlerFunc) http.Handler {
	return a.auth(func(w http.ResponseWriter, r *http.Request) {
		if !principalFrom(r).Admin {
			if strings.HasPrefix(r.URL.Path, "/api/") || r.Method != http.MethodGet {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		next(w, r)
	})
}

// resolve turns the session cookie into a principal; residents must still exist,
// be enabled and carry the current account version (password resets log out).
func (a *App) resolve(r *http.Request) (Principal, bool) {
	subj, ok := a.sessions.subject(r)
	if !ok {
		return Principal{}, false
	}
	if subj == "a" {
		return Principal{Admin: true, Login: a.cfg.Username}, true
	}
	parts := strings.Split(subj, ":")
	if len(parts) != 3 {
		return Principal{}, false
	}
	res, found := a.users.Get(r.Context(), parts[1])
	if !found || res.Disabled || strconv.Itoa(res.Ver) != parts[2] {
		return Principal{}, false
	}
	return Principal{ID: res.ID, Login: res.Login, Name: res.Name}, true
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
	if _, ok := a.resolve(r); ok {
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
	subject := "a"
	if !(userOK && passOK) {
		if res, ok := a.users.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password")); ok {
			subject = "r:" + res.ID + ":" + strconv.Itoa(res.Ver)
			userOK, passOK = true, true
		}
	}
	if !(userOK && passOK) {
		a.limiter.fail(ip, now)
		slog.Warn("login failed", "ip", ip)
		time.Sleep(700 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		data["Error"] = "Неверный логин или пароль."
		a.render(w, "login", data)
		return
	}
	slog.Info("login ok", "ip", ip, "who", subject[:1])
	a.sessions.issue(w, subject)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	a.sessions.clear(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- home ----------

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	creds := a.store.Get(r.Context())
	if creds == nil {
		if !pr.Admin {
			a.render(w, "home", map[string]any{"Nav": "home", "Admin": false, "Error": "Камеры временно недоступны: владелец ещё не подключил аккаунт Дом.ру."})
			return
		}
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.devices(ctx, pr.Admin)
	if errors.Is(err, ErrNotLoggedIn) && pr.Admin {
		a.clearBackup(w)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	prefs := a.prefs.Get(r.Context())
	if pr.Admin {
		if c := a.store.Get(r.Context()); c != nil {
			a.setBackup(w, c)
		}
		a.setPrefsCookie(w, prefs)
	}
	items := buildItems(doors, cams, prefs)
	if !pr.Admin {
		shown := items[:0]
		for _, it := range items {
			if !it.Hidden {
				it.AllowOpen = false
				shown = append(shown, it)
			}
		}
		items = shown
	}
	visible := 0
	for _, it := range items {
		if !it.Hidden {
			visible++
		}
	}
	data := map[string]any{"Items": items, "Visible": visible, "Nav": "home", "Admin": pr.Admin}
	if err != nil {
		slog.Warn("devices", "err", err)
		data["Error"] = err.Error()
	}
	a.render(w, "home", data)
}

// devices returns the account's doors and cameras, cached for a few minutes so
// many viewers don't turn into many Dom.ru requests. The owner always gets fresh data.
func (a *App) devices(ctx context.Context, fresh bool) ([]Door, []Camera, error) {
	a.devMu.Lock()
	defer a.devMu.Unlock()
	if !fresh && a.devDoors != nil && time.Since(a.devAt) < 10*time.Minute {
		return a.devDoors, a.devCams, nil
	}
	doors, cams, err := a.domru.Devices(ctx)
	if err == nil {
		a.devDoors, a.devCams, a.devAt = doors, cams, time.Now()
	} else if a.devDoors != nil && !errors.Is(err, ErrNotLoggedIn) {
		return a.devDoors, a.devCams, nil
	}
	return doors, cams, err
}

// residentAllowed: residents may see cameras the owner shows on the main page
// and the parking cameras, nothing the owner hid.
func (a *App) residentAllowed(ctx context.Context, place, door, cam int) bool {
	doors, cams, err := a.devices(ctx, false)
	if err != nil {
		return false
	}
	prefs := a.prefs.Get(ctx)
	parking := map[string]bool{}
	for _, k := range prefs.ParkingCams {
		parking[k] = true
	}
	for _, it := range buildItems(doors, cams, prefs) {
		if it.Hidden && !parking[it.Key] {
			continue
		}
		if it.DoorID != 0 && place == it.PlaceID && door == it.DoorID && (cam == 0 || cam == it.CameraID) {
			return true
		}
		if it.DoorID == 0 && place == 0 && door == 0 && cam == it.CameraID {
			return true
		}
		if it.DoorID != 0 && place == 0 && door == 0 && cam == it.CameraID {
			return true
		}
	}
	return false
}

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
	pr := principalFrom(r)
	if !pr.Admin && !a.residentAllowed(r.Context(), place, door, cam) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	hd := r.URL.Query().Get("hd") == "1"
	key := fmt.Sprintf("%d/%d/%d/%v", place, door, cam, hd)
	// One Dom.ru request per camera every few seconds, however many people watch.
	ttl := 4 * time.Second
	if hd {
		ttl = 20 * time.Second
	}
	a.snapMu.Lock()
	e, ok := a.snapCache[key]
	if ok && e.done != nil {
		select {
		case <-e.done:
			if time.Since(e.at) >= ttl || e.err != nil && time.Since(e.at) >= time.Second {
				ok = false
			}
		default: // a fetch is in flight: wait for it below
		}
	}
	if !ok {
		e = &snapEntry{done: make(chan struct{})}
		a.snapCache[key] = e
		a.snapMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		data, err := a.domru.Snapshot(ctx, place, door, cam, hd)
		if err != nil && cam != 0 && place != 0 && door != 0 {
			data, err = a.domru.Snapshot(ctx, place, door, 0, hd) // fall back to the door preview
		}
		cancel()
		e.data, e.err, e.at = data, err, time.Now()
		close(e.done)
	} else {
		a.snapMu.Unlock()
	}
	select {
	case <-e.done:
	case <-r.Context().Done():
		return
	}
	if e.err != nil {
		http.Error(w, e.err.Error(), http.StatusBadGateway)
		return
	}
	kind := trSnapAdmin
	if !pr.Admin {
		kind = trSnapRes
	}
	a.traffic.Add(kind, len(e.data))
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(e.data)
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
	pr := principalFrom(r)
	ctx := r.Context()
	kind := trStreamAdmin
	if !pr.Admin {
		if !a.residentAllowed(ctx, 0, 0, cam) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		limit, release, gerr := a.gate.Acquire(pr.ID)
		if gerr != nil {
			ge := gerr.(*gateError)
			secs := int(ge.retryAfter.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": ge.msg, "retry_after": secs})
			return
		}
		defer release()
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
		kind = trStreamRes
	}
	body, err := a.domru.OpenStream(ctx, cam, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer body.Close()
	go func() { <-ctx.Done(); body.Close() }() // ends resident sessions on time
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
			a.traffic.Add(kind, n)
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
	pr := principalFrom(r)
	if a.store.Get(r.Context()) == nil {
		if pr.Admin {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.devices(ctx, false)
	data := map[string]any{"Nav": "parking", "Admin": pr.Admin}
	if err != nil {
		data["Error"] = err.Error()
	}
	prefs := a.prefs.Get(r.Context())
	parking := map[string]bool{}
	for _, k := range prefs.ParkingCams {
		parking[k] = true
	}
	var list []parkingCam
	for _, it := range buildItems(doors, cams, prefs) {
		if !pr.Admin && !parking[it.Key] {
			continue
		}
		list = append(list, parkingCam{Key: it.Key, Name: it.Name, Place: it.PlaceID, Door: it.DoorID, Camera: it.CameraID, Hidden: it.Hidden})
	}
	bootPrefs := map[string]any{"pc": prefs.ParkingCams, "pl": prefs.ParkingLanes}
	boot, _ := json.Marshal(map[string]any{"cams": list, "prefs": bootPrefs, "admin": pr.Admin, "cooldown": int(parkingCooldown.Seconds())})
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

func (a *App) apiLiveCheck(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	if pr.Admin {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	st := a.gate.Stats()
	if ge := a.gate.Check(pr.ID); ge != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": ge.msg, "retry_after": int(ge.retryAfter.Seconds()) + 1})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session_sec": int(st.SessionMin * 60)})
}
