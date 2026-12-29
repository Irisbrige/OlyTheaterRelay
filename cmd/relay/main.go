// Command relay runs the KinelumRelay HTTP server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"kinelumrelay/internal/auth"
	"kinelumrelay/internal/cache"
	"kinelumrelay/internal/config"
	"kinelumrelay/internal/danmu"
	"kinelumrelay/internal/httpapi"
	"kinelumrelay/internal/imagecache"
	"kinelumrelay/internal/imdb"
	"kinelumrelay/internal/ratelimit"
	"kinelumrelay/internal/relay"
	"kinelumrelay/internal/upstream"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "kinelum-relay:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env-file", "", "path to env file (default: .env, then .dev.vars, if present)")
	flag.Parse()

	if *envFile != "" {
		if err := config.LoadEnvFile(*envFile); err != nil {
			return fmt.Errorf("load env file: %w", err)
		}
	} else {
		_ = config.LoadEnvFile(".env")
		_ = config.LoadEnvFile(".dev.vars")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	jsonCacheDir := filepath.Join(cfg.DataDir, "cache", "json")
	imgCacheDir := filepath.Join(cfg.DataDir, "cache", "images")
	diskDir := ""
	if cfg.KVCacheEnabled {
		diskDir = jsonCacheDir
	}
	store, err := cache.New(cache.Config{
		MemMaxBytes:  cfg.CacheMaxBytes,
		DiskDir:      diskDir,
		DiskMaxBytes: cfg.DiskJSONCacheMaxBytes,
	})
	if err != nil {
		return fmt.Errorf("init json cache: %w", err)
	}
	imgCache, err := imagecache.New(imgCacheDir, cfg.ImageCacheMaxBytes, nil)
	if err != nil {
		return fmt.Errorf("init image cache: %w", err)
	}

	upstreamTimeout := time.Duration(cfg.UpstreamTimeoutSeconds) * time.Second
	up := upstream.New(cfg.TMDBAPIBase, cfg.TMDBImageBase, cfg.TMDBToken, upstreamTimeout)
	relaySvc := relay.New(relay.Config{
		Cache:           store,
		Upstream:        up,
		PersistEnabled:  cfg.KVCacheEnabled,
		UpstreamTimeout: upstreamTimeout,
	})

	var danmuClient *danmu.Client
	var danmuRelay *relay.Service
	if len(cfg.DanmuAPIUpstreams) > 0 {
		ups := make([]danmu.Upstream, 0, len(cfg.DanmuAPIUpstreams))
		for _, u := range cfg.DanmuAPIUpstreams {
			ups = append(ups, danmu.Upstream{BaseURL: u.BaseURL, Token: u.Token})
		}
		danmuTimeout := time.Duration(cfg.DanmuAPITimeoutSeconds) * time.Second
		danmuClient = danmu.New(danmu.Config{
			Upstreams: ups,
			Timeout:   danmuTimeout,
			Logger:    logger,
		})
		// Total budget must cover every upstream's per-request timeout so a
		// hanging primary does not starve failover to the backup.
		danmuRelayTimeout := danmuTimeout * time.Duration(len(ups))
		if danmuRelayTimeout > 110*time.Second {
			danmuRelayTimeout = 110 * time.Second
		}
		if danmuRelayTimeout < danmuTimeout {
			danmuRelayTimeout = danmuTimeout
		}
		danmuRelay = relay.New(relay.Config{
			Cache:           store,
			Upstream:        danmuClient,
			UpstreamName:    "danmu_api",
			PersistEnabled:  cfg.KVCacheEnabled,
			UpstreamTimeout: danmuRelayTimeout,
		})
	}

	var imdbMgr *imdb.Manager
	if cfg.IMDBRatingsEnabled {
		imdbMgr = imdb.New(imdb.Config{
			URL:             cfg.IMDBRatingsURL,
			LocalFile:       cfg.IMDBRatingsFile,
			DiskPath:        filepath.Join(cfg.DataDir, "imdb", "title.ratings.tsv.gz"),
			RefreshInterval: time.Duration(cfg.IMDBRatingsRefreshHours) * time.Hour,
			Logger:          logger,
		})
		imdbMgr.LoadLocal()
	}

	keys := []auth.Key{{ID: cfg.SigningKeyIDCurrent, Secret: []byte(cfg.SigningSecretCurrent)}}
	if cfg.SigningSecretPrevious != "" {
		keys = append(keys, auth.Key{ID: cfg.SigningKeyIDPrevious, Secret: []byte(cfg.SigningSecretPrevious)})
	}
	authn := auth.New(auth.Config{
		Keys:           keys,
		MaxSkewSeconds: cfg.MaxTimestampSkewSeconds,
	})

	apiLimiter := ratelimit.New(cfg.RateLimitAPI, cfg.RateLimitWindowSeconds, nil)
	imgLimiter := ratelimit.New(cfg.RateLimitIMG, cfg.RateLimitWindowSeconds, nil)

	api := httpapi.New(httpapi.Config{
		MaxURLLength: cfg.MaxURLLength,
		TrustProxy:   cfg.TrustProxy,
		Auth:         authn,
		APILimiter:   apiLimiter,
		IMGLimiter:   imgLimiter,
		Relay:        relaySvc,
		ImageCache:   imgCache,
		Upstream:     up,
		IMDB:         imdbMgr,
		Danmu:        danmuClient,
		DanmuRelay:   danmuRelay,
		Logger:       logger,
	})

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var imdbWG sync.WaitGroup
	if imdbMgr != nil {
		imdbWG.Add(1)
		go func() {
			defer imdbWG.Done()
			imdbMgr.Run(ctx)
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server starting",
			"addr", cfg.ListenAddr,
			"environment", cfg.Environment,
			"data_dir", cfg.DataDir,
			"disk_cache_enabled", cfg.KVCacheEnabled,
			"imdb_ratings_enabled", cfg.IMDBRatingsEnabled,
			"danmu_api_upstreams", len(cfg.DanmuAPIUpstreams),
			"key_id_current", cfg.SigningKeyIDCurrent,
			"key_id_previous", cfg.SigningKeyIDPrevious,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server error: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	stop()
	waitDone := make(chan struct{})
	go func() {
		imdbWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		logger.Warn("imdb manager shutdown timed out")
	}
	logger.Info("server stopped")
	return nil
}
