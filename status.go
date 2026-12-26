package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// A public page with the health of the parts the site depends on. It shows
// only states and times: no names, counts or addresses.

type statusProbe struct {
	mu        sync.Mutex
	started   time.Time
	domruAt   time.Time // last probe
	domruOK   time.Time // last successful answer
	domruErr  bool
	domruAuth bool // the owner's Dom.ru sign-in is gone
}

func (a *App) statusLoop(ctx context.Context) {
	for {
		a.probeDomru(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

func (a *App) probeDomru(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, _, err := a.devices(cctx, true)
	s := a.status
	s.mu.Lock()
	defer s.mu.Unlock()
	s.domruAt = time.Now()
	s.domruErr = err != nil
	s.domruAuth = err == ErrNotLoggedIn || a.store.Get(ctx) == nil
	if err == nil {
		s.domruOK = s.domruAt
	}
}

type statusRow struct {
	Name, State, Note string
	Level             string // ok, warn, bad
}

func ago(t time.Time, now time.Time) string {
	if t.IsZero() {
		return "ещё не было"
	}
	d := now.Sub(t)
	switch {
	case d < 2*time.Minute:
		return "только что"
	case d < time.Hour:
		return plural(int(d.Minutes()), "минуту", "минуты", "минут") + " назад"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "час", "часа", "часов") + " назад"
	}
	return t.In(moscow).Format("02.01.2006 15:04")
}

func plural(n int, one, few, many string) string {
	w := many
	if n%10 == 1 && n%100 != 11 {
		w = one
	} else if n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14) {
		w = few
	}
	return itoa(n) + " " + w
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func (a *App) statusRows(ctx context.Context) []statusRow {
	now := time.Now()
	rows := []statusRow{{Name: "Сайт", State: "Работает", Level: "ok", Note: "Без перерыва " + since(a.status.started, now)}}

	db := statusRow{Name: "База данных", State: "Работает", Level: "ok"}
	if a.store.rdb != nil {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := a.store.rdb.Ping(pctx).Err(); err != nil {
			db = statusRow{Name: "База данных", State: "Не отвечает", Level: "bad", Note: "Вход и настройки могут не работать"}
		}
		cancel()
	}
	rows = append(rows, db)

	s := a.status
	s.mu.Lock()
	dr := statusRow{Name: "Связь с Дом.ру", Level: "ok", State: "Работает", Note: "Проверено " + ago(s.domruAt, now)}
	switch {
	case s.domruAt.IsZero():
		dr.State, dr.Level, dr.Note = "Проверяется", "warn", "Первая проверка через минуту после запуска"
	case s.domruAuth:
		dr.State, dr.Level, dr.Note = "Нет входа", "bad", "Владельцу нужно заново войти в Дом.ру — камеры пока недоступны"
	case s.domruErr:
		dr.State, dr.Level, dr.Note = "Сбой", "bad", "Дом.ру не отвечает. Последний успешный ответ: "+ago(s.domruOK, now)
	}
	s.mu.Unlock()
	rows = append(rows, dr)

	pk := statusRow{Name: "Парковка", Level: "ok", State: "Работает"}
	if last := a.parking.state(ctx, false).Last; last != nil {
		pk.Note = "Последняя проверка " + ago(time.Unix(last.At, 0), now)
	} else {
		pk.Note = "Проверок ещё не было"
	}
	rows = append(rows, pk)
	return rows
}

func since(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Hour:
		return plural(int(d.Minutes()), "минуту", "минуты", "минут")
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "час", "часа", "часов")
	}
	return plural(int(d.Hours()/24), "день", "дня", "дней")
}

func (a *App) statusPage(w http.ResponseWriter, r *http.Request) {
	rows := a.statusRows(r.Context())
	level := "ok"
	for _, x := range rows {
		if x.Level == "bad" {
			level = "bad"
		} else if x.Level == "warn" && level == "ok" {
			level = "warn"
		}
	}
	data := map[string]any{"Rows": rows, "Level": level, "Checked": time.Now().In(moscow).Format("15:04")}
	if pr, ok := a.resolve(r); ok {
		data["Admin"], data["Resident"], data["Greeting"], data["Nav"] = pr.Admin, !pr.Admin, firstName(pr.Name), "status"
	}
	w.Header().Set("Cache-Control", "no-store")
	a.render(w, "status", data)
}
