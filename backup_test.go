package main

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBackupEncryptionRoundTrip(t *testing.T) {
	priv, _ := ecdh.X25519().GenerateKey(rand.Reader)
	pub := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
	enc, err := encryptBackup([]byte(`{"v":1,"secret":"Анна, кв. 57"}`), pub)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(enc), "Анна") {
		t.Fatal("backup is not encrypted")
	}
	plain, err := decryptBackup(enc, base64.StdEncoding.EncodeToString(priv.Bytes()))
	if err != nil || !strings.Contains(string(plain), "кв. 57") {
		t.Fatalf("decrypt: %v %s", err, plain)
	}
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	if _, err := decryptBackup(enc, base64.StdEncoding.EncodeToString(other.Bytes())); err == nil {
		t.Fatal("decrypted with a wrong key")
	}
	enc[len(enc)-1] ^= 1
	if _, err := decryptBackup(enc, base64.StdEncoding.EncodeToString(priv.Bytes())); err == nil {
		t.Fatal("damaged file accepted")
	}
}

func TestGitHubTokenCheck(t *testing.T) {
	t.Setenv("BACKUP_REPO_ID", "12345")
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	keyFn := func(_ context.Context, kid string) (*rsa.PublicKey, error) { return &key.PublicKey, nil }
	now := time.Now()
	mk := func(claims map[string]any, alg string, k *rsa.PrivateKey) string {
		h, _ := json.Marshal(map[string]string{"alg": alg, "kid": "k1"})
		p, _ := json.Marshal(claims)
		s := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
		sum := sha256.Sum256([]byte(s))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		return s + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	good := func() map[string]any {
		return map[string]any{"iss": backupOIDCIssuer, "aud": backupAudience, "exp": now.Add(5 * time.Minute).Unix(),
			"repository_id": "12345", "ref": "refs/heads/main"}
	}
	if _, err := verifyGitHubToken(context.Background(), mk(good(), "RS256", key), keyFn, now); err != nil {
		t.Fatalf("good token rejected: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	bad := map[string]func(map[string]any){
		"repo":    func(c map[string]any) { c["repository_id"] = "999" },
		"aud":     func(c map[string]any) { c["aud"] = "something-else" },
		"iss":     func(c map[string]any) { c["iss"] = "https://evil.example" },
		"expired": func(c map[string]any) { c["exp"] = now.Add(-time.Minute).Unix() },
		"branch":  func(c map[string]any) { c["ref"] = "refs/heads/attack" },
	}
	for name, f := range bad {
		c := good()
		f(c)
		if _, err := verifyGitHubToken(context.Background(), mk(c, "RS256", key), keyFn, now); err == nil {
			t.Fatalf("%s: bad token accepted", name)
		}
	}
	if _, err := verifyGitHubToken(context.Background(), mk(good(), "RS256", other), keyFn, now); err == nil {
		t.Fatal("token signed by another key accepted")
	}
	if _, err := verifyGitHubToken(context.Background(), mk(good(), "none", key), keyFn, now); err == nil {
		t.Fatal("alg none accepted")
	}
}

func TestBackupEndpointClosedAndRestoreMerges(t *testing.T) {
	t.Setenv("BACKUP_REPO_ID", "12345")
	app, err := newApp(Config{Username: "owner", Password: "correct-horse-battery", SessionSecret: strings.Repeat("s", 40), InsecureDev: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	for _, auth := range []string{"", "Bearer x.y.z", "Basic abc"} {
		req := httptest.NewRequest("GET", "/api/backup", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		app.routes().ServeHTTP(rec, req)
		if rec.Code != 404 || rec.Body.Len() > 20 {
			t.Fatalf("backup open with %q: %d", auth, rec.Code)
		}
	}
	ctx := context.Background()
	app.users.mu.Lock()
	app.users.list = []Resident{{ID: "r1", Login: "+79000000001", Name: "Анна"}}
	app.users.rev = 5
	app.users.mu.Unlock()
	d := app.collectBackup(ctx)
	d.Users.List = append(d.Users.List, Resident{ID: "r2", Login: "+79000000002", Name: "Борис"})
	app.users.mu.Lock()
	app.users.list = nil // the Key Value lost everything
	app.users.mu.Unlock()
	added, _, err := app.restoreBackup(ctx, d)
	if err != nil || added != 2 {
		t.Fatalf("restore: %d %v", added, err)
	}
	if added, _, _ := app.restoreBackup(ctx, d); added != 0 {
		t.Fatal("restore duplicated residents")
	}
}
