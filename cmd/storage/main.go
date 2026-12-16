package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"mgl-storage/internal/api"
	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/config"
	"mgl-storage/internal/grant"
	"mgl-storage/internal/media"
	"mgl-storage/internal/repository"
	"mgl-storage/internal/service"
	"mgl-storage/internal/storage"

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	if err := os.MkdirAll(cfg.TempDir, 0o700); err != nil {
		logger.Error("failed to initialize temp dir", "dir", cfg.TempDir, "error", err)
		os.Exit(1)
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 1. Initialize PostgreSQL pool.
	dbPool, err := pgxpool.New(rootCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to create postgres pool", "error", err)
		os.Exit(1)
	}
	defer dbPool.Close()

	pingCtx, pingCancel := context.WithTimeout(rootCtx, 5*time.Second)
	if err := dbPool.Ping(pingCtx); err != nil {
		pingCancel()
		logger.Error("failed to connect to postgres", "error", err)
		os.Exit(1)
	}
	pingCancel()

	// 2. Initialize SeaweedFS storage (keep running even if home node is offline).
	store := storage.NewSeaweedFSStorage(storage.SeaweedFSConfig{
		Endpoint:              cfg.S3Endpoint,
		Region:                cfg.S3Region,
		Bucket:                cfg.S3Bucket,
		AccessKey:             cfg.S3AccessKey,
		SecretKey:             cfg.S3SecretKey,
		UsePathStyle:          cfg.S3UsePathStyle,
		ChecksumWhenRequired:  cfg.S3ChecksumWhenRequired,
		ConnectTimeout:        cfg.S3ConnectTimeout,
		ResponseHeaderTimeout: cfg.S3ResponseHeaderTimeout,
	})

	s3PingCtx, s3PingCancel := context.WithTimeout(rootCtx, 3*time.Second)
	if err := store.Ping(s3PingCtx); err != nil {
		logger.Warn("seaweedfs unreachable at startup; service will keep running", "error", err)
	} else {
		logger.Info("seaweedfs connection verified", "bucket", cfg.S3Bucket)
	}
	s3PingCancel()

	// 3. Wire repositories, media processor, services, and HTTP handlers.
	fileRepo := repository.NewFileRepository(dbPool)
	imageRepo := repository.NewImageRepository(dbPool)
	variantRepo := repository.NewImageVariantRepository(dbPool)
	cleanupRepo := repository.NewCleanupTaskRepository(dbPool)

	verifier := auth.NewAmjilIDVerifier(auth.AmjilIDConfig{
		BaseURL:      cfg.AmjilIDBaseURL,
		JWKSURL:      cfg.AmjilIDJWKSURL,
		ClientID:     cfg.AmjilIDClientID,
		ClientSecret: cfg.AmjilIDClientSecret,
		ClientAppMap: cfg.AmjilIDClientAppMap,
		Timeout:      5 * time.Second,
	})
	policy := authorization.NewPolicy()

	fileSvc := service.NewFileService(store, fileRepo, cleanupRepo, policy, logger, service.FileServiceConfig{
		MaxFileSize:          cfg.MaxFileSize,
		MaxConcurrentUploads: cfg.MaxConcurrentUploads,
		TempDir:              cfg.TempDir,
	})

	mediaProcessor := media.NewProcessor(media.ProcessorConfig{
		MaxPixels:        cfg.MaxImagePixels,
		MediumMaxEdge:    cfg.MediumMaxEdge,
		ThumbnailMaxEdge: cfg.ThumbnailMaxEdge,
		WebPQuality:      media.DefaultWebPQuality,
		TempDir:          cfg.TempDir,
	})

	imageSvc := service.NewImageService(
		store,
		imageRepo,
		variantRepo,
		cleanupRepo,
		mediaProcessor,
		policy,
		logger,
		service.ImageServiceConfig{
			MaxImageFileSize:             cfg.MaxImageFileSize,
			MaxConcurrentImageProcessing: cfg.MaxConcurrentImageProcessing,
			ProcessTimeout:               60 * time.Second,
			TempDir:                      cfg.TempDir,
		},
	)

	cleanupWorker := service.NewCleanupWorker(
		store,
		fileRepo,
		variantRepo,
		cleanupRepo,
		logger,
		service.CleanupWorkerConfig{
			Interval:      cfg.CleanupInterval,
			BatchSize:     cfg.CleanupBatchSize,
			MaxRetryDelay: cfg.CleanupMaxRetryDelay,
			TempDir:       cfg.TempDir,
			TempFileTTL:   time.Hour,
		},
	)
	cleanupWorker.CleanTempFiles(0)
	go cleanupWorker.Start(rootCtx)

	grantVerifier := grant.NewVerifier(cfg.GrantSecret)
	internalHandler := handlers.NewInternalObjectHandler(fileRepo, imageRepo, variantRepo, policy, logger)

	fileHandler := handlers.NewFileHandler(fileSvc, logger, cfg.MaxFileSize)
	imageHandler := handlers.NewImageHandler(imageSvc, logger, cfg.MaxImageFileSize)
	healthHandler := handlers.NewHealthHandler(dbPool, store)
	router := api.NewRouter(
		logger,
		verifier,
		grantVerifier,
		cfg.InternalServiceTokens,
		fileHandler,
		imageHandler,
		internalHandler,
		healthHandler,
	)

	srv := &http.Server{
		Addr:              cfg.ListenAddr(),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("mgl-storage listening", "addr", cfg.ListenAddr(), "env", cfg.AppEnv)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("http server error", "error", err)
		os.Exit(1)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}
	logger.Info("mgl-storage stopped cleanly")
}
