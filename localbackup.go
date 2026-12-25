package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// localBackups writes an encrypted copy (same format as /api/backup, sealed to
// the owner's public key) into dir every 6 hours, skips unchanged data and
// keeps 90 days. Enabled by LOCAL_BACKUP_DIR; it does not depend on GitHub
// being reachable from the server.
func (a *App) localBackups(ctx context.Context, dir string) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Error("local backups", "err", err)
		return
	}
	var last []byte
	for {
		d := a.collectBackup(ctx)
		cmp := d
		cmp.At, cmp.Version = 0, ""
		sig, _ := json.Marshal(cmp)
		if !bytes.Equal(sig, last) {
			plain, _ := json.Marshal(d)
			if enc, err := encryptBackup(plain, backupPubKey()); err != nil {
				slog.Error("local backup encryption", "err", err)
			} else {
				name := filepath.Join(dir, time.Now().UTC().Format("2006-01-02_1504")+".cpb")
				if err := os.WriteFile(name, enc, 0o600); err != nil {
					slog.Error("local backup write", "err", err)
				} else {
					last = sig
					a.markBackup(ctx)
					slog.Info("local backup written", "bytes", len(enc))
				}
			}
		}
		pruneBackups(dir, 90*24*time.Hour)
		select {
		case <-ctx.Done():
			return
		case <-time.After(6 * time.Hour):
		}
	}
}

func pruneBackups(dir string, keep time.Duration) {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".cpb") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	cut := time.Now().Add(-keep)
	for i, n := range names {
		if i == len(names)-1 {
			break // always keep the newest
		}
		if t, err := time.Parse("2006-01-02_1504", strings.TrimSuffix(n, ".cpb")); err == nil && t.Before(cut) {
			os.Remove(filepath.Join(dir, n))
		}
	}
}
