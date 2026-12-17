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

	busclient "github.com/amjil/mgl-event-bus/pkg/client"
	busconfig "github.com/amjil/mgl-event-bus/pkg/config"
	busoutbox "github.com/amjil/mgl-event-bus/pkg/outbox"

	"mgl-storage/internal/api"
	"mgl-storage/internal/api/handlers"
	"mgl-storage/internal/auth"
	"mgl-storage/internal/authorization"
	"mgl-storage/internal/config"
	"mgl-storage/internal/events"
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

	// 3. Optional mgl-event-bus (outbox + messaging ref consumers).
	var (
		bus          *busclient.Client
		outboxStore  *busoutbox.Store
		outboxWorker *busoutbox.Worker
		publisher    *events.Publisher
	)

	if cfg.EventBusEnabled {
		outboxStore = busoutbox.NewStore(dbPool)

		bus, err = busclient.Connect(busconfig.Config{
			ServiceName: events.ServiceName,
			URL:         cfg.EventBusURL,
			Username:    cfg.EventBusUser,
			Password:    cfg.EventBusPassword,
			Token:       cfg.EventBusToken,
			TLSCAFile:   cfg.EventBusTLSCA,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("failed to connect mgl-event-bus", "error", err)
			os.Exit(1)
		}

		outboxWorker, err = busoutbox.NewWorker(dbPool, bus, busoutbox.WorkerConfig{
			ServiceName: events.ServiceName,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("failed to init outbox worker", "error", err)
			os.Exit(1)
		}
		go func() {
			_ = outboxWorker.Run(rootCtx)
		}()

		refRepo := repository.NewObjectRefRepository()
		publisher = events.NewPublisher(outboxStore, outboxWorker)

		if err := events.RegisterConsumers(rootCtx, bus, dbPool, refRepo, logger); err != nil {
			logger.Error("failed to register event bus consumers", "error", err)
			os.Exit(1)
		}
		if err := events.RegisterIdentityConsumer(
			rootCtx, bus, dbPool, refRepo, publisher, cfg.PurgeKeepReferenced, logger,
		); err != nil {
			logger.Error("failed to register identity deleted consumer", "error", err)
			os.Exit(1)
		}
	}

	// 4. Wire repositories, media processor, services, and HTTP handlers.
	fileRepo := repository.NewFileRepository(dbPool, outboxStore)
	imageRepo := repository.NewImageRepository(dbPool, outboxStore)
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

	if publisher != nil {
		fileSvc.SetOutboxNotifier(publisher)
		imageSvc.SetOutboxNotifier(publisher)
	}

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
		cfg.CORSAllowedOrigins,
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
		logger.Info("mgl-storage listening", "addr", cfg.ListenAddr(), "env", cfg.AppEnv, "event_bus", cfg.EventBusEnabled)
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
	if bus != nil {
		if err := bus.Close(shutdownCtx); err != nil {
			logger.Warn("event bus close warning", "error", err)
		}
	}
	logger.Info("mgl-storage stopped cleanly")
}
