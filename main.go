package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web/*
var embeddedWeb embed.FS

type Config struct {
	Port        string
	DataDir     string
	Retention   time.Duration
	MaxFileSize int64 // 0 = unlimited
	PIN         string
	ChunkSize   int64
}

func loadConfig() (Config, error) {
	cfg := Config{
		Port:      getEnvDefault("PORT", "8080"),
		DataDir:   getEnvDefault("DATA_DIR", "/var/lib/drop"),
		Retention: 24 * time.Hour,
		PIN:       os.Getenv("PIN"),
		ChunkSize: 32 << 20, // 32 MiB chunks
	}

	if rawRet := strings.TrimSpace(os.Getenv("RETENTION")); rawRet != "" {
		d, err := parseRetention(rawRet)
		if err != nil {
			return cfg, fmt.Errorf("invalid RETENTION %q: %w", rawRet, err)
		}
		if d <= 0 {
			return cfg, fmt.Errorf("RETENTION must be positive, got %q", rawRet)
		}
		cfg.Retention = d
	}

	if rawMax := strings.TrimSpace(os.Getenv("MAX_FILE_SIZE")); rawMax != "" {
		n, err := parseByteSize(rawMax)
		if err != nil {
			return cfg, fmt.Errorf("invalid MAX_FILE_SIZE %q: %w", rawMax, err)
		}
		if n < 0 {
			return cfg, fmt.Errorf("MAX_FILE_SIZE cannot be negative")
		}
		cfg.MaxFileSize = n
	}

	return cfg, nil
}

func getEnvDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// parseRetention extends time.ParseDuration with "d" (days) and "w" (weeks) suffixes.
func parseRetention(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if strings.HasSuffix(s, "d") {
		val, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(val * float64(24*time.Hour)), nil
	}
	if strings.HasSuffix(s, "w") {
		val, err := strconv.ParseFloat(strings.TrimSuffix(s, "w"), 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(val * float64(7*24*time.Hour)), nil
	}
	return 0, fmt.Errorf("unsupported duration format %q (examples: 1h, 24h, 7d, 1w)", s)
}

// parseByteSize parses raw integers or human sizes like 500MB, 50GB, 1T (base-1024).
func parseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" || s == "0" || s == "UNLIMITED" {
		return 0, nil
	}

	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1 << 40}, {"TB", 1 << 40}, {"T", 1 << 40},
		{"GIB", 1 << 30}, {"GB", 1 << 30}, {"G", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"M", 1 << 20},
		{"KIB", 1 << 10}, {"KB", 1 << 10}, {"K", 1 << 10},
		{"B", 1},
	}

	for _, item := range suffixes {
		if strings.HasSuffix(s, item.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, item.suffix))
			v, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return 0, err
			}
			return int64(v * float64(item.mult)), nil
		}
	}

	return strconv.ParseInt(s, 10, 64)
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[hopscotch] ")

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	store, err := NewStore(cfg.DataDir)
	if err != nil {
		log.Fatalf("storage init failed: %v", err)
	}

	webFS, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		log.Fatalf("embedded assets error: %v", err)
	}

	app := NewServer(cfg, store, webFS)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Background expiry & stale upload cleaner (runs every minute).
	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if removed := store.PurgeExpired(); removed > 0 {
					log.Printf("expired %d file(s)", removed)
					app.hub.Broadcast()
				}
				if cleaned := store.PurgeStaleUploads(6 * time.Hour); cleaned > 0 {
					log.Printf("cleaned %d abandoned upload(s)", cleaned)
				}
			}
		}
	}()

	addr := ":" + cfg.Port
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           app.Routes(),
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       0, // Required for 50 GB+ streaming uploads
		WriteTimeout:      0, // Required for 50 GB+ downloads and SSE
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		pinState := "disabled"
		if cfg.PIN != "" {
			pinState = "enabled"
		}
		maxState := "unlimited"
		if cfg.MaxFileSize > 0 {
			maxState = fmt.Sprintf("%d bytes", cfg.MaxFileSize)
		}
		log.Printf("listening on %s (data=%s, retention=%s, max_size=%s, pin=%s)",
			addr, cfg.DataDir, cfg.Retention, maxState, pinState)

		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")
	app.hub.CloseAll()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
	log.Println("stopped")
}
