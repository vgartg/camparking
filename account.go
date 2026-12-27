package main

import (
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// ---------- resident's own settings ----------

func (a *App) accountPage(w http.ResponseWriter, r *http.Request) {
	a.accountRender(w, r, nil)
}

func (a *App) accountRender(w http.ResponseWriter, r *http.Request, data map[string]any) {
	pr := principalFrom(r)
	res, _ := a.users.Get(r.Context(), pr.ID)
	if data == nil {
		data = map[string]any{}
	}
	data["Me"] = res
	data["NeedOld"] = !pr.ViaDomru
	a.render(w, "account", a.pageData(r, "account", data))
}

func (a *App) accountProfile(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	p, err := parseProfile(r.FormValue("name"), r.FormValue("entrance"), r.FormValue("apt"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		a.accountRender(w, r, map[string]any{"ProfileError": err.Error()})
		return
	}
	res, err := a.users.SetProfile(r.Context(), pr.ID, p)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		a.accountRender(w, r, map[string]any{"ProfileError": err.Error()})
		return
	}
	a.keepResidentCopies(w, res, nil)
	http.Redirect(w, r, "/account?saved=profile", http.StatusSeeOther)
}

func (a *App) accountPassword(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	res, ok := a.users.Get(r.Context(), pr.ID)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fail := func(err error) {
		w.WriteHeader(http.StatusBadRequest)
		a.accountRender(w, r, map[string]any{"PasswordError": err.Error()})
	}
	// Without a fresh Dom.ru sign-in the old password proves it's the owner of the account.
	if !pr.ViaDomru {
		if !a.win.allow("pw:"+pr.ID, 5, 15*time.Minute) {
			fail(errors.New("Слишком много попыток, подождите 15 минут"))
			return
		}
		if !checkPassword(res.Hash, r.FormValue("old")) {
			fail(errors.New("Текущий пароль указан неверно"))
			return
		}
	}
	if err := checkNewPassword(r.FormValue("new"), r.FormValue("again")); err != nil {
		fail(err)
		return
	}
	res, err := a.users.SetPassword(r.Context(), pr.ID, r.FormValue("new"))
	if err != nil {
		fail(err)
		return
	}
	// other devices are signed out (version changed); this one stays signed in
	method := "p"
	if pr.ViaDomru {
		method = "d"
	}
	a.signInResident(w, res, method, nil)
	slog.Info("resident changed password")
	http.Redirect(w, r, "/account?saved=password", http.StatusSeeOther)
}

// accountDelete removes the account and everything stored about it (the
// right to withdraw consent to personal data processing).
func (a *App) accountDelete(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r)
	if r.FormValue("confirm") != "УДАЛИТЬ" {
		w.WriteHeader(http.StatusBadRequest)
		a.accountRender(w, r, map[string]any{"DeleteError": "Чтобы удалить аккаунт, введите слово УДАЛИТЬ"})
		return
	}
	if err := a.users.Delete(r.Context(), pr.ID); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		a.accountRender(w, r, map[string]any{"DeleteError": err.Error()})
		return
	}
	a.forgetAccount(r.Context(), pr.ID)
	a.traffic.Forget(pr.ID)
	a.seenMu.Lock()
	delete(a.seen, pr.ID)
	a.seenMu.Unlock()
	a.sessions.clear(w)
	a.dropCookie(w, acctCookie)
	a.dropCookie(w, resBackupCook)
	slog.Info("resident deleted their account")
	http.Redirect(w, r, "/login?deleted=1", http.StatusSeeOther)
}

func (a *App) staticPage(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{"ConsentVersion": consentVersion}
		if pr, ok := a.resolve(r); ok {
			data["Admin"] = pr.Admin
			data["Resident"] = !pr.Admin
			data["Archive"] = pr.Admin || a.cfg.ArchiveAll
			data["Greeting"] = firstName(pr.Name)
			data["Nav"] = name
		}
		a.render(w, name, data)
	}
}
