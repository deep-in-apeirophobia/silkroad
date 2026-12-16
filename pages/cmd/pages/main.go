// Command pages serves published agent pages read-only from the pages
// bucket. See docs/pages-api.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"agent-platform/pages/internal/s3"
	"agent-platform/pages/internal/server"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("pages stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	get := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	mode := get("PAGES_MODE", "tailnet")
	listen := get("PAGES_LISTEN_ADDR", ":8080")
	key := get("PAGES_SHARE_KEY", "")
	var appHosts map[string]string
	switch mode {
	case "public":
		if len(key) < 32 {
			return errors.New("public mode requires PAGES_SHARE_KEY of at least 32 bytes")
		}
		listen = get("PAGES_PUBLIC_LISTEN_ADDR", ":8081")
		var err error
		if appHosts, err = server.ParseAppHosts(get("PAGES_APP_HOSTS", "")); err != nil {
			return fmt.Errorf("PAGES_APP_HOSTS: %w", err)
		}
	case "tailnet":
	default:
		return errors.New("PAGES_MODE must be tailnet or public")
	}
	endpoint := get("PAGES_S3_ENDPOINT", "")
	if endpoint == "" {
		return errors.New("PAGES_S3_ENDPOINT is required")
	}
	if get("PAGES_S3_ACCESS_KEY", "") == "" || get("PAGES_S3_SECRET_KEY", "") == "" {
		return errors.New("PAGES_S3_ACCESS_KEY and PAGES_S3_SECRET_KEY are required")
	}
	bucket := get("PAGES_S3_BUCKET", "pages")
	client, err := s3.New(s3.Config{
		Endpoint:  endpoint,
		Region:    get("PAGES_S3_REGION", "garage"),
		AccessKey: get("PAGES_S3_ACCESS_KEY", ""),
		SecretKey: get("PAGES_S3_SECRET_KEY", ""),
		Bucket:    bucket,
	})
	if err != nil {
		return err
	}

	srv := server.New(server.Config{Store: client, Logger: log, Public: mode == "public", ShareKey: key, AppHosts: appHosts})
	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Long enough to stream a large file to a slow client.
		WriteTimeout:   10 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	errc := make(chan error, 2)
	if mode == "public" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /metrics", srv.Metrics)
		metrics := &http.Server{Addr: ":9090", Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}
		defer metrics.Close()
		go func() { errc <- metrics.ListenAndServe() }()
	}
	go func() { errc <- httpSrv.Serve(ln) }()
	log.Info("pages listening", "addr", ln.Addr().String(), "s3_endpoint", endpoint, "bucket", bucket)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutCtx)
}
