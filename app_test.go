package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizePhone(t *testing.T) {
	for in, want := range map[string]string{"+7 (900) 123-45-67": "+79001234567", "89001234567": "+79001234567", "9001234567": "+79001234567"} {
		if got, err := normalizePhone(in); err != nil || got != want {
			t.Fatalf("%q: %q %v", in, got, err)
		}
	}
	if _, err := normalizePhone("123"); err == nil {
		t.Fatal("expected error")
	}
}

func TestCrypterAndBackup(t *testing.T) {
	c := newCrypter(make([]byte, 32))
	s, _ := newStore("", c)
	blob := s.backup(&Creds{AccessToken: "secret-access", RefreshToken: "refresh-token-value", OperatorID: 2})
	if strings.Contains(blob, "refresh-token-value") {
		t.Fatal("not encrypted")
	}
	got, err := s.fromBackup(blob)
	if err != nil || got.RefreshToken != "refresh-token-value" || got.OperatorID != 2 || got.AccessToken != "" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := newStore("", newCrypter(make([]byte, 32))); err != nil {
		t.Fatal(err)
	}
	other, _ := newStore("", newCrypter([]byte("01234567890123456789012345678901")))
	if _, err := other.fromBackup(blob); err == nil {
		t.Fatal("decrypted with wrong key")
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter()
	now := time.Now()
	for i := 0; i < 5; i++ {
		l.fail("1.1.1.1", "owner", now)
	}
	if l.allowed("1.1.1.1", "x", now) {
		t.Fatal("ip should be blocked")
	}
	if !l.allowed("2.2.2.2", "y", now) {
		t.Fatal("other ip blocked")
	}
	for i := 0; i < 5; i++ {
		l.fail(fmt.Sprintf("3.3.3.%d", i), "owner", now)
	}
	if l.allowed("9.9.9.9", "owner", now) {
		t.Fatal("login should be blocked after 10 failures from many addresses")
	}
	if !l.allowed("9.9.9.9", "someone", now) {
		t.Fatal("a stranger must not lock everybody out")
	}
	if !l.allowed("1.1.1.1", "owner", now.Add(16*time.Minute)) {
		t.Fatal("block should expire")
	}
}

// fakeDomru imitates the upstream API closely enough for an end-to-end run.
func fakeDomru(t *testing.T, opened *int, refreshed *int) *httptest.Server {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F', 0}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/v2/login/{phone}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("phone") != "+79001234567" {
			t.Errorf("phone %q", r.PathValue("phone"))
		}
		w.Write([]byte(`[{"accountId":"777","address":"ул. Тестовая, 1","operatorId":2,"placeId":10,"profileId":null,"subscriberId":5}]`))
	})
	mux.HandleFunc("POST /auth/v2/confirmation/{phone}", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("POST /auth/v3/auth/{phone}/confirmation", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		if b["confirm1"] != "1234" || b["accountId"] != "777" || b["subscriberId"] != "5" {
			w.WriteHeader(400)
			return
		}
		w.Write([]byte(`{"accessToken":"old","refreshToken":"R","operatorId":2}`))
	})
	mux.HandleFunc("GET /auth/v2/session/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Bearer") != "R" {
			w.WriteHeader(401)
			return
		}
		*refreshed++
		w.Write([]byte(`{"accessToken":"new","refreshToken":"R","operatorId":2}`))
	})
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer new" || r.Header.Get("Operator") != "2" {
				w.WriteHeader(401)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /rest/v1/subscriberplaces", authed(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"place":{"id":10,"address":{"visibleAddress":"ул. Тестовая, 1"},"accessControls":[{"id":20,"name":"Подъезд 1","forpostGroupId":"99","allowOpen":true,"allowVideo":true,"externalCameraId":null}]}}]}`))
	}))
	mux.HandleFunc("GET /rest/v1/forpost/cameras", authed(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"ID":555,"Name":"Домофон","IsActive":1,"ParentGroups":[{"ID":99}]},{"ID":556,"Name":"Двор","IsActive":1,"ParentGroups":[]}]}`))
	}))
	mux.HandleFunc("GET /rest/v1/forpost/cameras/{id}/snapshots", authed(func(w http.ResponseWriter, r *http.Request) { w.Write(jpeg) }))
	mux.HandleFunc("POST /rest/v1/places/10/accesscontrols/20/actions", authed(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if b["name"] == "accessControlOpen" {
			*opened++
		}
	}))
	return httptest.NewServer(mux)
}

func TestEndToEnd(t *testing.T) {
	opened, refreshed := 0, 0
	up := fakeDomru(t, &opened, &refreshed)
	defer up.Close()

	cfg := Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40),
		DomruBaseURL: up.URL, InsecureDev: true}
	app, err := newApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path string, form url.Values) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", srv.URL)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	body := func(r *http.Response) string { b, _ := io.ReadAll(r.Body); r.Body.Close(); return string(b) }

	// Everything is closed without a session.
	for _, p := range []string{"/api/snapshot?camera=555", "/api/stream/555", "/api/diag"} {
		if r, _ := http.Get(srv.URL + p); r.StatusCode != 401 {
			t.Fatalf("%s open without login: %d", p, r.StatusCode)
		}
	}
	if r, _ := http.Post(srv.URL+"/api/open", "application/json", strings.NewReader(`{"place":10,"door":20}`)); r.StatusCode == 200 || opened != 0 {
		t.Fatal("door opened without login")
	}

	if r := post("/login", url.Values{"username": {"owner"}, "password": {"wrong"}}); r.StatusCode != 401 {
		t.Fatalf("wrong password: %d", r.StatusCode)
	}
	if r := post("/login", url.Values{"username": {"owner"}, "password": {cfg.Password}}); !strings.Contains(body(r), "Подключение аккаунта") {
		t.Fatal("expected redirect to setup after login")
	}
	if !strings.Contains(body(post("/setup/phone", url.Values{"phone": {"8 900 123-45-67"}})), "ул. Тестовая") {
		t.Fatal("accounts not listed")
	}
	if !strings.Contains(body(post("/setup/account", url.Values{"account": {"0"}})), "Код из SMS") {
		t.Fatal("sms step missing")
	}
	home := body(post("/setup/sms", url.Values{"code": {"1234"}}))
	if !strings.Contains(home, "Подъезд 1") || !strings.Contains(home, `data-camera="555"`) || !strings.Contains(home, "Двор") {
		t.Fatalf("home page wrong:\n%s", home)
	}
	if refreshed != 1 {
		t.Fatalf("expected one token refresh, got %d", refreshed)
	}

	r, _ := c.Get(srv.URL + "/api/snapshot?place=10&door=20&camera=555")
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("snapshot %d", r.StatusCode)
	}

	// A cross-site POST is refused even with the cookie.
	req, _ := http.NewRequest("POST", srv.URL+"/api/open", strings.NewReader(`{"place":10,"door":20}`))
	req.Header.Set("Origin", "https://evil.example")
	if r, _ := c.Do(req); r.StatusCode != 403 || opened != 0 {
		t.Fatal("cross-origin open allowed")
	}
	req, _ = http.NewRequest("POST", srv.URL+"/api/open", strings.NewReader(`{"place":10,"door":20}`))
	req.Header.Set("Origin", srv.URL)
	if r, _ := c.Do(req); r.StatusCode != 200 || opened != 1 {
		t.Fatalf("open failed: %d", r.StatusCode)
	}

	// Server "restart" with an empty store: the browser backup cookie restores the session.
	app.store.mu.Lock()
	app.store.creds, app.store.loaded = nil, false
	app.store.mu.Unlock()
	if !strings.Contains(body(mustGet(t, c, srv.URL+"/")), "Подъезд 1") {
		t.Fatal("session not restored from backup")
	}

	// ---------- residents: self-registration through Dom.ru ----------
	jsonReq := func(cl *http.Client, method, path, payload string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", srv.URL)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	rjar, _ := cookiejar.New(nil)
	rc := &http.Client{Jar: rjar}
	rpost := func(path string, form url.Values) (int, string) {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", srv.URL)
		resp, err := rc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body(resp)
	}
	// cross-site join requests are refused
	req, _ = http.NewRequest("POST", srv.URL+"/join/phone", strings.NewReader("phone=89001234567"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	if r, _ := rc.Do(req); r.StatusCode != 403 {
		t.Fatal("cross-origin join allowed")
	}
	if _, b := rpost("/join/phone", url.Values{"phone": {"8 900 123-45-67"}}); !strings.Contains(b, "ул. Тестовая") {
		t.Fatalf("join accounts:\n%s", b)
	}
	rpost("/join/account", url.Values{"account": {"0"}})
	if _, b := rpost("/join/sms", url.Values{"code": {"1234"}}); !strings.Contains(b, "Регистрация") {
		t.Fatalf("expected profile form:\n%s", b)
	}
	if code, _ := rpost("/join/profile", url.Values{"name": {"Ivan"}, "entrance": {"1"}, "apt": {"57"}, "consent": {"yes"}, "terms": {"yes"}}); code != 400 {
		t.Fatal("latin name accepted")
	}
	if code, _ := rpost("/join/profile", url.Values{"name": {"Иван"}, "entrance": {"41"}, "apt": {"57"}, "consent": {"yes"}, "terms": {"yes"}}); code != 400 {
		t.Fatal("entrance 41 accepted")
	}
	if code, _ := rpost("/join/profile", url.Values{"name": {"Иван"}, "entrance": {"1"}, "apt": {"0"}, "consent": {"yes"}, "terms": {"yes"}}); code != 400 {
		t.Fatal("apartment 0 accepted")
	}
	if code, _ := rpost("/join/profile", url.Values{"name": {"Иван"}, "entrance": {"1"}, "apt": {"57"}}); code != 400 {
		t.Fatal("registered without consent")
	}
	if code, _ := rpost("/join/profile", url.Values{"name": {"Иван"}, "entrance": {"1"}, "apt": {"57"}, "consent": {"yes"}}); code != 400 {
		t.Fatal("registered without accepting the terms")
	}
	code, done := rpost("/join/profile", url.Values{"name": {"Иван Петров"}, "entrance": {"1"}, "apt": {"57"}, "consent": {"yes"}, "terms": {"yes"}})
	if code != 200 || !strings.Contains(done, "79001234567") {
		t.Fatalf("registration failed: %d\n%s", code, done)
	}
	tempPW := between(done, `<code id="cred-pass">`, "</code>")
	if len(tempPW) != 14 {
		t.Fatalf("temp password %q", tempPW)
	}

	rhome := body(mustGet(t, rc, srv.URL+"/"))
	if !strings.Contains(rhome, "Здравствуйте, Иван!") || !strings.Contains(rhome, "временный пароль") || strings.Contains(rhome, "/admin") {
		t.Fatalf("resident home wrong:\n%s", rhome)
	}
	if !strings.Contains(rhome, `data-key="c556"`) || !strings.Contains(between(rhome, `data-key="c556"`, ">"), "") {
		t.Fatal("camera missing")
	}
	if strings.Contains(rhome, `is-hidden" data-key="c556"`) {
		t.Fatal("nothing is hidden by default")
	}
	// the resident opens their own door through their own account
	if code, _ := jsonReq(rc, "POST", "/api/open", `{"place":10,"door":20}`); code != 200 || opened != 2 {
		t.Fatalf("resident could not open own door: %d", code)
	}
	if code, _ := jsonReq(rc, "POST", "/api/open", `{"place":11,"door":20}`); code != 403 {
		t.Fatal("resident opened a foreign door")
	}
	for _, p := range []string{"/api/diag", "/api/admin/state", "/setup", "/admin"} {
		r := mustGet(t, rc, srv.URL+p)
		b := body(r)
		if r.StatusCode != 404 || strings.Contains(b, "adm-") || strings.Contains(b, "Жители") {
			t.Fatalf("resident reached %s: %d", p, r.StatusCode)
		}
	}
	if code, _ := jsonReq(rc, "POST", "/api/admin/residents/x/block", ``); code != 404 {
		t.Fatal("resident used admin api")
	}
	// own view settings; parking markup is not theirs to change
	if code, _ := jsonReq(rc, "POST", "/api/prefs", `{"o":["c556"],"h":["c556"],"pl":[{"c":"x","k":"p","p":[[0,0],[1,1]],"l0":0.1,"l1":0.1}]}`); code != 200 {
		t.Fatal("resident prefs not saved")
	}
	if len(app.prefs.Get(context.Background()).ParkingLanes) != 0 {
		t.Fatal("resident changed parking lanes")
	}
	if rhome := body(mustGet(t, rc, srv.URL+"/")); !strings.Contains(rhome, `is-hidden" data-key="c556"`) {
		t.Fatal("resident's own settings ignored")
	}
	if r := mustGet(t, rc, srv.URL+"/api/snapshot?camera=999"); r.StatusCode != 403 {
		t.Fatalf("resident saw a foreign camera: %d", r.StatusCode)
	}

	// Parking works per camera of the user's own account. The owner's markup is locked.
	lane := `{"c":"","k":"p","p":[[0.1,0.6],[0.9,0.62]],"l0":0.1,"l1":0.1}`
	if code, _ := jsonReq(c, "POST", "/api/parking/markup", `{"camera":556,"parking":true,"manual":true,"lanes":[`+lane+`]}`); code != 200 {
		t.Fatal("owner markup not saved")
	}
	if mk, _ := app.parking.Markup(context.Background(), 556); !mk.Parking || !mk.Locked || len(mk.Lanes) != 1 {
		t.Fatalf("owner markup wrong: %+v", mk)
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/markup", `{"camera":556,"parking":false}`); code != 403 {
		t.Fatal("resident changed the owner's markup")
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/markup", `{"camera":999,"parking":true,"lanes":[`+lane+`]}`); code != 403 {
		t.Fatal("resident marked up a foreign camera")
	}
	if code, _ := jsonReq(c, "POST", "/api/parking/markup", `{"camera":556,"parking":true,"manual":true,"lanes":[{"c":"","k":"x","p":[[0,0]],"l0":0,"l1":0}]}`); code != 400 {
		t.Fatal("broken lanes accepted")
	}
	if r := mustGet(t, rc, srv.URL+"/api/parking/frame/c999"); r.StatusCode != 403 {
		t.Fatalf("resident got a frame of a foreign camera: %d", r.StatusCode)
	}
	if b := body(mustGet(t, rc, srv.URL+"/parking")); !strings.Contains(b, `"camera":556`) || strings.Contains(b, `"edit":true`) {
		t.Fatal("resident parking page: own camera missing or the owner's markup editable")
	}
	if r := mustGet(t, c, srv.URL+"/parking"); r.Header.Get("Cross-Origin-Embedder-Policy") != "require-corp" || !strings.Contains(body(r), `"edit":true`) {
		t.Fatal("owner parking page: no editor or no isolation")
	}
	if r := mustGet(t, c, srv.URL+"/static/models/yolox-tiny/yolox_tiny.onnx"); r.StatusCode != 200 || r.Header.Get("X-Size") != "20219662" || len(body(r)) != 20219662 {
		t.Fatalf("model not served: %d %s", r.StatusCode, r.Header.Get("X-Size"))
	}
	if r := mustGet(t, rc, srv.URL+"/api/parking/frame/c556"); r.StatusCode != 200 {
		t.Fatalf("parking frame: %d", r.StatusCode)
	}
	code, claim := jsonReq(rc, "POST", "/api/parking/claim", `{"cams":[556,999]}`)
	if code != 200 || len(claim["cams"].([]any)) != 1 {
		t.Fatalf("claim: %d %v", code, claim)
	}
	tok := claim["token"].(string)
	if code, _ := jsonReq(rc, "POST", "/api/parking/result", `{"token":"`+tok+`","cams":[{"camera":999,"free":3,"cars":5}]}`); code != 409 {
		t.Fatal("result for a foreign camera accepted")
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/result", `{"token":"`+tok+`","cams":[{"camera":556,"free":3,"cars":5,"img":"data:image/jpeg;base64,PHN2Zz4="}]}`); code != 400 {
		t.Fatal("non-JPEG picture accepted")
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/result", `{"token":"`+tok+`","cams":[{"camera":556,"free":3,"cars":5}]}`); code != 200 {
		t.Fatalf("result: %d", code)
	}
	if code, st := jsonReq(rc, "POST", "/api/parking/claim", `{"cams":[556]}`); code != 200 || len(st["cams"].([]any)) != 0 {
		t.Fatalf("second resident check allowed: %v", st)
	}
	if _, st := jsonReq(rc, "GET", "/api/parking/state", ``); st["cams"].(map[string]any)["556"].(map[string]any)["next_allowed"] == nil {
		t.Fatal("state has no next check time")
	}
	// mistake reports: only real JPEGs of parking cameras, the list only for the owner
	jpg := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2})
	if code, _ := jsonReq(rc, "POST", "/api/parking/report", `{"cam":"c556","kind":"taken","points":[[0.5,0.5]],"comment":"<script>x</script>","img":"data:image/jpeg;base64,PHN2Zz4="}`); code != 400 {
		t.Fatal("report with a non-JPEG accepted")
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/report", `{"cam":"c999","kind":"taken","points":[[0.5,0.5]],"img":"`+jpg+`"}`); code != 400 {
		t.Fatal("report on a foreign camera accepted")
	}
	if code, _ := jsonReq(rc, "POST", "/api/parking/report", `{"cam":"c556","kind":"taken","points":[[0.5,0.5],[0.2,0.4]],"comment":"тут проезд","img":"`+jpg+`"}`); code != 200 {
		t.Fatal("report rejected")
	}
	if r := mustGet(t, rc, srv.URL+"/api/admin/reports"); r.StatusCode != 404 {
		t.Fatalf("resident read reports: %d", r.StatusCode)
	}
	if code, res := jsonReq(c, "GET", "/api/admin/reports", ``); code != 200 || len(res["reports"].([]any)) != 1 {
		t.Fatal("owner does not see the report")
	}
	if code, st := jsonReq(c, "POST", "/api/parking/claim", `{"cams":[556]}`); code != 200 || len(st["cams"].([]any)) != 1 {
		t.Fatal("owner is limited")
	}

	// Password: set own one (signed in via Dom.ru, no old password needed), then log in with it.
	if code, b := rpost("/account/password", url.Values{"new": {"short"}, "again": {"short"}}); code != 400 || !strings.Contains(b, "8 символов") {
		t.Fatal("short password accepted")
	}
	if code, _ := rpost("/account/password", url.Values{"new": {"очень-надёжный"}, "again": {"очень-надёжный"}}); code != 200 {
		t.Fatalf("password change: %d", code)
	}
	rjar2, _ := cookiejar.New(nil)
	rc2 := &http.Client{Jar: rjar2}
	login := func(cl *http.Client, user, pw string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/login", strings.NewReader(url.Values{"username": {user}, "password": {pw}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", srv.URL)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if login(rc2, "89001234567", tempPW) != 401 {
		t.Fatal("old temporary password still works")
	}
	if login(rc2, "8 (900) 123-45-67", "очень-надёжный") != 200 {
		t.Fatal("resident login by phone failed")
	}
	// signed in with a password: changing it needs the current one
	req, _ = http.NewRequest("POST", srv.URL+"/account/password", strings.NewReader(url.Values{"new": {"другой-пароль"}, "again": {"другой-пароль"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	if r, _ := rc2.Do(req); r.StatusCode != 400 {
		t.Fatal("password changed without the current one")
	}

	// Signing in through Dom.ru again leads to the same account, no new profile.
	rjar3, _ := cookiejar.New(nil)
	rc = &http.Client{Jar: rjar3}
	rpost("/join/phone", url.Values{"phone": {"89001234567"}})
	time.Sleep(10 * time.Millisecond)
	app.win = &Window{} // the per-phone SMS pause is not what we test here
	rpost("/join/account", url.Values{"account": {"0"}})
	if _, b := rpost("/join/sms", url.Values{"code": {"1234"}}); !strings.Contains(b, "Здравствуйте, Иван!") {
		t.Fatalf("expected the same account:\n%s", b)
	}
	if list, _ := app.users.List(context.Background()); len(list) != 1 {
		t.Fatalf("expected one account, got %d", len(list))
	}

	// Owner blocks the resident: all their sessions stop working.
	_, st := jsonReq(c, "GET", "/api/admin/state", ``)
	res0 := st["residents"].([]any)[0].(map[string]any)
	if res0["name"] != "Иван Петров" || res0["entrance"].(float64) != 1 || res0["apt"].(float64) != 57 || res0["login"] != "+79001234567" || res0["traffic"].(float64) == 0 || st["owner_traffic"].(float64) == 0 {
		t.Fatalf("admin view wrong: %v", res0)
	}
	id := res0["id"].(string)
	if code, _ := jsonReq(c, "POST", "/api/admin/residents/"+id+"/block", ``); code != 200 {
		t.Fatal("block failed")
	}
	if r := mustGet(t, rc2, srv.URL+"/api/parking/state"); r.StatusCode != 401 {
		t.Fatalf("blocked resident still signed in: %d", r.StatusCode)
	}
	if login(rc2, "89001234567", "очень-надёжный") != 401 {
		t.Fatal("blocked resident logged in")
	}
	jsonReq(c, "POST", "/api/admin/residents/"+id+"/unblock", ``)
	if login(rc2, "89001234567", "очень-надёжный") != 200 {
		t.Fatal("unblocked resident can't log in")
	}

	// The list survives a lost Key Value through the owner's signed backup.
	_, st = jsonReq(c, "GET", "/api/admin/state", ``)
	backup := st["backup"].(string)
	app.users.mu.Lock()
	app.users.list, app.users.rev = nil, 0
	app.users.mu.Unlock()
	if code, res := jsonReq(c, "POST", "/api/admin/restore", `{"blob":"`+backup+`"}`); code != 200 || res["restored"] != true {
		t.Fatalf("restore: %d %v", code, res)
	}
	if code, _ := jsonReq(c, "POST", "/api/admin/restore", `{"blob":"`+backup[:len(backup)-3]+`abc"}`); code != 400 {
		t.Fatal("forged backup accepted")
	}
	// ...or through the resident's own encrypted copy
	app.users.mu.Lock()
	app.users.list, app.users.rev = nil, 0
	app.users.mu.Unlock()
	if r := mustGet(t, rc2, srv.URL+"/api/parking/state"); r.StatusCode != 200 {
		t.Fatalf("resident not restored from own copy: %d", r.StatusCode)
	}

	// Test sign-up for the owner: off by default, then a one-time code from the residents page.
	djar, _ := cookiejar.New(nil)
	rc = &http.Client{Jar: djar}
	app.win = &Window{}
	if _, b := rpost("/join/phone", url.Values{"phone": {"+7 000 000-00-00"}}); !strings.Contains(b, "Тестовый вход выключен") {
		t.Fatal("test sign-up works without the owner")
	}
	if code, _ := jsonReq(rc2, "POST", "/api/admin/demo", ``); code != 404 {
		t.Fatal("resident turned the test sign-up on")
	}
	_, demo := jsonReq(c, "POST", "/api/admin/demo", ``)
	rpost("/join/phone", url.Values{"phone": {"+7 000 000-00-00"}})
	rpost("/join/account", url.Values{"account": {"0"}})
	if code, _ := rpost("/join/sms", url.Values{"code": {"000000"}}); code != 400 {
		t.Fatal("wrong test code accepted")
	}
	rpost("/join/sms", url.Values{"code": {demo["code"].(string)}})
	if code, b := rpost("/join/profile", url.Values{"name": {"Тест"}, "entrance": {"2"}, "apt": {"1"}, "consent": {"yes"}, "terms": {"yes"}}); code != 200 || !strings.Contains(b, "Временный пароль") {
		t.Fatalf("test registration: %d", code)
	}
	if b := body(mustGet(t, rc, srv.URL+"/")); !strings.Contains(b, `data-camera="555"`) {
		t.Fatal("test account does not see the owner's cameras")
	}
	before := opened
	if code, res := jsonReq(rc, "POST", "/api/open", `{"place":10,"door":20}`); code != 200 || res["demo"] != true || opened != before {
		t.Fatal("test account opened a real door")
	}
	for i := 0; i < 5; i++ {
		app.demo.check("bad")
	}
	if app.demo.active() && app.demo.check(demo["code"].(string)) {
		t.Fatal("test code survived 5 wrong tries")
	}

	// Deleting the account removes it for good.
	rc = rc2
	if code, _ := rpost("/account/delete", url.Values{"confirm": {"нет"}}); code != 400 {
		t.Fatal("deleted without confirmation")
	}
	rpost("/account/delete", url.Values{"confirm": {"УДАЛИТЬ"}})
	if list, _ := app.users.List(context.Background()); len(list) != 1 || !list[0].Demo {
		t.Fatal("account not deleted")
	}
	if r := mustGet(t, rc2, srv.URL+"/api/parking/state"); r.StatusCode != 401 {
		t.Fatal("deleted account came back from a cookie")
	}
}

func between(s, a, b string) string {
	_, rest, ok := strings.Cut(s, a)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, b)
	return v
}

func TestStreamGate(t *testing.T) {
	g := newStreamGate(2, time.Minute, time.Minute, time.Hour)
	_, relA, err := g.Acquire("a")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.Acquire("a"); err == nil {
		t.Fatal("one user got two streams")
	}
	_, relB, _ := g.Acquire("b")
	if _, _, err := g.Acquire("c"); err == nil {
		t.Fatal("limit of 2 not enforced")
	}
	if g.Check("c") == nil {
		t.Fatal("check should report the limit")
	}
	relA()
	relA() // double release is harmless
	if _, _, err := g.Acquire("a"); err == nil {
		t.Fatal("cooldown not enforced")
	}
	if g.Check("c") != nil {
		t.Fatal("c should be allowed now")
	}
	if g.Stats().Active != 1 {
		t.Fatalf("check must not hold a slot: %+v", g.Stats())
	}
	relB()
	g2 := newStreamGate(3, time.Minute, 0, 0)
	if _, _, err := g2.Acquire("x"); err == nil {
		t.Fatal("zero daily budget must block")
	}
}

func TestPasswordHash(t *testing.T) {
	h := hashPassword("abc-def")
	if !checkPassword(h, "abc-def") || checkPassword(h, "abc-deg") || checkPassword("junk", "x") {
		t.Fatal("password check wrong")
	}
	if p := newPassword(); len(p) != 14 {
		t.Fatalf("password %q", p)
	}
}

func mustGet(t *testing.T, c *http.Client, u string) *http.Response {
	r, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSameOrigin(t *testing.T) {
	mk := func(h map[string]string) *http.Request {
		r := httptest.NewRequest("POST", "https://site.example/login", nil)
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		h    map[string]string
		want bool
	}{
		{map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "null"}, true},
		{map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, false},
		{map[string]string{"Sec-Fetch-Site": "same-site"}, false},
		{map[string]string{"Origin": "https://site.example"}, true},
		{map[string]string{"Origin": "null"}, false},
		{map[string]string{"Origin": "https://evil.example"}, false},
	}
	for i, c := range cases {
		if got := sameOrigin(mk(c.h)); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

func TestBuildItems(t *testing.T) {
	doors := []Door{{PlaceID: 1, ID: 2, Name: "Подъезд", CameraID: 10, AllowOpen: true}}
	cams := []Camera{{ID: 11, Name: "A"}, {ID: 12, Name: "B"}, {ID: 13, Name: "C"}}
	items := buildItems(doors, cams, Prefs{})
	if !items[0].Main || items[0].Key != "d1-2" {
		t.Fatalf("default main wrong: %+v", items[0])
	}
	p := Prefs{Order: []string{"c13", "d1-2", "c11"}, Hidden: []string{"c11", "d1-2"}, Names: map[string]string{"c13": "Двор"}, Main: "c12"}
	items = buildItems(doors, cams, p)
	got := []string{}
	for _, it := range items {
		got = append(got, it.Key)
	}
	if strings.Join(got, ",") != "c12,c13,d1-2,c11" {
		t.Fatalf("order %v", got)
	}
	if items[1].Name != "Двор" || !items[3].Hidden || items[2].Hidden != true || items[0].Hidden {
		t.Fatalf("names/hidden wrong: %+v", items)
	}
	bad := Prefs{ParkingCams: []string{strings.Repeat("x", 41)}}
	if bad.validate() == nil {
		t.Fatal("long parking camera key accepted")
	}
	if v, ok := decodePrefsCookie(encodePrefsCookie(p)); !ok || v.Main != "c12" {
		t.Fatal("prefs cookie roundtrip failed")
	}
}

func TestOpenStreamHedged(t *testing.T) {
	var calls int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/video"):
			fmt.Fprintf(w, `{"data":{"URL":"%s/flv"}}`, srv.URL)
		case r.URL.Path == "/flv":
			if atomic.AddInt32(&calls, 1) == 1 {
				<-r.Context().Done() // first attempt hangs
				return
			}
			w.Write([]byte("FLV-ok"))
		}
	}))
	defer srv.Close()
	crypt := newCrypter(bytes.Repeat([]byte{1}, 32))
	store, _ := newStore("", crypt)
	store.Set(context.Background(), &Creds{AccessToken: "a", RefreshToken: "r", OperatorID: 1})
	d := newDomru(srv.URL, store)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	startAt := time.Now()
	body, err := d.OpenStream(ctx, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if string(b) != "FLV-ok" || time.Since(startAt) > 5*time.Second {
		t.Fatalf("got %q after %v", b, time.Since(startAt))
	}
}

func TestParkingLaneValidation(t *testing.T) {
	ok := Prefs{ParkingLanes: []ParkingLane{{Cam: "c1", Kind: "p", Pts: [][2]float64{{0.1, 0.5}, {0.9, 0.6}}, L0: 0.1, L1: 0.2}}}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ParkingLane{
		{Cam: "c1", Kind: "x", Pts: [][2]float64{{0.1, 0.5}, {0.9, 0.6}}, L0: 0.1, L1: 0.1},
		{Cam: "c1", Kind: "p", Pts: [][2]float64{{0.9, 0.5}, {0.1, 0.6}}, L0: 0.1, L1: 0.1},
		{Cam: "c1", Kind: "p", Pts: [][2]float64{{0.1, 0.5}}, L0: 0.1, L1: 0.1},
		{Cam: "c1", Kind: "f", Pts: [][2]float64{{0.1, 0.5}, {0.9, 1.5}}, L0: 0.1, L1: 0.1},
		{Cam: "c1", Kind: "f", Pts: [][2]float64{{0.1, 0.5}, {0.9, 0.5}}, L0: 0, L1: 0.1},
	} {
		p := Prefs{ParkingLanes: []ParkingLane{bad}}
		if p.validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestBackupBelongsToOwner(t *testing.T) {
	c := newCrypter(make([]byte, 32))
	s, _ := newStore("", c)
	res := s.sub("resident1")
	blob := res.backup(&Creds{RefreshToken: "token-of-resident"})
	if _, err := s.fromBackup(blob); err == nil {
		t.Fatal("owner restored a resident's Dom.ru session")
	}
	if _, err := s.sub("resident2").fromBackup(blob); err == nil {
		t.Fatal("another resident restored this session")
	}
	if _, err := res.fromBackup(blob); err != nil {
		t.Fatal(err)
	}
}

func TestProfileValidation(t *testing.T) {
	ok := [][3]string{{"Иван", "1", "57"}, {"Анна-Мария", "2", "1"}, {"  Пётр   Ильич ", "2", "340"}}
	for _, c := range ok {
		if _, err := parseProfile(c[0], c[1], c[2]); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	bad := [][3]string{{"И", "1", "1"}, {"Ivan", "1", "1"}, {"Иван<script>", "1", "1"}, {"Иван", "0", "1"}, {"Иван", "1", "-3"},
		{"Иван", "1", "1.5"}, {"Иван", "1", ""}, {strings.Repeat("я", 41), "1", "1"}}
	for _, c := range bad {
		if _, err := parseProfile(c[0], c[1], c[2]); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
}

func TestClientIPIgnoresMadeUpForwarded(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	// a made-up first entry, then the visitor as Cloudflare saw them, then Cloudflare and Render
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 94.1.2.3, 172.70.1.1, 10.0.0.5")
	if got := clientIP(r); got != "94.1.2.3" {
		t.Fatalf("got %s", got)
	}
}

func TestRandInt(t *testing.T) {
	seen := map[int]bool{}
	for i := 0; i < 2000; i++ {
		v := randInt(1000000)
		if v < 0 || v >= 1000000 {
			t.Fatal(v)
		}
		seen[v] = true
	}
	if len(seen) < 1900 {
		t.Fatal("not random enough")
	}
}

func TestParkingImageOnlyJPEG(t *testing.T) {
	jpeg := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2})
	for s, want := range map[string]bool{
		"": true, jpeg: true,
		"data:image/jpeg;base64,PHN2Zz4=":           false, // <svg>
		"javascript:alert(1)":                       false,
		"https://example.com/x.jpg":                 false,
		"data:image/jpeg;base64,not base64 at all!": false,
	} {
		if isJPEGDataURL(s) != want {
			t.Fatalf("%q: want %v", s, want)
		}
	}
}
