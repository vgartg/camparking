package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestHOTPVectors(t *testing.T) {
	// RFC 4226 appendix D
	secret := []byte("12345678901234567890")
	for i, want := range []string{"755224", "287082", "359152", "969429", "338314"} {
		if got := hotp(secret, int64(i)); got != want {
			t.Fatalf("hotp(%d)=%s want %s", i, got, want)
		}
	}
}

func TestCodeWorksOnce(t *testing.T) {
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	st := &totpState{Secret: secret, On: true}
	now := time.Unix(1_800_000_000, 0)
	code := hotp([]byte("12345678901234567890"), now.Unix()/30)
	if !checkCode(st, code[:3]+" "+code[3:], now) {
		t.Fatal("valid code refused")
	}
	if checkCode(st, code, now) {
		t.Fatal("same code accepted twice")
	}
	if checkCode(st, hotp([]byte("12345678901234567890"), now.Unix()/30+5), now) {
		t.Fatal("code from the future accepted")
	}
}

func TestTwoStepLogin(t *testing.T) {
	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40), InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(path, ctype, body string) (*http.Response, string) {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", ctype)
		req.Header.Set("Origin", srv.URL)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}
	form := "application/x-www-form-urlencoded"
	login := url.Values{"username": {"owner"}, "password": {"correct-horse-battery"}}.Encode()
	if r, _ := send("/login", form, login); r.StatusCode != 303 {
		t.Fatalf("login %d", r.StatusCode)
	}
	_, body := send("/api/admin/2fa/setup", "application/json", "{}")
	var setup struct{ QR, Secret string }
	json.Unmarshal([]byte(body), &setup)
	if !strings.HasPrefix(setup.QR, "data:image/png;base64,") || setup.Secret == "" {
		t.Fatalf("setup %s", body)
	}
	raw, _ := b32.DecodeString(strings.ReplaceAll(setup.Secret, " ", ""))
	code := func(d int64) string { return hotp(raw, time.Now().Unix()/30+d) }
	if r, _ := send("/api/admin/2fa/enable", "application/json", `{"code":"000000"}`); r.StatusCode != 400 {
		t.Fatal("wrong code enabled 2fa")
	}
	if r, b := send("/api/admin/2fa/enable", "application/json", `{"code":"`+code(0)+`"}`); r.StatusCode != 200 {
		t.Fatalf("enable %d %s", r.StatusCode, b)
	}

	// a fresh browser: the password alone gives no session
	jar2, _ := cookiejar.New(nil)
	c.Jar = jar2
	r, body := send("/login", form, login)
	if r.StatusCode != 200 || !strings.Contains(body, `action="/login/2fa"`) {
		t.Fatalf("no second step: %d", r.StatusCode)
	}
	if resp, _ := c.Get(srv.URL + "/admin"); resp.StatusCode == 200 {
		t.Fatal("admin opened before the code")
	}
	if r, _ := send("/login/2fa", form, "code=111111"); r.StatusCode != 401 {
		t.Fatal("wrong code accepted")
	}
	if r, _ := send("/login/2fa", form, "code="+code(1)); r.StatusCode != 303 {
		t.Fatalf("code refused: %d", r.StatusCode)
	}
	if resp, _ := c.Get(srv.URL + "/admin"); resp.StatusCode != 200 {
		t.Fatalf("admin after the code: %d", resp.StatusCode)
	}

	// the second step can't be skipped without the password cookie
	jar3, _ := cookiejar.New(nil)
	c.Jar = jar3
	if r, _ := send("/login/2fa", form, "code="+code(0)); r.StatusCode != 401 {
		t.Fatal("code without password accepted")
	}
}

func TestStatusPagePublic(t *testing.T) {
	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40), InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "Связь с Дом.ру") {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if plural(1, "час", "часа", "часов") != "1 час" || plural(12, "час", "часа", "часов") != "12 часов" || plural(23, "час", "часа", "часов") != "23 часа" {
		t.Fatal("plural")
	}
}
