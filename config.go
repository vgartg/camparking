package main

import (
	"crypto/sha256"
	"errors"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Port          string
	Username      string
	Password      string
	SessionSecret string
	RedisURL      string // optional; without it credentials live in memory only
	DomruBaseURL  string
	InsecureDev   bool // allow cookies over plain http (local development only)
	// ResidentLiveMinutes is the daily budget of live video for all residents together.
	ResidentLiveMinutes int
	// ArchiveAll: residents may watch the camera archive. Off on Render, whose
	// free traffic would not last; on our own server it is on.
	ArchiveAll bool
	// TrafficCapGB: when a month's traffic reaches it, residents' video and
	// archive stop until the next month (0 = no cap).
	TrafficCapGB int
}

func loadConfig() (Config, error) {
	c := Config{
		Port:          getenv("PORT", "8080"),
		Username:      getenv("APP_USERNAME", "admin"),
		Password:      os.Getenv("APP_PASSWORD"),
		SessionSecret: os.Getenv("SESSION_SECRET"),
		RedisURL:      os.Getenv("REDIS_URL"),
		DomruBaseURL:  strings.TrimRight(getenv("DOMRU_BASE_URL", "https://myhome.proptech.ru"), "/"),
		InsecureDev:   os.Getenv("INSECURE_DEV") == "1",
	}
	if n, err := strconv.Atoi(os.Getenv("RESIDENT_LIVE_MINUTES")); err == nil && n >= 0 {
		c.ResidentLiveMinutes = n
	} else {
		c.ResidentLiveMinutes = 60
	}
	onRender := os.Getenv("RENDER") != ""
	c.ArchiveAll = !onRender || os.Getenv("ARCHIVE_ALL") == "1"
	if n, err := strconv.Atoi(os.Getenv("TRAFFIC_CAP_GB")); err == nil && n >= 0 {
		c.TrafficCapGB = n
	} else if onRender {
		c.TrafficCapGB = 70 // of the ~100 GB a month the free plan gives
	}
	if len(c.Password) < 12 {
		return c, errors.New("APP_PASSWORD must be set and at least 12 characters long")
	}
	if len(c.SessionSecret) < 32 {
		return c, errors.New("SESSION_SECRET must be set and at least 32 characters long")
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
		h.Write([]byte("/" + c.Username + "/" + c.Password))
	}
	return h.Sum(nil)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
