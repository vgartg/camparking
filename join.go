package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sign-in and registration of residents through their own Dom.ru account:
// by phone (SMS) or by contract number and password. The apartment (Dom.ru
// place) identifies the site account, so every way of signing in leads to the
// same account.

const (
	joinCookie = "dw_join"
	joinTTL    = 15 * time.Minute
	maxJoins   = 300
)

type joinState struct {
	Phone    string
	Accounts []Account
	Chosen   *Account
	// set after Dom.ru accepted the login, while the profile is not filled yet
	Creds   *Creds
	Place   int
	Login   string
	Demo    bool
	Expires time.Time
}

type joins struct {
	mu sync.Mutex
	m  map[string]*joinState
}

func (j *joins) get(r *http.Request) (string, *joinState) {
	c, err := r.Cookie(joinCookie)
	if err != nil {
		return "", nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	st := j.m[c.Value]
	if st == nil || time.Now().After(st.Expires) {
		delete(j.m, c.Value)
		return "", nil
	}
	return c.Value, st
}

func (j *joins) put(st *joinState) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	for k, v := range j.m {
		if now.After(v.Expires) {
			delete(j.m, k)
		}
	}
	if len(j.m) >= maxJoins {
		return "", errors.New("Слишком много входов одновременно, попробуйте через несколько минут")
	}
	st.Expires = now.Add(joinTTL)
	tok := randomToken(18)
	j.m[tok] = st
	return tok, nil
}

func (j *joins) drop(tok string) {
	j.mu.Lock()
	delete(j.m, tok)
	j.mu.Unlock()
}

// ---------- rate limits for things that cost Dom.ru requests or SMS ----------

type Window struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

// allow records a hit for key unless there were already n within per.
func (w *Window) allow(key string, n int, per time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hits == nil {
		w.hits = map[string][]time.Time{}
	}
	now := time.Now()
	ts := prune(w.hits[key], now.Add(-per))
	if len(ts) >= n {
		w.hits[key] = ts
		return false
	}
	w.hits[key] = append(ts, now)
	if len(w.hits) > 10000 { // keep memory bounded
		for k, v := range w.hits {
			if len(prune(v, now.Add(-time.Hour))) == 0 {
				delete(w.hits, k)
			}
		}
	}
	return true
}

func (a *App) joinAllowed(r *http.Request, kind, key string) error {
	ip := clientIP(r)
	switch kind {
	case "lookup": // list of contracts by phone
		if !a.win.allow("lk:ip:"+ip, 10, time.Hour) || !a.win.allow("lk:all", 120, time.Hour) {
			return errors.New("Слишком много попыток. Попробуйте через час")
		}
	case "sms":
		if !a.win.allow("sms:ph:"+key, 1, time.Minute) {
			return errors.New("Код уже отправлен, новый можно запросить через минуту")
		}
		if !a.win.allow("sms:ip:"+ip, 5, time.Hour) || !a.win.allow("sms:ph1h:"+key, 5, time.Hour) || !a.win.allow("sms:all", 60, time.Hour) {
			return errors.New("Слишком много SMS. Попробуйте через час")
		}
	case "code", "password":
		if !a.win.allow(kind+":ip:"+ip, 10, 15*time.Minute) || !a.win.allow(kind+":all", 200, 15*time.Minute) {
			return errors.New("Слишком много попыток. Подождите 15 минут")
		}
	}
	return nil
}

// ---------- pages ----------

func (a *App) joinRender(w http.ResponseWriter, step string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["Step"] = step
	a.render(w, "join", data)
}

func (a *App) joinFail(w http.ResponseWriter, step string, err error, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["Error"] = err.Error()
	w.WriteHeader(http.StatusBadRequest)
	a.joinRender(w, step, data)
}

// friendly turns Dom.ru errors into words; details stay in the log.
func friendly(err error, fallback string) error {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		slog.Warn("dom.ru", "status", ue.Status)
		if ue.Status == 401 || ue.Status == 403 || ue.Status == 400 {
			return errors.New(fallback)
		}
		return errors.New("Дом.ру сейчас не отвечает, попробуйте позже")
	}
	if err != nil {
		slog.Warn("dom.ru", "err", err)
		return errors.New("Дом.ру сейчас не отвечает, попробуйте позже")
	}
	return nil
}

func (a *App) joinPage(w http.ResponseWriter, r *http.Request) {
	a.joinRender(w, "start", nil)
}

