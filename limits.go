package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- live video for residents ----------
// Everything residents watch goes through the owner's Dom.ru account and the
// free Render traffic allowance, so their live video is rationed: a few streams
// at once, a few minutes each, a pause between sessions and a daily budget.

type StreamGate struct {
	mu        sync.Mutex
	max       int
	session   time.Duration
	cooldown  time.Duration
	dayBudget time.Duration
	active    map[string]activeStream // by token
	nextOK    map[string]time.Time    // per resident
	day       string
	used      time.Duration
}

type activeStream struct {
	user  string
	start time.Time
	until time.Time
}

type gateError struct {
	msg        string
	retryAfter time.Duration
}

func (e *gateError) Error() string { return e.msg }

func newStreamGate(max int, session, cooldown, dayBudget time.Duration) *StreamGate {
	return &StreamGate{max: max, session: session, cooldown: cooldown, dayBudget: dayBudget,
		active: map[string]activeStream{}, nextOK: map[string]time.Time{}}
}

func today() string { return time.Now().In(moscow).Format("2006-01-02") }

var moscow = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Moscow"); err == nil {
		return l
	}
	return time.FixedZone("MSK", 3*3600)
}()

func (g *StreamGate) rollDay() {
	if d := today(); d != g.day {
		g.day, g.used = d, 0
	}
}

// Check tells a resident whether a stream would be allowed right now, without taking a slot.
func (g *StreamGate) Check(user string) *gateError {
	_, release, err := g.Acquire(user)
	if err != nil {
		return err.(*gateError)
	}
	g.mu.Lock()
	for t, s := range g.active { // undo the reservation without touching budget or cooldown
		if s.user == user {
			delete(g.active, t)
		}
	}
	g.mu.Unlock()
	_ = release
	return nil
}

// Acquire reserves a slot for a resident; release must be called when the stream ends.
func (g *StreamGate) Acquire(user string) (ctxLimit time.Duration, release func(), err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollDay()
	now := time.Now()
	if g.used >= g.dayBudget {
		tomorrow := time.Date(now.In(moscow).Year(), now.In(moscow).Month(), now.In(moscow).Day()+1, 0, 0, 0, 0, moscow)
		return 0, nil, &gateError{"Дневной лимит видео для жителей исчерпан, фото обновляются как обычно.", tomorrow.Sub(now)}
	}
	for _, s := range g.active {
		if s.user == user {
			return 0, nil, &gateError{"У вас уже открыто видео на другой камере. Остановите его.", time.Until(s.until)}
		}
	}
	if t := g.nextOK[user]; now.Before(t) {
		return 0, nil, &gateError{"Небольшая пауза между просмотрами, чтобы хватило всем.", t.Sub(now)}
	}
	if len(g.active) >= g.max {
		soonest := time.Duration(1 << 62)
		for _, s := range g.active {
			if d := s.until.Sub(now); d < soonest {
				soonest = d
			}
		}
		return 0, nil, &gateError{fmt.Sprintf("Сейчас видео смотрят %d жителя — это максимум.", g.max), soonest}
	}
	limit := g.session
	if left := g.dayBudget - g.used; left < limit {
		limit = left
	}
	token := randomToken(8)
	g.active[token] = activeStream{user: user, start: now, until: now.Add(limit)}
	var once sync.Once
	return limit, func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			s := g.active[token]
			delete(g.active, token)
			g.rollDay()
			g.used += time.Since(s.start)
			g.nextOK[user] = time.Now().Add(g.cooldown)
		})
	}, nil
}

type GateStats struct {
	Active     int     `json:"active"`
	Max        int     `json:"max"`
	UsedMin    float64 `json:"used_min"`
	BudgetMin  float64 `json:"budget_min"`
	SessionMin float64 `json:"session_min"`
}

func (g *StreamGate) Stats() GateStats {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollDay()
	used := g.used
	for _, s := range g.active {
		used += time.Since(s.start)
	}
	return GateStats{Active: len(g.active), Max: g.max, UsedMin: used.Minutes(), BudgetMin: g.dayBudget.Minutes(), SessionMin: g.session.Minutes()}
}

// ---------- traffic accounting (to stay inside the free Render allowance) ----------

type Traffic struct {
	counters [4]atomic.Int64 // stream admin, stream residents, snapshots admin, snapshots residents
	store    *Store

	mu     sync.Mutex
	byUser map[string]int64 // unflushed bytes per resident
}

const (
	trStreamAdmin = iota
	trStreamRes
	trSnapAdmin
	trSnapRes
)

