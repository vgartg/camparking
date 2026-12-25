package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Moving the site to another server without the old secret ever leaving it:
//
//  1. new server: `app migrate-key KEYFILE` makes a key pair and prints the public key;
//  2. the owner asks the old site for a one-time ticket bound to that public key;
//  3. GET /api/migrate-export with the ticket returns every stored key, with the
//     Dom.ru credentials decrypted, sealed to the new server's public key;
//  4. new server: `app migrate-import KEYFILE < export` writes it into its Redis
//     and encrypts the credentials again with its own secret.

type migrateTicket struct {
	token string
	pub   string
	exp   time.Time
}

var migr struct {
	sync.Mutex
	t *migrateTicket
}

type migrateData struct {
	V       int                          `json:"v"`
	At      int64                        `json:"at"`
	Strings map[string]string            `json:"strings"`
	Hashes  map[string]map[string]string `json:"hashes"`
	TTL     map[string]int64             `json:"ttl"`   // seconds left, for keys that expire
	Creds   map[string]json.RawMessage   `json:"creds"` // decrypted credentials by key
}

func (a *App) apiAdminMigrateTicket(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pub string `json:"pub"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	raw, err := base64.StdEncoding.DecodeString(req.Pub)
	if err != nil || len(raw) != 32 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad public key"})
		return
	}
	t := &migrateTicket{token: randomToken(32), pub: req.Pub, exp: time.Now().Add(15 * time.Minute)}
	migr.Lock()
	migr.t = t
	migr.Unlock()
	slog.Info("migration ticket issued")
	writeJSON(w, http.StatusOK, map[string]string{"token": t.token})
}

func (a *App) apiMigrateExport(w http.ResponseWriter, r *http.Request) {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	migr.Lock()
	t := migr.t
	ok := t != nil && tok != "" && time.Now().Before(t.exp) && subtle.ConstantTimeCompare([]byte(tok), []byte(t.token)) == 1
	if ok {
		migr.t = nil // single use
	}
	migr.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if a.store.rdb == nil {
		http.Error(w, "no redis", http.StatusInternalServerError)
		return
	}
	d, err := collectMigration(r.Context(), a.store.rdb, a.store.crypt)
	if err != nil {
		slog.Error("migration export", "err", err)
		http.Error(w, "export failed", http.StatusInternalServerError)
		return
	}
	plain, _ := json.Marshal(d)
	blob, err := encryptBackup(plain, t.pub)
	if err != nil {
		http.Error(w, "export failed", http.StatusInternalServerError)
		return
	}
	slog.Info("migration export sent", "keys", len(d.Strings)+len(d.Hashes)+len(d.Creds))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(blob)
}

func collectMigration(ctx context.Context, rdb *redis.Client, crypt *Crypter) (migrateData, error) {
	d := migrateData{V: 1, At: time.Now().Unix(), Strings: map[string]string{}, Hashes: map[string]map[string]string{},
		TTL: map[string]int64{}, Creds: map[string]json.RawMessage{}}
	iter := rdb.Scan(ctx, 0, "domofon:*", 200).Iterator()
	for iter.Next(ctx) {
		k := iter.Val()
		typ, err := rdb.Type(ctx, k).Result()
		if err != nil {
			return d, err
		}
		switch typ {
		case "string":
			v, err := rdb.Get(ctx, k).Result()
			if errors.Is(err, redis.Nil) {
				continue
			} else if err != nil {
				return d, err
			}
			if k == redisKey || strings.HasPrefix(k, redisKey+":u:") {
				plain, err := crypt.open(v)
				if err != nil {
					slog.Warn("migration: credentials cannot be decrypted, skipped")
					continue
				}
				d.Creds[k] = plain
			} else {
				d.Strings[k] = v
			}
		case "hash":
			v, err := rdb.HGetAll(ctx, k).Result()
			if err != nil {
				return d, err
			}
			d.Hashes[k] = v
		default:
			continue
		}
		if ttl, err := rdb.TTL(ctx, k).Result(); err == nil && ttl > 0 {
			d.TTL[k] = int64(ttl / time.Second)
		}
	}
	return d, iter.Err()
}

func importMigration(ctx context.Context, rdb *redis.Client, crypt *Crypter, d migrateData, force bool) (int, error) {
	if d.V != 1 {
		return 0, errors.New("unknown export version")
	}
	if !force {
		if n, _ := rdb.Exists(ctx, usersRedisKey).Result(); n > 0 {
			return 0, errors.New("this Redis already has data; use --force to overwrite")
		}
	}
	n := 0
	ttl := func(k string) time.Duration { return time.Duration(d.TTL[k]) * time.Second }
	for k, v := range d.Strings {
		if err := rdb.Set(ctx, k, v, ttl(k)).Err(); err != nil {
			return n, err
		}
		n++
	}
	for k, h := range d.Hashes {
		rdb.Del(ctx, k)
		if len(h) > 0 {
			if err := rdb.HSet(ctx, k, h).Err(); err != nil {
				return n, err
			}
			if t := ttl(k); t > 0 {
				rdb.Expire(ctx, k, t)
			}
		}
		n++
	}
	for k, plain := range d.Creds {
		if err := rdb.Set(ctx, k, crypt.seal(plain), ttl(k)).Err(); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// runMigrateKey: `app migrate-key KEYFILE` writes a private key and prints the public one.
func runMigrateKey(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: migrate-key KEYFILE")
		return 2
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.WriteFile(args[0], []byte(base64.StdEncoding.EncodeToString(k.Bytes())+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()))
	return 0
}

// runMigrateImport: `app migrate-import KEYFILE [--force] < export` (uses the server's env).
func runMigrateImport(args []string) int {
	force := len(args) == 2 && args[1] == "--force"
	if len(args) < 1 || (len(args) == 2 && !force) || len(args) > 2 {
		fmt.Fprintln(os.Stderr, "usage: migrate-import KEYFILE [--force] < export")
		return 2
	}
	key, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	blob, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<20))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	plain, err := decryptBackup(blob, strings.TrimSpace(string(key)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot decrypt:", err)
		return 1
	}
	var d migrateData
	if err := json.Unmarshal(plain, &d); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cfg.RedisURL == "" {
		fmt.Fprintln(os.Stderr, "REDIS_URL is not set")
		return 1
	}
	opt, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	rdb := redis.NewClient(opt)
	n, err := importMigration(context.Background(), rdb, newCrypter(cfg.deriveKey("storage")), d, force)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("imported %d keys (%d with credentials), exported at %s\n", n, len(d.Creds), time.Unix(d.At, 0).UTC().Format(time.RFC3339))
	return 0
}