func (a *App) joinPhone(w http.ResponseWriter, r *http.Request) {
	phone, err := normalizePhone(r.FormValue("phone"))
	if err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	if phone == demoPhone {
		a.joinDemoPhone(w, r)
		return
	}
	if err := a.joinAllowed(r, "lookup", phone); err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	accounts, err := a.domru.Accounts(ctx, phone)
	if err != nil {
		a.joinFail(w, "start", friendly(err, "Не удалось найти договоры по этому номеру"), nil)
		return
	}
	var usable []Account
	for _, acc := range accounts {
		if acc.AccountID != nil {
			usable = append(usable, acc)
		}
	}
	if len(usable) == 0 {
		a.joinFail(w, "start", errors.New("К этому номеру не привязан договор Дом.ру. Попробуйте вход по номеру договора"), nil)
		return
	}
	if len(usable) > 20 {
		usable = usable[:20]
	}
	tok, err := a.joins.put(&joinState{Phone: phone, Accounts: usable})
	if err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	a.setCookie(w, joinCookie, tok, joinTTL)
	a.joinRender(w, "accounts", map[string]any{"Phone": phone, "Accounts": usable})
}

func (a *App) joinAccount(w http.ResponseWriter, r *http.Request) {
	_, st := a.joins.get(r)
	if st == nil || st.Phone == "" {
		a.joinFail(w, "start", errors.New("Время входа истекло, начните заново"), nil)
		return
	}
	idx, err := strconv.Atoi(r.FormValue("account"))
	if err != nil || idx < 0 || idx >= len(st.Accounts) {
		a.joinFail(w, "accounts", errors.New("Выберите договор"), map[string]any{"Phone": st.Phone, "Accounts": st.Accounts})
		return
	}
	if err := a.joinAllowed(r, "sms", st.Phone); err != nil {
		a.joinFail(w, "accounts", err, map[string]any{"Phone": st.Phone, "Accounts": st.Accounts})
		return
	}
	if st.Demo { // no SMS: the code is shown to the owner on the residents page
		a.joins.mu.Lock()
		st.Chosen = &st.Accounts[idx]
		a.joins.mu.Unlock()
		a.joinRender(w, "sms", map[string]any{"Phone": st.Phone, "Demo": true})
		return
	}
	acc := st.Accounts[idx]
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := a.domru.RequestSMS(ctx, st.Phone, acc); err != nil {
		a.joinFail(w, "accounts", friendly(err, "Дом.ру не отправил код"), map[string]any{"Phone": st.Phone, "Accounts": st.Accounts})
		return
	}
	a.joins.mu.Lock()
	st.Chosen = &acc
	a.joins.mu.Unlock()
	a.joinRender(w, "sms", map[string]any{"Phone": st.Phone})
}