var trafficFields = [4]string{"stream_admin", "stream_res", "snap_admin", "snap_res"}

func (t *Traffic) Add(kind int, n int) { t.counters[kind].Add(int64(n)) }

func (t *Traffic) AddUser(id string, n int) {
	t.mu.Lock()
	if t.byUser == nil {
		t.byUser = map[string]int64{}
	}
	t.byUser[id] += int64(n)
	t.mu.Unlock()
}

func (t *Traffic) Forget(id string) {
	t.mu.Lock()
	delete(t.byUser, id)
	t.mu.Unlock()
	if t.store.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		t.store.rdb.HDel(ctx, userMonthKey(), id)
	}
}

func monthKey() string     { return "domofon:traffic:" + time.Now().In(moscow).Format("2006-01") }
func userMonthKey() string { return "domofon:traffic:u:" + time.Now().In(moscow).Format("2006-01") }

// Run flushes counters to Redis every minute so totals survive restarts.
func (t *Traffic) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.flush()
			return
		case <-tick.C:
			t.flush()
		}
	}
}

func (t *Traffic) flush() {
	if t.store.rdb == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	key := monthKey()
	for i := range t.counters {
		if n := t.counters[i].Swap(0); n > 0 {
			if err := t.store.rdb.HIncrBy(ctx, key, trafficFields[i], n).Err(); err != nil {
				t.counters[i].Add(n)
				slog.Warn("traffic flush failed", "err", err)
				return
			}
		}
	}
	t.store.rdb.Expire(ctx, key, 70*24*time.Hour)
	t.mu.Lock()
	pending := t.byUser
	t.byUser = map[string]int64{}
	t.mu.Unlock()
	ukey := userMonthKey()
	for id, n := range pending {
		if err := t.store.rdb.HIncrBy(ctx, ukey, id, n).Err(); err != nil {
			t.AddUser(id, int(n))
		}
	}
	t.store.rdb.Expire(ctx, ukey, 70*24*time.Hour)
}

// Users returns bytes sent this month per resident.
func (t *Traffic) Users(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	if t.store.rdb != nil {
		if vals, err := t.store.rdb.HGetAll(ctx, userMonthKey()).Result(); err == nil {
			for k, v := range vals {
				n, _ := strconv.ParseInt(v, 10, 64)
				out[k] = n
			}
		}
	}
	t.mu.Lock()
	for k, v := range t.byUser {
		out[k] += v
	}
	t.mu.Unlock()
	return out
}

// countTraffic records bytes sent to someone (overall and per resident).
func (a *App) countTraffic(pr Principal, stream bool, n int) {
	switch {
	case pr.Admin && stream:
		a.traffic.Add(trStreamAdmin, n)
	case pr.Admin:
		a.traffic.Add(trSnapAdmin, n)
	case stream:
		a.traffic.Add(trStreamRes, n)
	default:
		a.traffic.Add(trSnapRes, n)
	}
	if !pr.Admin {
		a.traffic.AddUser(pr.ID, n)
	}
}

// ---------- last visit of residents ----------

const seenRedisKey = "domofon:seen"

func (a *App) markSeen(id string) {
	now := time.Now()
	a.seenMu.Lock()
	a.seen[id] = now
	save := now.Sub(a.seenSave[id]) > 5*time.Minute
	if save {
		a.seenSave[id] = now
	}
	a.seenMu.Unlock()
	if save && a.store.rdb != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a.store.rdb.HSet(ctx, seenRedisKey, id, now.Unix())
		}()
	}
}

func (a *App) lastSeen(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	if a.store.rdb != nil {
		if vals, err := a.store.rdb.HGetAll(ctx, seenRedisKey).Result(); err == nil {
			for k, v := range vals {
				n, _ := strconv.ParseInt(v, 10, 64)
				out[k] = n
			}
		}
	}
	a.seenMu.Lock()
	for k, t := range a.seen {
		out[k] = max(out[k], t.Unix())
	}
	a.seenMu.Unlock()
	return out
}

// Month returns bytes sent this month per kind (Redis totals plus unflushed).
func (t *Traffic) Month(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	if t.store.rdb != nil {
		vals, err := t.store.rdb.HGetAll(ctx, monthKey()).Result()
		if err == nil {
			for k, v := range vals {
				var n int64
				fmt.Sscan(v, &n)
				out[k] = n
			}
		}
	}
	for i, f := range trafficFields {
		out[f] += t.counters[i].Load()
	}
	return out
}
