package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug", "trace":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func main() {
	cfg, err := Load()
	if err != nil {
		slog.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))
	slog.SetDefault(logger)

	upClient := NewClient(cfg.UpstreamURL, cfg.MusicDir)
	probeCache := NewCache(cfg.CacheDir, upClient, cfg.FFprobePath)
	pipeline := NewPipeline(cfg)
	if pipeline.Available() {
		pipeline.AACEncoder(context.Background())
	}
	spatialCache := NewSpatialCache(cfg.CacheDir, cfg.CacheMaxBytes, cfg.MaxConcurrentPerUser, cfg.IdleCancelGrace, pipeline)

	srv, err := NewServer(cfg, upClient, probeCache, pipeline, spatialCache)
	if err != nil {
		slog.Error("failed to initialize proxy server", "err", err)
		os.Exit(1)
	}
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		BaseContext:       func(net.Listener) context.Context { return srv.Context() },
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("starting navidrome spatial proxy",
			"config", cfg.ConfigPath,
			"listen", cfg.ListenAddr,
			"upstream", cfg.UpstreamURL,
			"mpvAvailable", pipeline.Available(),
			"mpvOpenJOC", pipeline.MPVOpenJOC(),
			"mpvVersion", pipeline.MPVVersion(),
			"mpvPath", pipeline.MPVPath(),
			"ffmpegPath", pipeline.FFmpegPath(),
			"cacheDir", cfg.CacheDir,
			"profileKey", cfg.SpatialProfileKey(cfg.SpatialBitRate),
			"enableVideo", cfg.EnableVideo,
		)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutting down navidrome spatial proxy")
		go srv.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if sErr := httpServer.Shutdown(shutdownCtx); sErr != nil {
			slog.Error("graceful shutdown failed", "err", sErr)
			_ = httpServer.Close()
		}
		srv.Close()
	case serveErr := <-errCh:
		if serveErr != nil {
			slog.Error("http server exited with error", "err", serveErr)
			os.Exit(1)
		}
	}
}
