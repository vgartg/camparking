package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/binary"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	reports *ReportsStore

	backupHashKey []byte
	canon         *canonical
	notices       *NoticeStore
	status        *statusProbe
	totp          *TOTP
	lastBackup    atomic.Int64

	devMu    sync.Mutex
	devAt    time.Time
	devDoors []Door
	devCams  []Camera

	seenMu   sync.Mutex
	capMu    sync.Mutex // guards capAt and capOver (monthly traffic cap)
	capAt    time.Time
	capOver  bool
	seen     map[string]time.Time
	seenSave map[string]time.Time

	accMu    sync.Mutex
	accounts map[string]*account
	joins    *joins
	win      *Window
	demo     demoGate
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
		cfg:           cfg,
		sessions:      &Sessions{key: cfg.deriveKey("session"), secure: !cfg.InsecureDev},
		limiter:       newLimiter(),
		store:         store,
		prefs:         &PrefsStore{store: store},
		domru:         newDomru(cfg.DomruBaseURL, store),
		pages:         map[string]*template.Template{},
		snapCache:     map[string]*snapEntry{},
		users:         &UsersStore{store: store, signKey: cfg.deriveKey("users-backup")},
		gate:          newStreamGate(3, 3*time.Minute, time.Minute, time.Duration(cfg.ResidentLiveMinutes)*time.Minute),
		traffic:       &Traffic{store: store},
		parking:       &ParkingShared{store: store},
		reports:       &ReportsStore{store: store},
		backupHashKey: cfg.deriveKey("backup-hash"),
		canon:         newCanonical(),
		notices:       &NoticeStore{store: store},
		status:        &statusProbe{started: time.Now()},
		totp:          &TOTP{store: store},
		seen:          map[string]time.Time{},
		seenSave:      map[string]time.Time{},
		accounts:      map[string]*account{},
		joins:         &joins{m: map[string]*joinState{}},
		win:           &Window{},
	}
	for _, p := range []string{"login", "setup", "home", "parking", "admin", "join", "account", "privacy", "consent", "terms", "license", "help", "status"} {
		t, err := template.New("").Funcs(template.FuncMap{"asset": assetURL, "version": appVersion, "year": func() int { return time.Now().In(moscow).Year() }}).ParseFS(templateFS, "web/templates/layout.html", "web/templates/nav.html", "web/templates/"+p+".html")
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
		if serveGzipped(w, r, static) {
			return
		}
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		data, _ := staticFS.ReadFile("web/static/favicon.ico")
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=604800")
		w.Write(data)
	})
	mux.HandleFunc("GET /api/backup", a.apiBackup)
	mux.HandleFunc("GET /api/train-frames", a.apiTrainFrames)
	mux.HandleFunc("GET /api/migrate-export", a.apiMigrateExport)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Instance", a.canon.instance)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.loginSubmit)
	mux.HandleFunc("POST /login/2fa", a.loginSecondStep)
	mux.HandleFunc("GET /privacy", a.staticPage("privacy"))
	mux.HandleFunc("GET /consent", a.staticPage("consent"))
	mux.HandleFunc("GET /terms", a.staticPage("terms"))
	mux.HandleFunc("GET /license", a.staticPage("license"))
	mux.HandleFunc("GET /help", a.staticPage("help"))
	mux.HandleFunc("GET /status", a.statusPage)
	mux.HandleFunc("GET /join", a.joinPage)
	mux.Handle("POST /join/phone", a.public(a.joinPhone))
	mux.Handle("POST /join/account", a.public(a.joinAccount))
	mux.Handle("POST /join/sms", a.public(a.joinSMS))
	mux.Handle("POST /join/password", a.public(a.joinPassword))
	mux.HandleFunc("GET /join/profile", a.joinProfilePage)
	mux.Handle("POST /join/profile", a.public(a.joinProfile))

	mux.Handle("POST /logout", a.auth(a.logout))
	mux.Handle("GET /account", a.resident(a.accountPage))
	mux.Handle("POST /account/profile", a.resident(a.accountProfile))
	mux.Handle("POST /account/password", a.resident(a.accountPassword))
	mux.Handle("POST /account/delete", a.resident(a.accountDelete))
	mux.Handle("POST /api/open", a.auth(a.apiOpen))
	mux.Handle("GET /api/prefs", a.auth(a.apiPrefsGet))
	mux.Handle("POST /api/prefs", a.auth(a.apiPrefsSave))
	mux.Handle("GET /api/parking/frame/{key}", a.auth(a.apiParkingFrame))
	mux.Handle("GET /{$}", a.auth(a.home))
	mux.Handle("GET /parking", a.auth(a.parkingPage))
	mux.Handle("GET /api/snapshot", a.auth(a.apiSnapshot))
	mux.Handle("GET /api/stream/{camera}", a.auth(a.apiStream))
	mux.Handle("GET /api/live/check", a.auth(a.apiLiveCheck))
	mux.Handle("GET /api/parking/state", a.auth(a.apiParkingState))
	mux.Handle("POST /api/parking/claim", a.auth(a.apiParkingClaim))
	mux.Handle("POST /api/parking/result", a.auth(a.apiParkingResult))
	mux.Handle("POST /api/parking/report", a.auth(a.apiParkingReport))

	// owner only
	mux.Handle("GET /setup", a.admin(a.setupPage))
	mux.Handle("POST /setup/phone", a.admin(a.setupPhone))
	mux.Handle("POST /setup/account", a.admin(a.setupAccount))
	mux.Handle("POST /setup/sms", a.admin(a.setupSMS))
	mux.Handle("POST /setup/password", a.admin(a.setupPassword))
	mux.Handle("POST /setup/forget", a.admin(a.setupForget))
	mux.Handle("GET /api/diag", a.admin(a.apiDiag))
	mux.Handle("GET /api/diag/stream/{camera}", a.admin(a.apiDiagStream))
	mux.Handle("GET /admin", a.admin(a.adminPage))
	mux.Handle("GET /api/admin/state", a.admin(a.apiAdminState))
	mux.Handle("POST /api/admin/entrances", a.admin(a.apiAdminEntrances))
	mux.Handle("POST /api/admin/demo", a.admin(a.apiAdminDemo))
	mux.Handle("POST /api/admin/residents/{id}/{action}", a.admin(a.apiAdminAction))
	mux.Handle("POST /api/admin/restore", a.admin(a.apiAdminRestore))
	mux.Handle("GET /api/admin/reports", a.admin(a.apiAdminReports))
	// camera archive: residents see only their own cameras (checked inside)
	mux.Handle("GET /api/archive/{camera}", a.auth(a.apiArchive))
	mux.Handle("GET /api/archive/{camera}/events", a.auth(a.apiArchiveEvents))
	mux.Handle("POST /api/admin/restore-file", a.admin(a.apiAdminRestoreFile))
	mux.Handle("POST /api/admin/migrate-ticket", a.admin(a.apiAdminMigrateTicket))
	mux.Handle("GET /api/admin/notices", a.admin(a.apiAdminNotices))
	mux.Handle("POST /api/admin/2fa/setup", a.admin(a.apiAdmin2FASetup))
	mux.Handle("POST /api/admin/2fa/enable", a.admin(a.apiAdmin2FAEnable))
	mux.Handle("POST /api/admin/2fa/disable", a.admin(a.apiAdmin2FADisable))
	mux.Handle("POST /api/admin/notices/clear", a.admin(a.apiAdminNoticesClear))
	mux.Handle("POST /api/admin/check-access", a.admin(a.apiAdminCheckAccess))
	mux.Handle("POST /api/admin/reports/{id}/delete", a.admin(a.apiAdminReportDelete))
	return a.canon.middleware(securityHeaders(a.meter(mux)))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; style-src 'self'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self'; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if r.URL.Path == "/parking" || strings.HasPrefix(r.URL.Path, "/static/vendor/ort-") {
			// (the runtime's worker scripts need the same policy as the page)
			// cross-origin isolation lets the neural network use several CPU threads
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Cross-Origin-Embedder-Policy", "require-corp")
		}
		next.ServeHTTP(w, r)
	})
}

