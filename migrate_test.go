package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestMigrateExportNeedsTicket(t *testing.T) {
	a := &App{store: &Store{}}
	for _, h := range []string{"", "Bearer x"} {
		r := httptest.NewRequest("GET", "/api/migrate-export", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		w := httptest.NewRecorder()
		a.apiMigrateExport(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("export without a valid ticket: %d", w.Code)
		}
	}
}

// Round trip through a real Redis; set REDIS_TEST_URL to run (it uses DB 15 and wipes it).
func TestMigrateRoundTrip(t *testing.T) {
	u := os.Getenv("REDIS_TEST_URL")
	if u == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	opt, _ := redis.ParseURL(u)
	opt.DB = 15
	rdb := redis.NewClient(opt)
	ctx := context.Background()
	rdb.FlushDB(ctx)
	defer rdb.FlushDB(ctx)
	oldC, newC := newCrypter([]byte("old-secret-old-secret-old-secret")), newCrypter([]byte("new-secret-new-secret-new-secret"))
	rdb.Set(ctx, usersRedisKey, `{"rev":3}`, 0)
	rdb.Set(ctx, redisKey+":u:abc", oldC.seal([]byte(`{"token":"t"}`)), 0)
	rdb.HSet(ctx, "domofon:seen", "abc", "123")
	rdb.Set(ctx, "domofon:parking:last", "x", 3600e9)
	d, err := collectMigration(ctx, rdb, oldC)
	if err != nil || len(d.Creds) != 1 || len(d.Strings) != 2 || len(d.Hashes) != 1 || d.TTL["domofon:parking:last"] == 0 {
		t.Fatalf("collect: %v %+v", err, d)
	}
	b, _ := json.Marshal(d)
	var back migrateData
	json.Unmarshal(b, &back)
	if _, err := importMigration(ctx, rdb, newC, back, false); err == nil {
		t.Fatal("import over existing data without --force")
	}
	rdb.FlushDB(ctx)
	if _, err := importMigration(ctx, rdb, newC, back, false); err != nil {
		t.Fatal(err)
	}
	v, _ := rdb.Get(ctx, redisKey+":u:abc").Result()
	plain, err := newC.open(v)
	if err != nil || string(plain) != `{"token":"t"}` {
		t.Fatalf("credentials not re-encrypted: %v %s", err, plain)
	}
	if s, _ := rdb.HGet(ctx, "domofon:seen", "abc").Result(); s != "123" {
		t.Fatal("hash lost")
	}
}
