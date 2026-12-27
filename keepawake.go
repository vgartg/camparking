package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// keepAwake: Render's free plan stops the service after 15 minutes without
// incoming requests. External pingers (cron-job.org, GitHub Actions) can be
// late or fail, so the service also calls itself through its public Render
// address — that request passes Render's router and counts as traffic.
func keepAwake(ctx context.Context) {
	base := strings.TrimRight(os.Getenv("RENDER_EXTERNAL_URL"), "/")
	if base == "" || !strings.HasPrefix(base, "https://") {
		return
	}
	c := &http.Client{Timeout: 30 * time.Second}
	t := time.NewTicker(4 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if err != nil {
			return
		}
		req.Header.Set("User-Agent", "camparking-keepawake")
		resp, err := c.Do(req)
		if err != nil {
			slog.Warn("keepawake", "err", err)
			continue
		}
		resp.Body.Close()
	}
}
