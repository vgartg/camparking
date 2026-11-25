package main

import (
	"crypto/sha256"
	"errors"
	"os"
	"strings"
)

type Config struct {
	Port          string
	Username      string
	Password      string
	TOTPSecret    string // base32, optional
	SessionSecret string
	RedisURL      string // optional; without it credentials live in memory only
	DomruBaseURL  string
	InsecureDev   bool // allow cookies over plain http (local development only)
}

func loadConfig() (Config, error) {
	c := Config{
		Port:          getenv("PORT", "8080"),
		Username:      getenv("APP_USERNAME", "admin"),
		Password:      os.Getenv("APP_PASSWORD"),
		TOTPSecret:    strings.ToUpper(strings.ReplaceAll(os.Getenv("APP_TOTP_SECRET"), " ", "")),
		SessionSecret: os.Getenv("SESSION_SECRET"),
		RedisURL:      os.Getenv("REDIS_URL"),
		DomruBaseURL:  strings.TrimRight(getenv("DOMRU_BASE_URL", "https://myhome.proptech.ru"), "/"),
		InsecureDev:   os.Getenv("INSECURE_DEV") == "1",
	}
	if len(c.Password) < 12 {
		return c, errors.New("APP_PASSWORD must be set and at least 12 characters long")
	}
	if len(c.SessionSecret) < 32 {
		return c, errors.New("SESSION_SECRET must be set and at least 32 characters long")
	}
	if c.TOTPSecret != "" {
		if _, err := decodeBase32(c.TOTPSecret); err != nil {
			return c, errors.New("APP_TOTP_SECRET is not valid base32")
		}
	}
	return c, nil
}

// deriveKey gives an independent 32-byte key per purpose from the master secret.
func (c Config) deriveKey(purpose string) []byte {
	h := sha256.New()
	h.Write([]byte("domofon-web/" + purpose + "/"))
	h.Write([]byte(c.SessionSecret))
	if purpose == "session" {
		// Changing the password invalidates every existing session.
		h.Write([]byte("/" + c.Username + "/" + c.Password + "/" + c.TOTPSecret))
	}
	return h.Sum(nil)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
