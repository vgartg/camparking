package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneBackups(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-100 * 24 * time.Hour).UTC().Format("2006-01-02_1504")
	fresh := time.Now().UTC().Format("2006-01-02_1504")
	for _, n := range []string{old, fresh} {
		os.WriteFile(filepath.Join(dir, n+".cpb"), []byte("x"), 0o600)
	}
	pruneBackups(dir, 90*24*time.Hour)
	if _, err := os.Stat(filepath.Join(dir, old+".cpb")); err == nil {
		t.Fatal("old copy kept")
	}
	if _, err := os.Stat(filepath.Join(dir, fresh+".cpb")); err != nil {
		t.Fatal("fresh copy removed")
	}
}
