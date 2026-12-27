package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Unofficial client of the API used by the "Умный Дом.ру" / "Мой Дом" apps.
// Endpoints follow the open-source projects moleus/domru and
// gentslava/domru-elektronny-gorod.

const userAgent = "Google sdkgphone64x8664 | Android 14 | erth | 8.9.2 (8090200) |  | null | 10c99d90-9899-4a25-926f-067b34bc4a7f | null"

var ErrNotLoggedIn = errors.New("нет входа в Дом.ру")

type UpstreamError struct {
	Status int
	Body   string
}

func (e *UpstreamError) Error() string {
	b := e.Body
	if len(b) > 300 {
		b = b[:300]
	}
	return fmt.Sprintf("Дом.ру ответил %d: %s", e.Status, b)
}

type Account struct {
	AccountID    *string `json:"accountId"`
	Address      string  `json:"address"`
	OperatorID   int     `json:"operatorId"`
	PlaceID      int     `json:"placeId"`
	ProfileID    *string `json:"profileId"`
	SubscriberID int     `json:"subscriberId"`
}

type authResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	OperatorID   int    `json:"operatorId"`
}

type AccessControl struct {
	ID               int    `json:"id"`
	Name             string `json:"name"`
	ForpostGroupID   string `json:"forpostGroupId"`
	AllowOpen        bool   `json:"allowOpen"`
	AllowVideo       bool   `json:"allowVideo"`
	AllowSlideshow   bool   `json:"allowSlideshow"`
	PreviewAvailable bool   `json:"previewAvailable"`
	ExternalCameraID any    `json:"externalCameraId"`
}

type placesResponse struct {
	Data []struct {
		Place struct {
			ID      int `json:"id"`
			Address struct {
				VisibleAddress string `json:"visibleAddress"`
			} `json:"address"`
			AccessControls []AccessControl `json:"accessControls"`
		} `json:"place"`
	} `json:"data"`
}

type forpostCamera struct {
	ID           int    `json:"ID"`
	Name         string `json:"Name"`
	IsActive     int    `json:"IsActive"`
	ParentGroups []struct {
		ID int `json:"ID"`
	} `json:"ParentGroups"`
}

type camerasResponse struct {
	Data []forpostCamera `json:"data"`
}

type Domru struct {
	base   string
	http   *http.Client
	stream *http.Client
	store  *Store

	refreshMu sync.Mutex
}

func newDomru(base string, store *Store) *Domru {
	return &Domru{
		base: base,
		http: &http.Client{Timeout: 20 * time.Second},
		// No overall timeout: a live stream is read as long as someone watches.
		// Short connect/header timeouts: the video servers sometimes drop the
		// first connection attempt, and a quick retry is better than a 30s hang.
		stream: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 6 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 8 * time.Second,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
		}},
		store: store,
	}
}

// with returns a client that works with another account's credentials.
func (d *Domru) with(s *Store) *Domru {
	return &Domru{base: d.base, http: d.http, stream: d.stream, store: s}
}

func (d *Domru) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	u := path
	if !strings.HasPrefix(path, "http") {
		u = d.base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	return req, nil
}

func readResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return &UpstreamError{Status: resp.StatusCode, Body: string(data)}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("не удалось разобрать ответ Дом.ру: %w", err)
	}
	return nil
}

// public sends an unauthenticated request (login flow).
func (d *Domru) public(ctx context.Context, method, path string, body, out any) error {
	req, err := d.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	return readResponse(resp, out)
}