func (a *App) joinSMS(w http.ResponseWriter, r *http.Request) {
	tok, st := a.joins.get(r)
	if st == nil || st.Chosen == nil {
		a.joinFail(w, "start", errors.New("Время входа истекло, начните заново"), nil)
		return
	}
	if err := a.joinAllowed(r, "code", ""); err != nil {
		a.joinFail(w, "sms", err, map[string]any{"Phone": st.Phone})
		return
	}
	if st.Demo {
		if !a.demo.check(strings.TrimSpace(r.FormValue("code"))) {
			a.joinFail(w, "sms", errors.New("Неверный код или тестовый вход уже выключен"), map[string]any{"Phone": st.Phone, "Demo": true})
			return
		}
		a.joinDone(w, r, tok, &Creds{AccessToken: "demo", RefreshToken: "demo"}, demoPhone, true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	creds, err := a.domru.ConfirmSMS(ctx, st.Phone, *st.Chosen, strings.TrimSpace(r.FormValue("code")))
	if err != nil {
		a.joinFail(w, "sms", friendly(err, "Неверный код"), map[string]any{"Phone": st.Phone})
		return
	}
	a.joinDone(w, r, tok, creds, st.Phone, false)
}

var contractRe = regexp.MustCompile(`^\d{12}$`)

func (a *App) joinPassword(w http.ResponseWriter, r *http.Request) {
	login := strings.TrimSpace(r.FormValue("login"))
	if !contractRe.MatchString(login) {
		a.joinFail(w, "start", errors.New("Номер договора — 12 цифр, как в личном кабинете Дом.ру"), nil)
		return
	}
	if r.FormValue("password") == "" || len(r.FormValue("password")) > 128 {
		a.joinFail(w, "start", errors.New("Введите номер договора и пароль"), nil)
		return
	}
	if err := a.joinAllowed(r, "password", ""); err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	creds, err := a.domru.PasswordLogin(ctx, login, r.FormValue("password"))
	if err != nil {
		a.joinFail(w, "start", friendly(err, "Неверный номер договора или пароль"), nil)
		return
	}
	tok, _ := a.joins.get(r)
	a.joinDone(w, r, tok, creds, normLogin(login), false)
}

// joinDone: Dom.ru accepted the login. Find the apartment, check the building,
// then sign in to the existing account or ask for the profile.
func (a *App) joinDone(w http.ResponseWriter, r *http.Request, tok string, creds *Creds, login string, demo bool) {
	if tok != "" {
		a.joins.drop(tok)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if demo {
		a.joinFinish(w, r, ctx, creds, demoPlace, login, true)
		return
	}
	doors, cams, err := a.domru.with(memStore(a.store.crypt, creds)).Devices(ctx)
	if err != nil {
		a.joinFail(w, "start", friendly(err, "Не удалось получить устройства из Дом.ру"), nil)
		return
	}
	place := 0
	for _, d := range doors {
		if place == 0 || d.PlaceID < place {
			place = d.PlaceID
		}
	}
	if place == 0 {
		a.joinFail(w, "start", errors.New("В этом договоре нет домофона"), nil)
		return
	}
	ok, err := a.sameBuilding(ctx, doors, cams)
	if err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	if !ok {
		slog.Warn("join from another building refused", "ip", clientIP(r))
		a.joinFail(w, "start", errors.New("Этот сайт только для жителей одного дома, а ваш договор относится к другому адресу"), nil)
		return
	}
	a.joinFinish(w, r, ctx, creds, place, login, false)
}

// joinFinish signs in to the apartment's account or asks for the profile.
func (a *App) joinFinish(w http.ResponseWriter, r *http.Request, ctx context.Context, creds *Creds, place int, login string, demo bool) {
	res, found := a.users.ByPlace(ctx, place)
	if !found {
		if c, err := r.Cookie(acctCookie); err == nil {
			if own, ok := a.users.RestoreOwn(ctx, c.Value); ok && own.Place == place {
				res, found = own, true
			}
		}
	}
	if found {
		if res.Disabled && res.AutoOff && !demo {
			// blocked by the access check, and Dom.ru just confirmed the apartment again
			if r2, err := a.users.SetDisabled(ctx, res.ID, false); err == nil {
				res = r2
				a.notices.Add(ctx, "Жилец "+residentLabel(res)+" снова вошёл через Дом.ру с доступом к дому — блокировка снята.")
			}
		}
		if res.Disabled {
			a.joinFail(w, "start", errors.New("Аккаунт этой квартиры заблокирован владельцем сайта"), nil)
			return
		}
		res, _ = a.users.AddLogin(ctx, res.ID, login)
		if !res.Demo {
			a.account(res.ID).store.Set(ctx, creds)
		}
		a.signInResident(w, res, "d", creds)
		slog.Info("resident signed in via Dom.ru")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	ntok, err := a.joins.put(&joinState{Creds: creds, Place: place, Login: login, Demo: demo})
	if err != nil {
		a.joinFail(w, "start", err, nil)
		return
	}
	a.setCookie(w, joinCookie, ntok, joinTTL)
	http.Redirect(w, r, "/join/profile", http.StatusSeeOther)
}

func (a *App) joinProfilePage(w http.ResponseWriter, r *http.Request) {
	if _, st := a.joins.get(r); st == nil || st.Creds == nil {
		http.Redirect(w, r, "/join", http.StatusSeeOther)
		return
	}
	_, st := a.joins.get(r)
	a.joinRender(w, "profile", map[string]any{"Demo": st.Demo})
}

func (a *App) joinProfile(w http.ResponseWriter, r *http.Request) {
	tok, st := a.joins.get(r)
	if st == nil || st.Creds == nil {
		a.joinFail(w, "start", errors.New("Время регистрации истекло, войдите через Дом.ру ещё раз"), nil)
		return
	}
	form := map[string]any{"Name": r.FormValue("name"), "Entrance": r.FormValue("entrance"), "Apt": r.FormValue("apt")}
	p, err := parseProfile(r.FormValue("name"), r.FormValue("entrance"), r.FormValue("apt"))
	if err != nil {
		a.joinFail(w, "profile", err, form)
		return
	}
	if r.FormValue("consent") != "yes" {
		a.joinFail(w, "profile", errors.New("Без согласия на обработку персональных данных зарегистрироваться нельзя"), form)
		return
	}
	if r.FormValue("terms") != "yes" {
		a.joinFail(w, "profile", errors.New("Чтобы зарегистрироваться, примите пользовательское соглашение"), form)
		return
	}
	res, pw, err := a.users.Register(r.Context(), st.Place, st.Login, p, st.Demo)
	if err != nil {
		a.joinFail(w, "profile", err, form)
		return
	}
	a.joins.drop(tok)
	a.dropCookie(w, joinCookie)
	if !res.Demo {
		a.account(res.ID).store.Set(r.Context(), st.Creds)
	}
	a.signInResident(w, res, "d", st.Creds)
	slog.Info("resident registered", "entrance", p.Entrance)
	a.joinRender(w, "done", map[string]any{"Login": res.Login, "Password": pw, "Name": res.Name})
}

func (a *App) signInResident(w http.ResponseWriter, res Resident, method string, creds *Creds) {
	a.sessions.issue(w, residentSubject(res, method))
	a.keepResidentCopies(w, res, creds)
}

func residentSubject(res Resident, method string) string {
	return "r:" + res.ID + ":" + strconv.Itoa(res.Ver) + ":" + method
}
