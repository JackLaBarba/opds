package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/catalog"
	"github.com/JackLaBarba/opds/internal/opds"
	"github.com/JackLaBarba/opds/internal/storage"
	"github.com/JackLaBarba/opds/internal/web"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx := context.Background()
	store, err := openStore(ctx)
	if err != nil {
		logger.Error("failed to initialize storage", "err", err)
		os.Exit(1)
	}
	defer store.Close()

	usersFile := envOrDefault("OPDS_USERS_FILE", "/secrets/users.json")
	title := envOrDefault("OPDS_TITLE", "OPDS Library")
	refreshTTL := parseDurationEnv("OPDS_REFRESH_TTL", 30*time.Second)
	pageSize := parseIntEnv("OPDS_PAGE_SIZE", 50)
	trustedProxyHops := parseNonNegIntEnv("OPDS_TRUSTED_PROXY_HOPS", auth.DefaultTrustedProxyHops())
	port := envOrDefault("PORT", "8080")

	authenticator, err := auth.NewAuthenticator(auth.Config{
		Realm:            title,
		UsersFilePath:    usersFile,
		TrustedProxyHops: trustedProxyHops,
		Logger:           logger,
	})
	if err != nil {
		logger.Error("failed to initialize authenticator", "users_file", usersFile, "err", err)
		os.Exit(1)
	}

	cache := catalog.NewCache(store, storage.ErrNotFound, refreshTTL)
	cache.SetLogger(logger)

	webHandler, err := web.NewHandler(web.Config{
		Title:            title,
		PublicBaseURL:    os.Getenv("OPDS_PUBLIC_URL"),
		TrustedProxyHops: trustedProxyHops,
		CatalogCache:     cache,
		Logger:           logger,
	})
	if err != nil {
		logger.Error("failed to initialize web ui", "err", err)
		os.Exit(1)
	}

	srv := opds.NewServer(opds.ServerConfig{
		Title:         title,
		PageSize:      pageSize,
		Store:         store,
		CatalogCache:  cache,
		Authenticator: authenticator,
		WebHandler:    webHandler,
		Logger:        logger,
	})

	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           srv,
		MaxHeaderBytes:    16 << 10, // 16 KiB header guard
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		logger.Info("shutting down server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	logger.Info("starting opds-server", "port", port, "title", title, "trusted_proxy_hops", trustedProxyHops)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func openStore(ctx context.Context) (storage.Store, error) {
	if localDir := os.Getenv("OPDS_LOCAL_DIR"); localDir != "" {
		return storage.NewLocalStore(localDir)
	}
	bucket := os.Getenv("OPDS_BUCKET")
	if bucket == "" {
		return nil, errors.New("OPDS_BUCKET (or OPDS_LOCAL_DIR for local dev) must be set")
	}
	return storage.NewGCSStore(ctx, bucket)
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseDurationEnv(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func parseIntEnv(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func parseNonNegIntEnv(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}