// public: state-changing requests without a session must still come from our own origin.
func (a *App) public(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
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
			// Leave the cookie alone: a browser may simply not have sent it this
			// time, and wiping it here logged people out for no reason.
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
			a.restoreResident(r, pr.ID)
			a.markSeen(pr.ID)
		}
		a.sessions.refresh(w, r)
		w.Header().Set("Cache-Control", "no-store")
		if who, ok := r.Context().Value(meterKey{}).(*string); ok {
			*who = pr.meterID()
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, pr)))
	})
}

// admin is auth plus "owner only".
func (a *App) admin(next http.HandlerFunc) http.Handler {
	return a.auth(func(w http.ResponseWriter, r *http.Request) {
		if !principalFrom(r).Admin {
			// for anyone but the owner these pages do not exist
			if strings.HasPrefix(r.URL.Path, "/api/") || r.Method != http.MethodGet {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			notFoundHome(w)
			return
		}
		next(w, r)
	})
}

// resident is auth plus "residents only" (the owner has no resident account).
func (a *App) resident(next http.HandlerFunc) http.Handler {
	return a.auth(func(w http.ResponseWriter, r *http.Request) {
		if principalFrom(r).Admin {
			if r.Method != http.MethodGet {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		next(w, r)
	})
}

// resolve turns the session cookie into a principal; residents must still exist,
// be enabled and carry the current account version (a new password or a block
// signs them out everywhere).
func (a *App) resolve(r *http.Request) (Principal, bool) {
	subj, ok := a.sessions.subject(r)
	if !ok {
		return Principal{}, false
	}
	if subj == "a" {
		return Principal{Admin: true, Login: a.cfg.Username}, true
	}
	parts := strings.Split(subj, ":")
	if len(parts) != 4 {
		return Principal{}, false
	}
	res, found := a.users.Get(r.Context(), parts[1])
	if !found {
		if c, err := r.Cookie(acctCookie); err == nil {
			res, found = a.users.RestoreOwn(r.Context(), c.Value)
			found = found && res.ID == parts[1]
		}
	}
	if !found || res.Disabled || strconv.Itoa(res.Ver) != parts[2] {
		return Principal{}, false
	}
	return Principal{ID: res.ID, Login: res.Login, Name: res.Name, Entrance: res.Entrance, TempPW: res.TempPW, ViaDomru: parts[3] == "d", Demo: res.Demo}, true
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
		MaxAge: 180 * 24 * 3600, HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteLaxMode})
}

func (a *App) clearBackup(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: backupCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: a.sessions.secure, SameSite: http.SameSiteLaxMode})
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
	a.render(w, "login", map[string]any{"Deleted": r.URL.Query().Get("deleted") == "1"})
}

