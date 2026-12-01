package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/api"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/config"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/database"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/licensing"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/releases"
	"github.com/cyfox-labs/updates-mysoc-ai/internal/server/storage"
)

var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildTime = "unknown"
)

func main() {
	// Surface the build version and commit through the API (e.g. /health).
	api.Version = Version
	api.GitCommit = GitCommit

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	// Print banner
	printBanner()

	// Initialize database
	db, err := database.New(cfg.Database)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer db.Close()

	// Bring the schema to head before serving anything. A failed migration
	// aborts startup: better a visibly down server than one running against
	// a half-migrated schema.
	if err := db.Migrate(context.Background()); err != nil {
		log.Fatalf("Failed to migrate database: %v", err)
	}

	// Initialize storage
	store, err := storage.New(cfg.Storage)
	if err != nil {
		log.Fatalf("Failed to initialize storage: %v", err)
	}

	// Create API server
	server := api.NewServer(cfg, db, store)

	// SERVER_HOST participates in the bind address so production can listen
	// on 127.0.0.1 only, behind the TLS-terminating proxy. These timeouts
	// bound ordinary requests; artifact uploads and downloads push their own
	// connection deadlines forward while bytes move (api/transfer.go), so an
	// artifact of any size is cut only when it stops moving.
	httpServer := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port),
		Handler:      server.Router(),
		ReadTimeout:  cfg.Server.UploadTimeout,
		WriteTimeout: cfg.Server.UploadTimeout + 2*time.Minute,
		IdleTimeout:  2 * time.Minute,
	}

	// Start server in goroutine
	go func() {
		log.Printf("Starting update server on port %d", cfg.Server.Port)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	retentionCtx, stopRetention := context.WithCancel(context.Background())
	go releases.NewService(db, store).RunRetention(retentionCtx, releases.RetentionPolicy{
		ProductionKeep:      cfg.Retention.ProductionKeep,
		MinAge:              cfg.Retention.MinAge,
		MaxPerRun:           100,
		QualificationPrefix: cfg.Server.DualArtifactChannelPrefix,
	}, cfg.Retention.Interval, 10*time.Minute, func(ctx context.Context) (*releases.Installed, error) {
		devices, versions, err := licensing.NewInstanceRepository(db).InstalledVersions(ctx)
		if err != nil {
			return nil, err
		}
		installed := releases.NewInstalled(devices)
		for _, v := range versions {
			installed.AddReported(v.Kind, v.Product, v.Version)
		}
		return installed, nil
	})

	// Wait for interrupt signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")
	stopRetention()

	// Graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(ctx); err != nil {
		log.Fatalf("Server forced to shutdown: %v", err)
	}

	log.Println("Server exited gracefully")
}

func printBanner() {
	fmt.Printf(`
╔═══════════════════════════════════════════════════════════╗
║           MySoc Update Server                             ║
║                                                           ║
║   Version:  %s                                       ║
║   Commit:   %s                                      ║
║   Built:    %s                            ║
╚═══════════════════════════════════════════════════════════╝

`, Version, GitCommit, BuildTime)
}
