package main

import (
	"context"
	_ "embed"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

//go:embed VERSION
var versionFile string

func appVersion() string { return strings.TrimSpace(versionFile) }

func init() { _ = mime.AddExtensionType(".webmanifest", "application/manifest+json") }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-key" {
		os.Exit(runMigrateKey(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "migrate-import" {
		os.Exit(runMigrateImport(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "disable-2fa" {
		os.Exit(runDisable2FA())
	}
	if len(os.Args) > 1 && os.Args[1] == "decrypt-backup" {
		os.Exit(runDecrypt(os.Args[2:]))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	cfg, err := loadConfig()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	app, err := newApp(cfg)
	if err != nil {
		slog.Error("init", "err", err)
		os.Exit(1)
	}
	if !cfg.InsecureDev {
		go app.canon.watch(context.Background())
		go app.accessLoop(context.Background())
		go func() { time.Sleep(time.Minute); app.statusLoop(context.Background()) }()
	}
	if dir := os.Getenv("LOCAL_BACKUP_DIR"); dir != "" {
		go app.localBackups(context.Background(), dir)
	}
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// no WriteTimeout: live video streams are long responses
	}
	bg, stopBg := context.WithCancel(context.Background())
	trafficDone := make(chan struct{})
	go func() { app.traffic.Run(bg); close(trafficDone) }()
	go keepAwake(bg)
	go func() {
		slog.Info("listening", "port", cfg.Port, "redis", cfg.RedisURL != "")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server", "err", err)
			os.Exit(1)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	stopBg()
	<-trafficDone
}