func (a *App) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	now := time.Now()
	data := map[string]any{"Username": r.FormValue("username")}
	if !sameOrigin(r) {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	login := normLogin(r.FormValue("username"))
	if !a.limiter.allowed(ip, login, now) {
		slog.Warn("login rate limited", "ip", ip)
		w.WriteHeader(http.StatusTooManyRequests)
		data["Error"] = "Слишком много неудачных попыток. Подождите 15 минут."
		a.render(w, "login", data)
		return
	}
	userOK := constantEqual(r.FormValue("username"), a.cfg.Username)
	passOK := constantEqual(r.FormValue("password"), a.cfg.Password)
	subject := "a"
	var res Resident
	if !(userOK && passOK) {
		var ok bool
		if res, ok = a.users.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password")); !ok {
			// after a lost Key Value: the resident's own copy in this browser
			if c, err := r.Cookie(acctCookie); err == nil {
				if own, restored := a.users.RestoreOwn(r.Context(), c.Value); restored && own.hasLogin(login) {
					res, ok = a.users.Authenticate(r.Context(), r.FormValue("username"), r.FormValue("password"))
				}
			}
		}
		if ok {
			subject = residentSubject(res, "p")
			userOK, passOK = true, true
		}
	}
	if !(userOK && passOK) {
		a.limiter.fail(ip, login, now)
		slog.Warn("login failed", "ip", ip)
		time.Sleep(700 * time.Millisecond)
		w.WriteHeader(http.StatusUnauthorized)
		data["Error"] = "Неверный логин или пароль."
		a.render(w, "login", data)
		return
	}
	if subject == "a" && a.totp.Enabled(r.Context()) {
		a.startSecondStep(w, r)
		return
	}
	slog.Info("login ok", "ip", ip, "who", subject[:1])
	a.sessions.issue(w, subject)
	if res.ID != "" {
		a.keepResidentCopies(w, res, nil)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	a.sessions.clear(w)
	if !principalFrom(r).Admin { // a shared computer keeps nothing of the resident
		a.dropCookie(w, resBackupCook)
		a.dropCookie(w, acctCookie)
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------- home ----------

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	if a.credsFor(r.Context(), pr) == nil {
		if !pr.Admin {
			a.render(w, "home", a.pageData(r, "home", map[string]any{"NoDomru": true}))
			return
		}
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.devicesFor(ctx, pr, pr.Admin)
	if errors.Is(err, ErrNotLoggedIn) {
		if pr.Admin {
			a.clearBackup(w)
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		a.dropCookie(w, resBackupCook)
		a.render(w, "home", a.pageData(r, "home", map[string]any{"NoDomru": true}))
		return
	}
	prefs := a.viewPrefs(r.Context(), pr, doors)
	if pr.Admin {
		if c := a.store.Get(r.Context()); c != nil {
			a.setBackup(w, c)
		}
		a.setPrefsCookie(w, prefs)
	}
	items := buildItems(doors, cams, prefs)
	visible := 0
	for _, it := range items {
		if !it.Hidden {
			visible++
		}
	}
	data := map[string]any{"Items": items, "Visible": visible}
	if err != nil {
		slog.Warn("devices", "err", err)
		data["Error"] = "Дом.ру не ответил, показаны сохранённые данные"
	}
	a.render(w, "home", a.pageData(r, "home", data))
}

// pageData adds what every page of a signed-in user needs.
func (a *App) pageData(r *http.Request, nav string, data map[string]any) map[string]any {
	pr := principalFrom(r)
	data["Nav"] = nav
	data["Admin"] = pr.Admin
	data["Archive"] = pr.Admin || a.cfg.ArchiveAll
	data["Resident"] = !pr.Admin
	data["Greeting"] = firstName(pr.Name)
	data["TempPW"] = pr.TempPW
	_, err := r.Cookie("dw_hide_tmp")
	data["HideTempNotice"] = err == nil
	return data
}

func firstName(name string) string {
	f := strings.Fields(name)
	if len(f) == 0 {
		return ""
	}
	return f[0]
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
	if !a.owns(r.Context(), pr, place, door, cam) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	data, err := a.sharedSnapshot(r.Context(), a.domruFor(pr), place, door, cam, r.URL.Query().Get("hd") == "1")
	if err != nil {
		http.Error(w, "snapshot unavailable", http.StatusBadGateway)
		return
	}
	a.countTraffic(pr, false, len(data))
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
}

// sharedSnapshot asks Dom.ru for a camera frame at most once every few seconds
// however many people watch; concurrent viewers wait for the same request.
// Callers check access first.
func (a *App) sharedSnapshot(ctx context.Context, d *Domru, place, door, cam int, hd bool) ([]byte, error) {
	key := fmt.Sprintf("%d/%d/%d/%v", place, door, cam, hd)
	ttl := 4 * time.Second
	if hd {
		ttl = 20 * time.Second
	}
	a.snapMu.Lock()
	e, ok := a.snapCache[key]
	if ok {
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
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		data, err := d.Snapshot(fctx, place, door, cam, hd)
		if err != nil && cam != 0 && place != 0 && door != 0 {
			data, err = d.Snapshot(fctx, place, door, 0, hd) // fall back to the door preview
		}
		cancel()
		e.data, e.err, e.at = data, err, time.Now()
		close(e.done)
	} else {
		a.snapMu.Unlock()
	}
	select {
	case <-e.done:
		return e.data, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
	pr := principalFrom(r)
	if !pr.Admin {
		allowed := false
		if doors, _, err := a.devicesFor(r.Context(), pr, false); err == nil {
			for _, d := range doors {
				if d.PlaceID == req.Place && d.ID == req.Door && d.AllowOpen {
					allowed = true
				}
			}
		}
		if !allowed {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Эта дверь не из вашего договора"})
			return
		}
		if !a.win.allow("open:"+pr.ID, 6, time.Minute) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Слишком часто, подождите минуту"})
			return
		}
	}
	if pr.Demo {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "demo": true})
		return
	}
	slog.Info("open door", "who", pr.Display(), "ip", clientIP(r))
	if err := a.domruFor(pr).OpenDoor(r.Context(), req.Place, req.Door); err != nil {
		slog.Warn("open door failed", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Дом.ру не открыл дверь, попробуйте ещё раз"})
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
	if !pr.Admin {
		if !a.owns(ctx, pr, 0, 0, cam) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if a.overCap(ctx) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": capMsg, "retry_after": 3600})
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
	}
	body, err := a.domruFor(pr).OpenStream(ctx, cam, false)
	if err != nil {
		slog.Warn("stream", "err", err)
		http.Error(w, "stream unavailable", http.StatusBadGateway)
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
			a.countTraffic(pr, true, n)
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
		"client_ip":        clientIP(r),
		"forwarded_hops":   len(strings.Split(r.Header.Get("X-Forwarded-For"), ",")),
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
	pr := principalFrom(r)
	if pr.Admin {
		writeJSON(w, http.StatusOK, a.prefs.Get(r.Context()))
		return
	}
	doors, _, _ := a.devicesFor(r.Context(), pr, false)
	writeJSON(w, http.StatusOK, a.viewPrefs(r.Context(), pr, doors))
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
	pr := principalFrom(r)
	if !pr.Admin {
		a.setResidentPrefs(r.Context(), pr.ID, p)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
	if pr.Admin && a.store.Get(r.Context()) == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	// parking always uses the owner's street cameras and markup
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	doors, cams, err := a.devices(ctx, false)
	data := map[string]any{}
	if err != nil {
		data["Error"] = "Камеры парковки сейчас недоступны"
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
		list = append(list, parkingCam{Key: it.Key, Name: it.Name, Camera: it.CameraID, Hidden: it.Hidden})
	}
	bootPrefs := map[string]any{"pc": prefs.ParkingCams, "pl": prefs.ParkingLanes}
	boot, _ := json.Marshal(map[string]any{"cams": list, "prefs": bootPrefs, "admin": pr.Admin, "cooldown": int(parkingCooldown.Seconds())})
	data["Boot"] = template.JS(boot) // json.Marshal escapes <, > and &
	a.render(w, "parking", a.pageData(r, "parking", data))
}

// apiParkingFrame returns a full-size frame of a parking camera taken through
// the owner's account; residents only get the cameras marked for parking.
func (a *App) apiParkingFrame(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	key := r.PathValue("key")
	prefs := a.prefs.Get(r.Context())
	if !pr.Admin && !slices.Contains(prefs.ParkingCams, key) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	doors, cams, err := a.devices(r.Context(), false)
	if err != nil {
		http.Error(w, "unavailable", http.StatusBadGateway)
		return
	}
	var item *Item
	for _, it := range buildItems(doors, cams, prefs) {
		if it.Key == key {
			it := it
			item = &it
		}
	}
	if item == nil || item.CameraID == 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	data, err := a.sharedSnapshot(r.Context(), a.domru, 0, 0, item.CameraID, true)
	if err != nil {
		http.Error(w, "frame unavailable", http.StatusBadGateway)
		return
	}
	a.countTraffic(pr, false, len(data))
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(data)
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
	if a.overCap(r.Context()) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": capMsg, "retry_after": 3600})
		return
	}
	if ge := a.gate.Check(pr.ID); ge != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": ge.msg, "retry_after": int(ge.retryAfter.Seconds()) + 1})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session_sec": int(st.SessionMin * 60)})
}

// notFoundHome answers 404 and sends the browser to the home page.
func notFoundHome(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	io.WriteString(w, `<!doctype html><html lang="ru"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/"><title>Страница не найдена</title></head><body><p>Страница не найдена. <a href="/">На главную</a></p></body></html>`)
}

// serveGzipped serves big files (the neural network and its runtime) that are
// kept gzipped in the repository: as they are to browsers that accept gzip,
// unpacked on the fly to the rest. X-Size tells the real size for progress bars.
func serveGzipped(w http.ResponseWriter, r *http.Request, static fs.FS) bool {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	if !strings.HasSuffix(name, ".wasm") && !strings.HasSuffix(name, ".onnx") {
		return false
	}
	data, err := fs.ReadFile(static, name+".gz")
	if err != nil || len(data) < 18 {
		return false
	}
	h := w.Header()
	h.Set("Vary", "Accept-Encoding")
	h.Set("X-Size", strconv.FormatUint(uint64(binary.LittleEndian.Uint32(data[len(data)-4:])), 10))
	if strings.HasSuffix(name, ".wasm") {
		h.Set("Content-Type", "application/wasm")
	} else {
		h.Set("Content-Type", "application/octet-stream")
	}
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
		return true
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		http.Error(w, "broken file", http.StatusInternalServerError)
		return true
	}
	io.Copy(w, zr)
	return true
}
