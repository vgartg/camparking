package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Creds are the Dom.ru tokens. They give full access to the account
// (cameras and door), so they are only ever stored encrypted.
type Creds struct {
	AccessToken  string    `json:"a"`
	RefreshToken string    `json:"r"`
	OperatorID   int       `json:"o"`
	SavedAt      time.Time `json:"t"`
}

type Crypter struct{ aead cipher.AEAD }

func newCrypter(key []byte) *Crypter {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Crypter{aead}
}

func (c *Crypter) seal(plain []byte) string {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, plain, nil))
}

func (c *Crypter) open(s string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	n := c.aead.NonceSize()
	if len(raw) < n {
		return nil, errors.New("ciphertext too short")
	}
	return c.aead.Open(nil, raw[:n], raw[n:], nil)
}

const redisKey = "domofon:creds"

// Store keeps credentials in memory and, when configured, in Redis (Render Key
// Value). Free Key Value loses data on restart, so the browser also keeps an
// encrypted backup cookie the server can restore from (see handlers).
type Store struct {
	mu     sync.RWMutex
	creds  *Creds
	rdb    *redis.Client
	crypt  *Crypter
	loaded bool
}

func newStore(redisURL string, crypt *Crypter) (*Store, error) {
	s := &Store{crypt: crypt}
	if redisURL != "" {
		opt, err := redis.ParseURL(redisURL)
		if err != nil {
			return nil, err
		}
		s.rdb = redis.NewClient(opt)
	}
	return s, nil
}

func (s *Store) Get(ctx context.Context) *Creds {
	s.mu.RLock()
	c, loaded := s.creds, s.loaded
	s.mu.RUnlock()
	if c != nil || loaded || s.rdb == nil {
		return c
	}
	val, err := s.rdb.Get(ctx, redisKey).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			slog.Warn("redis get failed", "err", err)
			return nil // retry next time
		}
		s.mu.Lock()
		s.loaded = true
		s.mu.Unlock()
		return nil
	}
	plain, err := s.crypt.open(val)
	if err != nil {
		slog.Warn("stored credentials cannot be decrypted (secret changed?)")
		return nil
	}
	var stored Creds
	if json.Unmarshal(plain, &stored) != nil {
		return nil
	}
	s.mu.Lock()
	s.creds, s.loaded = &stored, true
	s.mu.Unlock()
	return &stored
}

func (s *Store) Set(ctx context.Context, c *Creds) {
	c.SavedAt = time.Now()
	s.mu.Lock()
	s.creds, s.loaded = c, true
	s.mu.Unlock()
	if s.rdb != nil {
		plain, _ := json.Marshal(c)
		if err := s.rdb.Set(ctx, redisKey, s.crypt.seal(plain), 0).Err(); err != nil {
			slog.Warn("redis set failed", "err", err)
		}
	}
}

func (s *Store) Clear(ctx context.Context) {
	s.mu.Lock()
	s.creds, s.loaded = nil, true
	s.mu.Unlock()
	if s.rdb != nil {
		s.rdb.Del(ctx, redisKey)
	}
}

// backup returns an encrypted refresh-token-only blob for the browser cookie.
func (s *Store) backup(c *Creds) string {
	plain, _ := json.Marshal(Creds{RefreshToken: c.RefreshToken, OperatorID: c.OperatorID, SavedAt: c.SavedAt})
	return s.crypt.seal(plain)
}

func (s *Store) fromBackup(blob string) (*Creds, error) {
	plain, err := s.crypt.open(blob)
	if err != nil {
		return nil, err
	}
	var c Creds
	if err := json.Unmarshal(plain, &c); err != nil || c.RefreshToken == "" {
		return nil, errors.New("bad backup")
	}
	return &c, nil
}