// authed sends a request with the stored token, refreshing it once on 401.
func (d *Domru) authed(ctx context.Context, client *http.Client, method, path string, body any) (*http.Response, error) {
	creds := d.store.Get(ctx)
	if creds == nil {
		return nil, ErrNotLoggedIn
	}
	if creds.AccessToken == "" { // restored from the browser backup: only a refresh token
		if err := d.refresh(ctx, creds); err != nil {
			return nil, err
		}
		creds = d.store.Get(ctx)
	}
	do := func(c *Creds) (*http.Response, error) {
		req, err := d.newRequest(ctx, method, path, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
		req.Header.Set("Operator", strconv.Itoa(c.OperatorID))
		return client.Do(req)
	}
	resp, err := do(creds)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	resp.Body.Close()
	if err := d.refresh(ctx, creds); err != nil {
		return nil, err
	}
	return do(d.store.Get(ctx))
}

func (d *Domru) refresh(ctx context.Context, used *Creds) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	cur := d.store.Get(ctx)
	if cur == nil {
		return ErrNotLoggedIn
	}
	if cur.AccessToken != used.AccessToken && cur.AccessToken != "" {
		return nil // someone else already refreshed
	}
	req, err := d.newRequest(ctx, http.MethodGet, "/auth/v2/session/refresh", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Bearer", cur.RefreshToken)
	req.Header.Set("Operator", strconv.Itoa(cur.OperatorID))
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	var ar authResponse
	if err := readResponse(resp, &ar); err != nil {
		var ue *UpstreamError
		if errors.As(err, &ue) && (ue.Status == 401 || ue.Status == 403) {
			d.store.Clear(ctx)
			return ErrNotLoggedIn
		}
		return err
	}
	if ar.AccessToken == "" {
		return errors.New("Дом.ру не вернул новый токен")
	}
	next := &Creds{AccessToken: ar.AccessToken, RefreshToken: ar.RefreshToken, OperatorID: cur.OperatorID}
	if next.RefreshToken == "" {
		next.RefreshToken = cur.RefreshToken
	}
	if ar.OperatorID != 0 {
		next.OperatorID = ar.OperatorID
	}
	d.store.Set(ctx, next)
	return nil
}

func (d *Domru) getJSON(ctx context.Context, path string, out any) error {
	resp, err := d.authed(ctx, d.http, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	return readResponse(resp, out)
}

// ---------- login ----------

func normalizePhone(s string) (string, error) {
	var digits strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	p := digits.String()
	if len(p) == 11 && (p[0] == '8' || p[0] == '7') {
		p = p[1:]
	}
	if len(p) != 10 {
		return "", errors.New("номер должен быть в формате +7XXXXXXXXXX")
	}
	return "+7" + p, nil
}

func (d *Domru) Accounts(ctx context.Context, phone string) ([]Account, error) {
	var accounts []Account
	err := d.public(ctx, http.MethodGet, "/auth/v2/login/"+url.PathEscape(phone), nil, &accounts)
	return accounts, err
}

func (d *Domru) RequestSMS(ctx context.Context, phone string, acc Account) error {
	return d.public(ctx, http.MethodPost, "/auth/v2/confirmation/"+url.PathEscape(phone), acc, nil)
}

func (d *Domru) ConfirmSMS(ctx context.Context, phone string, acc Account, code string) (*Creds, error) {
	accountID := ""
	if acc.AccountID != nil {
		accountID = *acc.AccountID
	}
	profileID := ""
	if acc.ProfileID != nil {
		profileID = *acc.ProfileID
	}
	body := map[string]any{
		"confirm1":     code,
		"confirm2":     code,
		"login":        phone,
		"operatorId":   acc.OperatorID,
		"accountId":    accountID,
		"profileId":    profileID,
		"subscriberId": strconv.Itoa(acc.SubscriberID),
	}
	var ar authResponse
	if err := d.public(ctx, http.MethodPost, "/auth/v3/auth/"+url.PathEscape(phone)+"/confirmation", body, &ar); err != nil {
		return nil, err
	}
	return credsFrom(ar, acc.OperatorID)
}

// PasswordLogin signs in with a contract number (or login) and password.
func (d *Domru) PasswordLogin(ctx context.Context, login, password string) (*Creds, error) {
	now := time.Now().UTC()
	sha := sha1.Sum([]byte(password))
	h2 := md5.Sum([]byte("DigitalHomeNTK" + "password" + login + password + now.Format("20060102150405") + "789sdgHJs678wertv34712376"))
	body := map[string]string{
		"login":     login,
		"timestamp": now.Format("2006-01-02T15:04:05Z"),
		"hash1":     base64.StdEncoding.EncodeToString(sha[:]),
		"hash2":     hex.EncodeToString(h2[:]),
	}
	var ar authResponse
	if err := d.public(ctx, http.MethodPost, "/auth/v2/auth/"+url.PathEscape(login)+"/password", body, &ar); err != nil {
		return nil, err
	}
	return credsFrom(ar, 0)
}

func credsFrom(ar authResponse, fallbackOperator int) (*Creds, error) {
	if ar.AccessToken == "" {
		return nil, errors.New("Дом.ру не вернул токен")
	}
	op := ar.OperatorID
	if op == 0 {
		op = fallbackOperator
	}
	return &Creds{AccessToken: ar.AccessToken, RefreshToken: ar.RefreshToken, OperatorID: op}, nil
}

// ---------- data ----------

type Door struct {
	PlaceID   int
	ID        int
	Name      string
	Address   string
	CameraID  int
	AllowOpen bool
}

type Camera struct {
	ID   int
	Name string
}

func anyInt(v any) int {
	n, err := strconv.Atoi(fmt.Sprint(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// Devices returns intercom doors and the remaining standalone cameras.
func (d *Domru) Devices(ctx context.Context) ([]Door, []Camera, error) {
	var places placesResponse
	if err := d.getJSON(ctx, "/rest/v1/subscriberplaces", &places); err != nil {
		return nil, nil, err
	}
	var cams camerasResponse
	camErr := d.getJSON(ctx, "/rest/v1/forpost/cameras", &cams)

	var doors []Door
	used := map[int]bool{}
	seen := map[[2]int]bool{}
	for _, item := range places.Data {
		p := item.Place
		for _, ac := range p.AccessControls {
			key := [2]int{p.ID, ac.ID}
			if seen[key] {
				continue
			}
			seen[key] = true
			camID := anyInt(ac.ExternalCameraID)
			if camID == 0 {
				for _, c := range cams.Data {
					for _, g := range c.ParentGroups {
						if strconv.Itoa(g.ID) == ac.ForpostGroupID {
							camID = c.ID
						}
					}
				}
			}
			if !ac.AllowVideo {
				camID = 0
			}
			if camID != 0 {
				used[camID] = true
			}
			doors = append(doors, Door{PlaceID: p.ID, ID: ac.ID, Name: ac.Name, Address: p.Address.VisibleAddress, CameraID: camID, AllowOpen: ac.AllowOpen})
		}
	}
	var cameras []Camera
	if camErr == nil {
		for _, c := range cams.Data {
			if c.ID > 0 && !used[c.ID] && c.IsActive == 1 {
				cameras = append(cameras, Camera{ID: c.ID, Name: c.Name})
			}
		}
	}
	return doors, cameras, nil
}

// Snapshot returns a JPEG. With cameraID it grabs a frame from the stream,
// otherwise it uses the door's own preview.
func (d *Domru) Snapshot(ctx context.Context, placeID, doorID, cameraID int, hd bool) ([]byte, error) {
	w, h := 640, 360
	if hd {
		w, h = 1920, 1080
	}
	path := fmt.Sprintf("/rest/v1/places/%d/accesscontrols/%d/snapshots?width=%d&height=%d", placeID, doorID, w, h)
	if cameraID > 0 {
		path = fmt.Sprintf("/rest/v1/forpost/cameras/%d/snapshots?width=%d&height=%d", cameraID, w, h)
	}
	resp, err := d.authed(ctx, d.http, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, &UpstreamError{Status: resp.StatusCode, Body: string(data)}
	}
	if http.DetectContentType(data) != "image/jpeg" {
		return nil, errors.New("Дом.ру вернул не картинку")
	}
	return data, nil
}

func (d *Domru) OpenDoor(ctx context.Context, placeID, doorID int) error {
	resp, err := d.authed(ctx, d.http, http.MethodPost,
		fmt.Sprintf("/rest/v1/places/%d/accesscontrols/%d/actions", placeID, doorID),
		map[string]string{"name": "accessControlOpen"})
	if err != nil {
		return err
	}
	return readResponse(resp, nil)
}

// OpenStream returns the live FLV stream (H.264 + MP3) of a camera. Connecting
// to the video server from abroad often hangs, so attempts are hedged: a new one
// starts every 2.5s while none has answered, and the first success wins.
func (d *Domru) OpenStream(ctx context.Context, cameraID int, light bool) (io.ReadCloser, error) {
	const attempts = 5
	ctx, cancel := context.WithCancel(ctx)
	type result struct {
		body io.ReadCloser
		err  error
	}
	results := make(chan result, attempts)
	started, finished := 0, 0
	start := func() {
		started++
		go func() {
			body, err := d.openStreamOnce(ctx, cameraID, light)
			results <- result{body, err}
		}()
	}
	start()
	ticker := time.NewTicker(2500 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		select {
		case <-ctx.Done():
			cancel()
			return nil, ctx.Err()
		case <-ticker.C:
			if started < attempts {
				start()
			}
		case r := <-results:
			finished++
			if r.err == nil {
				// close late winners in the background; keep ctx alive for this body
				go func(left int) {
					for i := 0; i < left; i++ {
						if x := <-results; x.body != nil {
							x.body.Close()
						}
					}
				}(started - finished)
				return &cancelOnClose{ReadCloser: r.body, cancel: cancel}, nil
			}
			lastErr = r.err
			slog.Warn("stream attempt failed", "camera", cameraID, "err", r.err)
			if errors.Is(r.err, ErrNotLoggedIn) || (finished == started && started == attempts) {
				cancel()
				return nil, lastErr
			}
			if finished == started && started < attempts {
				start()
			}
		}
	}
}

// cancelOnClose ends the hedged attempts' context once the stream is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (d *Domru) openStreamOnce(ctx context.Context, cameraID int, light bool) (io.ReadCloser, error) {
	q := url.Values{"LightStream": {"0"}, "Format": {"H264"}}
	if light {
		q.Set("LightStream", "1")
	}
	return d.openVideo(ctx, cameraID, q)
}

// openVideo asks Dom.ru for a stream link (live, or the archive when q has TS)
// and opens it; the answer is an endless FLV stream.
func (d *Domru) openVideo(ctx context.Context, cameraID int, q url.Values) (io.ReadCloser, error) {
	var v struct {
		Data struct {
			URL   string `json:"URL"`
			Error string `json:"Error"`
		} `json:"data"`
	}
	if err := d.getJSON(ctx, fmt.Sprintf("/rest/v1/forpost/cameras/%d/video?%s", cameraID, q.Encode()), &v); err != nil {
		return nil, err
	}
	if v.Data.Error != "" || v.Data.URL == "" {
		return nil, fmt.Errorf("видео недоступно: %s", v.Data.Error)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.Data.URL, nil)
	if err != nil {
		return nil, err
	}
	client := d.stream
	if q.Has("TS") {
		client = archiveHTTP // finding an old moment in the record takes longer
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("видеосервер Дом.ру не ответил")
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("видеосервер ответил %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// Ping checks that the Dom.ru API is reachable from this server (geo blocks etc.).
func (d *Domru) Ping(ctx context.Context) (int, time.Duration, error) {
	start := time.Now()
	req, err := d.newRequest(ctx, http.MethodGet, "/public/v1/operators", nil)
	if err != nil {
		return 0, 0, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, time.Since(start), err
	}
	resp.Body.Close()
	return resp.StatusCode, time.Since(start), nil
}

// ProbeStream reports each step of opening a live stream, for diagnostics.
func (d *Domru) ProbeStream(ctx context.Context, cameraID int, light bool) map[string]any {
	res := map[string]any{"camera": cameraID, "light": light}
	q := url.Values{"LightStream": {"0"}, "Format": {"H264"}}
	if light {
		q.Set("LightStream", "1")
	}
	var v struct {
		Data struct {
			URL       string `json:"URL"`
			Error     string `json:"Error"`
			ErrorCode string `json:"ErrorCode"`
			Status    string `json:"Status"`
		} `json:"data"`
	}
	start := time.Now()
	if err := d.getJSON(ctx, fmt.Sprintf("/rest/v1/forpost/cameras/%d/video?%s", cameraID, q.Encode()), &v); err != nil {
		res["video_api_error"] = err.Error()
		return res
	}
	res["video_api_ms"] = time.Since(start).Milliseconds()
	res["video_api_error_field"] = v.Data.Error
	res["video_api_error_code"] = v.Data.ErrorCode
	res["video_api_status"] = v.Data.Status
	if v.Data.URL == "" {
		return res
	}
	if u, err := url.Parse(v.Data.URL); err == nil {
		res["stream_scheme"] = u.Scheme
		res["stream_host"] = u.Host
		res["stream_path_ext"] = u.Path[strings.LastIndex(u.Path, "/")+1:]
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.Data.URL, nil)
	if err != nil {
		res["stream_error"] = err.Error()
		return res
	}
	start = time.Now()
	resp, err := d.stream.Do(req)
	if err != nil {
		res["stream_error"] = err.Error()
		return res
	}
	defer resp.Body.Close()
	res["stream_status"] = resp.StatusCode
	res["stream_content_type"] = resp.Header.Get("Content-Type")
	buf := make([]byte, 64)
	n, rerr := io.ReadAtLeast(resp.Body, buf, 16)
	res["stream_ttfb_ms"] = time.Since(start).Milliseconds()
	res["stream_first_bytes"] = fmt.Sprintf("%q", buf[:n])
	if rerr != nil {
		res["stream_read_error"] = rerr.Error()
	}
	return res
}
