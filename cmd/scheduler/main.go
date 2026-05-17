package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/api"
	"github.com/chicogong/dgpu-scheduler/pkg/config"
	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
	"go.uber.org/zap"
)

var (
	Version   = "dev"
	GitCommit = "unknown"
	BuildTime = "unknown"
)

func main() {
	var (
		configFile  = flag.String("config", "configs/scheduler.yaml", "Path to config file")
		showVersion = flag.Bool("version", false, "Show version information")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("DGPU Scheduler\n")
		fmt.Printf("  Version:    %s\n", Version)
		fmt.Printf("  Git Commit: %s\n", GitCommit)
		fmt.Printf("  Build Time: %s\n", BuildTime)
		os.Exit(0)
	}

	cfg, err := config.LoadSchedulerConfig(*configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	log, err := logger.New(logger.Config{
		Level:  cfg.Logging.Level,
		Format: cfg.Logging.Format,
		Output: cfg.Logging.Output,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = log.Sync() }()

	isMaster := cfg.Scheduler.Role == "master"
	hostname, _ := os.Hostname()
	schedulerID := fmt.Sprintf("%s-%s", cfg.Scheduler.Role, hostname)

	log.Info("Starting DGPU Scheduler",
		zap.String("version", Version),
		zap.String("config", *configFile),
		zap.String("role", cfg.Scheduler.Role),
	)

	// State manager.
	stateManager := scheduler.NewStateManager(cfg.Storage.SnapshotDir, log)
	if err := stateManager.LoadSnapshot(); err != nil {
		log.Warn("Failed to load snapshot, starting with empty state", zap.Error(err))
	}
	stateManager.SetQuota(cfg.Quota.OnlinePercent, cfg.Quota.BatchPercent)
	stateManager.StartPeriodicSnapshot(time.Duration(cfg.Scheduler.SnapshotInterval) * time.Second)

	// Scheduling engine. Only the active master schedules; a standby starts
	// inactive and is promoted by the failover monitor.
	engine := scheduler.NewEngine(stateManager, log)
	engine.SetActive(isMaster)
	engine.Start(
		time.Duration(cfg.Scheduler.ScheduleInterval)*time.Second,
		time.Duration(cfg.Agent.HeartbeatTimeout)*time.Second,
	)

	// gRPC server (agents + replication).
	grpcServer := api.NewGRPCServer(stateManager, engine, log, schedulerID)
	if err := grpcServer.Start(cfg.Server.GRPCAddress); err != nil {
		log.Fatal("Failed to start gRPC server", zap.Error(err))
	}

	// REST API server.
	restServer := api.NewRESTServer(stateManager, engine, log)
	if err := restServer.Start(cfg.Server.HTTPAddress); err != nil {
		log.Fatal("Failed to start REST API server", zap.Error(err))
	}

	// Master-standby replication.
	var (
		replicator *api.Replicator
		monitor    *api.FailoverMonitor
	)
	if cfg.Replication.Enabled && cfg.Replication.PeerAddress != "" {
		replInterval := time.Duration(cfg.Replication.HeartbeatInterval) * time.Second
		replTimeout := time.Duration(cfg.Replication.HeartbeatTimeout) * time.Second
		if isMaster {
			replicator = api.NewReplicator(stateManager, cfg.Replication.PeerAddress, replInterval, log)
			replicator.Start()
		} else {
			monitor = api.NewFailoverMonitor(engine, cfg.Replication.PeerAddress, replInterval, replTimeout, schedulerID, log)
			monitor.Start()
		}
	}

	log.Info("DGPU Scheduler started successfully",
		zap.String("grpc_address", cfg.Server.GRPCAddress),
		zap.String("http_address", cfg.Server.HTTPAddress),
		zap.Bool("active_master", engine.IsActive()),
	)

	// Wait for shutdown signal.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Info("Shutting down DGPU Scheduler...")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if replicator != nil {
		replicator.Stop()
	}
	if monitor != nil {
		monitor.Stop()
	}
	engine.Stop()
	grpcServer.Stop()
	if err := restServer.Stop(ctx); err != nil {
		log.Warn("REST server shutdown error", zap.Error(err))
	}
	stateManager.Stop()

	log.Info("DGPU Scheduler stopped")
}
