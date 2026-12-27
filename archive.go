package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Camera archive. Dom.ru keeps 14 days for intercom
// cameras and 7 for the rest; the archive is the same video endpoint with TS.

const (
	archiveTZ   = 3 * 3600 // the house is on Moscow time
	archiveDays = 14
)

// archiveHTTP opens archive streams: like live ones, but the video server may
// think for a while before the first byte of an old record.
var archiveHTTP = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:   8 * time.Second,
	ResponseHeaderTimeout: 25 * time.Second,
	MaxIdleConns:          4,
	IdleConnTimeout:       30 * time.Second,
}}

// ErrArchiveRange: Dom.ru has no record for that moment (too old, or not yet).
type archiveRangeError struct{ msg string }

func (e *archiveRangeError) Error() string { return e.msg }

// OpenArchive opens the recording of a camera from the unix time ts. Dom.ru
// sometimes cannot cut the record at that very second (error 11043): then a
// few nearby moments are tried.
func (d *Domru) OpenArchive(ctx context.Context, cameraID int, ts int64) (io.ReadCloser, error) {
	var lastErr error
	for i, shift := range []int64{0, 0, 10, 30, -20, 60} {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
		}
		at := ts + shift
		if at > time.Now().Unix()-5 {
			continue
		}
		q := url.Values{
			"TS": {strconv.FormatInt(at, 10)}, "TZ": {strconv.Itoa(archiveTZ)},
			"LightStream": {"0"}, "Format": {"H264"}, "Speed": {"-1.0"},
		}
		body, err := d.openVideo(ctx, cameraID, q)
		if err == nil {
			return body, nil
		}
		var ue *UpstreamError
		if errors.As(err, &ue) {
			var fe struct {
				Code string `json:"errorCode"`
				Msg  string `json:"errorMessage"`
			}
			if json.Unmarshal([]byte(ue.Body), &fe) == nil && fe.Code == "11005" {
				return nil, &archiveRangeError{msg: fe.Msg}
			}
		}
		if errors.Is(err, ErrNotLoggedIn) || ctx.Err() != nil {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

type ArchiveEvent struct {
	T int64 `json:"t"` // unix start
	D int64 `json:"d"` // seconds
}

// ArchiveEvents lists motion events of a camera between from and to (unix).
func (d *Domru) ArchiveEvents(ctx context.Context, cameraID int, from, to int64) ([]ArchiveEvent, error) {
	var out []ArchiveEvent
	upper := to
	for page := 0; page < 5 && upper > from; page++ {
		q := url.Values{
			"LowerDate":   {time.Unix(from, 0).UTC().Format("2006-01-02T15:04:05Z")},
			"UpperDate":   {time.Unix(upper, 0).UTC().Format("2006-01-02T15:04:05Z")},
			"Count":       {"100"},
			"orderByTime": {"DESC"},
		}
		var v struct {
			Data []struct {
				Time     int64 `json:"Time"`
				Duration int64 `json:"Duration"`
				Goto     int   `json:"IsGotoEnabled"`
			} `json:"data"`
		}
		if err := d.getJSON(ctx, fmt.Sprintf("/rest/v2/forpost/cameras/%d/events?%s", cameraID, q.Encode()), &v); err != nil {
			return out, err
		}
		oldest := upper
		for _, e := range v.Data {
			if e.Time < oldest {
				oldest = e.Time
			}
			if e.Goto == 1 && e.Time >= from && e.Time <= to {
				out = append(out, ArchiveEvent{T: e.Time, D: e.Duration})
			}
		}
		if len(v.Data) < 100 || oldest >= upper {
			break
		}
		upper = oldest - 1
	}
	return out, nil
}

func (a *App) apiArchive(w http.ResponseWriter, r *http.Request) {
	cam, err := strconv.Atoi(r.PathValue("camera"))
	ts, terr := strconv.ParseInt(r.URL.Query().Get("ts"), 10, 64)
	now := time.Now().Unix()
	if err != nil || cam <= 0 || terr != nil || ts > now || ts < now-archiveDays*86400-3600 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	pr := principalFrom(r)
	ctx := r.Context()
	if !pr.Admin {
		// residents: only their own cameras, and the same session limits as live video
		if !a.cfg.ArchiveAll {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if a.overCap(ctx) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": capMsg})
			return
		}
		if !a.owns(ctx, pr, 0, 0, cam) {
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
	}
	body, err := a.domruFor(pr).OpenArchive(ctx, cam, ts)
	if err != nil {
		var re *archiveRangeError
		if errors.As(err, &re) {
			writeJSON(w, http.StatusRequestedRangeNotSatisfiable, map[string]string{"error": re.msg})
			return
		}
		slog.Warn("archive", "camera", cam, "err", err)
		out := map[string]string{"error": "Дом.ру не отдал запись за это время. Попробуйте соседнее время или повторите через минуту."}
		if pr.Admin {
			out["detail"] = err.Error() // the owner sees why, for debugging
		}
		writeJSON(w, http.StatusBadGateway, out)
		return
	}
	defer body.Close()
	go func() { <-ctx.Done(); body.Close() }()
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

func (a *App) apiArchiveEvents(w http.ResponseWriter, r *http.Request) {
	cam, err := strconv.Atoi(r.PathValue("camera"))
	from, ferr := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	to, terr := strconv.ParseInt(r.URL.Query().Get("to"), 10, 64)
	if err != nil || cam <= 0 || ferr != nil || terr != nil || to <= from || to-from > 2*86400 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	pr := principalFrom(r)
	if !pr.Admin && (!a.cfg.ArchiveAll || !a.owns(r.Context(), pr, 0, 0, cam)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	evs, err := a.domruFor(pr).ArchiveEvents(ctx, cam, from, to)
	if err != nil && len(evs) == 0 {
		slog.Warn("archive events", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Дом.ру не отдал события"})
		return
	}
	if evs == nil {
		evs = []ArchiveEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs, "tz": archiveTZ})
}
