package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/api"
	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/executor"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
	"github.com/hermes-scheduler/hermes/internal/notifier"
	"github.com/hermes-scheduler/hermes/internal/runners"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
	"github.com/hermes-scheduler/hermes/internal/web"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	if cfg.Auth.Username == "admin" && cfg.Auth.Password == "admin" {
		log.Println("Warning: using default admin credentials; set HERMES_USERNAME and HERMES_PASSWORD")
	}

	sessionStore, err := auth.NewSessionStore(&cfg.Session)
	if err != nil {
		log.Fatalf("Failed to initialize session store: %v", err)
	}

	if err := os.MkdirAll(cfg.Logs.Directory, 0750); err != nil {
		log.Fatalf("Failed to create logs directory: %v", err)
	}

	db, err := database.New(cfg.Database.Path)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer db.Close()

	registry := runners.NewRegistry()
	registry.Register(runners.NewShellRunner(cfg.Scripts.Directory))
	registry.Register(runners.NewDockerRunner())

	notif := notifier.New(db, &cfg.Notify, cfg.Server.DomainURL, cfg.Server.ServerName)
	exec := executor.New(db, registry, cfg.Logs.Directory, notif)

	fleetMgr, err := fleet.New(db, notif, cfg.Server, cfg.Fleet)
	if err != nil {
		log.Fatalf("Failed to initialize fleet manager: %v", err)
	}
	fleetMgr.Start()

	sched := scheduler.New(db, exec)
	if err := sched.Start(); err != nil {
		log.Fatalf("Failed to start scheduler: %v", err)
	}

	if err := db.ClearOldNotifications(30); err != nil {
		log.Printf("Warning: failed to clear old notifications: %v", err)
	}

	// Execution log retention: sweep at boot and every 24h while the
	// server runs. HERMES_LOG_RETENTION_DAYS=0 (default) keeps logs
	// forever and skips the sweep entirely.
	retentionStop := make(chan struct{})
	if cfg.Logs.RetentionDays > 0 {
		exec.RunLogRetention(cfg.Logs.RetentionDays)
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					exec.RunLogRetention(cfg.Logs.RetentionDays)
				case <-retentionStop:
					return
				}
			}
		}()
	}

	jobs, err := db.ListJobs()
	jobCount := 0
	if err == nil {
		for _, j := range jobs {
			if j.Status == "enabled" {
				jobCount++
			}
		}
	}
	notif.SystemNotify("Hermes Started", fmt.Sprintf("Hermes is ready. %d jobs are scheduled.", jobCount))

	limiter := auth.NewLoginRateLimiter()
	root := mux.NewRouter()

	var backupSealer *backup.Sealer
	if cfg.Backup.Key != "" {
		if backupSealer, err = backup.NewSealer(cfg.Backup.Key); err != nil {
			log.Fatalf("Failed to initialize backup sealer: %v", err)
		}
	}
	// Fail the backup runs a crashed process left marked "running",
	// then sweep the staging directories those runs left behind, before
	// any new run can start.
	if marked, err := db.MarkStaleRunningFailed(); err != nil {
		log.Printf("Warning: failed to mark stale backup runs: %v", err)
	} else if marked > 0 {
		log.Printf("Marked %d stale backup runs as failed", marked)
	}
	if removed, sweepErr := backup.SweepStaleStaging(cfg.Backup.StagingDir); sweepErr != nil {
		log.Printf("Warning: failed to sweep stale backup staging directories: %v", sweepErr)
	} else if removed > 0 {
		log.Printf("Removed %d stale backup staging directories", removed)
	}
	backupService := backup.NewServiceWithRuns(db, backupSealer,
		backup.Restic{CacheDir: cfg.Backup.CacheDir},
		cfg.Backup.StagingDir, cfg.Logs.Directory,
		backup.PreStepExecutor{StagingBase: cfg.Backup.StagingDir})
	backupService.Fleet = fleetMgr

	// Receiving backups from Fleet peers: off until enabled in the
	// database, which is checked every few seconds.
	receiveServer := backup.NewReceiveServer(db, backupSealer, backup.ReceiveConfig{
		DataDir: cfg.Receive.DataDir,
		Listen:  cfg.Receive.Listen,
		TLSCert: cfg.Receive.TLSCert,
		TLSKey:  cfg.Receive.TLSKey,
	})
	go receiveServer.Run(retentionStop, 10*time.Second)

	// Backup run retention: sweep at boot and every 24h while the
	// server runs, removing old run records and their log files.
	// HERMES_BACKUP_RUN_RETENTION_DAYS=0 keeps them forever. The sweep
	// runs after the stale-running mark above, so the runs a crash
	// left behind are already finished and can be pruned by age.
	if cfg.Backup.RunRetentionDays > 0 {
		pruneBackupRuns := func() {
			removed, err := backupService.PruneRuns(cfg.Backup.RunRetentionDays)
			if err != nil {
				log.Printf("Warning: failed to prune old backup runs: %v", err)
			} else if removed > 0 {
				log.Printf("Pruned %d old backup runs", removed)
			}
		}
		pruneBackupRuns()
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					pruneBackupRuns()
				case <-retentionStop:
					return
				}
			}
		}()
	}

	// Alert on failed and partial backup runs, including those a crash
	// left behind.
	monitors := monitor.New(db, notif)
	logAlertError := func(err error) {
		if err != nil {
			log.Printf("Warning: failed to alert: %v", err)
		}
	}
	backupService.OnRunFinished(func(plan *models.BackupPlan, run *models.BackupRun, runErr error) {
		result := monitor.BackupRunResult(plan, run, runErr)
		go func() { logAlertError(monitors.Report(result)) }()
	})
	backupService.OnRestoreTestFinished(func(plan *models.BackupPlan, test *models.BackupRestoreTest, testErr error) {
		if result, report := monitor.RestoreTestResult(plan, test, testErr); report {
			go func() { logAlertError(monitors.Report(result)) }()
		}
	})
	go func() { logAlertError(monitors.Evaluate(context.Background(), monitor.BackupRuns{Store: db})) }()

	// Backup plans fire through the scheduler: install the runner that
	// runs them and register the plans that exist when the server
	// starts. Plans created, updated or deleted later are registered by
	// the handlers that change them.
	sched.SetBackupRunner(backupService)
	if err := sched.ScheduleBackupPlans(); err != nil {
		log.Printf("Warning: failed to schedule backup plans: %v", err)
	}

	// Scheduled health checks, according to their settings.
	monitorService := monitor.NewService(db, monitors, sched, filepath.Dir(cfg.Database.Path))
	if err := monitorService.ScheduleAll(); err != nil {
		log.Printf("Warning: failed to schedule monitors: %v", err)
	}

	// Check and prune the repositories received from peers. A shutdown
	// stops a running restic.
	// The repositories the checker is working on: the receive page tells
	// its locks apart from an upload's.
	var checking sync.Map
	receiveCtx, stopReceiveChecks := context.WithCancel(context.Background())
	receiveChecker := &backup.ReceiveChecker{
		Store:  db,
		Sealer: backupSealer,
		Restic: backup.Restic{CacheDir: cfg.Backup.CacheDir},
		RepoDir: func(r *models.ReceiveRepo) string {
			checking.Store(r.Username, true)
			return receiveServer.RepoDir(r)
		},
		Pruned: receiveServer.Restart,
		OnFinished: func(repo models.ReceiveRepo, check models.ReceiveCheck) {
			checking.Delete(repo.Username)
			name := fmt.Sprintf("#%d", repo.PeerID)
			if peer, err := db.GetPeer(repo.PeerID); err == nil && peer != nil {
				name = peer.Name
			}
			if result, report := monitor.ReceiveCheckResult(name, repo, check); report {
				logAlertError(monitors.Report(result))
			}
		},
	}
	if err := sched.AddMonitor("receive-check", cfg.Receive.CheckCron, true, func() {
		if err := receiveChecker.Run(receiveCtx); err != nil {
			log.Printf("Warning: receive check: %v", err)
		}
	}); err != nil {
		log.Fatalf("Invalid HERMES_RECEIVE_CHECK_CRON: %v", err)
	}

	apiHandler := api.New(db, sched, exec, fleetMgr)
	webHandler := web.New(db, sched, exec, fleetMgr, sessionStore, limiter, &cfg.Auth, cfg.Server, cfg.Server.TrustProxy, cfg.Scripts.Directory, backupService)
	webHandler.SetMonitors(monitorService)

	webHandler.RegisterPublicRoutes(root)

	apiRouter := root.PathPrefix("/api").Subrouter()
	apiHandler.RegisterFleetPublicRoutes(apiRouter)

	peerSecret := func() string {
		secret, err := fleetMgr.PeerSecret()
		if err != nil {
			return ""
		}
		return secret
	}
	apiRouter.Handle("/fleet/handshake", auth.PeerAuthMiddleware(peerSecret)(http.HandlerFunc(apiHandler.FleetHandshake))).Methods("POST")
	// An offer shows membership with this node's secret; so does the
	// confirmation this node gets back for its own offers.
	pairAuth := auth.PeerAuthMiddleware(peerSecret)
	apiRouter.Handle("/fleet/pairkey", pairAuth(api.FleetPairKeyOffer(fleetMgr))).Methods("POST")
	apiRouter.Handle("/fleet/pairkey/confirm", pairAuth(api.FleetPairKeyConfirm(fleetMgr))).Methods("POST")
	apiRouter.Handle("/fleet/heartbeat", auth.PeerHeartbeatMiddleware(fleetMgr.AuthenticatePeerSecret)(http.HandlerFunc(apiHandler.FleetHeartbeat))).Methods("POST")
	receiveURL := backup.ReceiveBaseURL(cfg.Receive.PublicURL, cfg.Server.DomainURL,
		cfg.Receive.Listen, cfg.Receive.TLSCert != "")
	webHandler.SetReceive(web.ReceiveInfo{Listen: cfg.Receive.Listen, URL: receiveURL,
		Available: backupSealer != nil, RepoDir: receiveServer.RepoDir,
		Checking: func(r *models.ReceiveRepo) bool {
			_, ok := checking.Load(r.Username)
			return ok
		}})
	provisioner := &backup.Provisioner{
		Store:   db,
		Sealer:  backupSealer,
		BaseURL: receiveURL,
		Sync:    receiveServer.Sync,
		RepoDir: receiveServer.RepoDir,
	}
	peerOnly := auth.PeerHeartbeatMiddleware(fleetMgr.AuthenticatePeerSecret)
	apiRouter.Handle("/fleet/backup/repo", peerOnly(api.FleetReceiveRepo(fleetMgr, provisioner))).Methods("POST")
	apiRouter.Handle("/fleet/backup/status", peerOnly(api.FleetReceiveStatus(fleetMgr, provisioner))).Methods("GET")

	adminAPI := apiRouter.PathPrefix("").Subrouter()
	adminAPI.Use(auth.BasicAuthMiddleware(&cfg.Auth))
	apiHandler.RegisterRoutes(adminAPI)
	apiHandler.RegisterFleetRoutes(adminAPI)
	api.RegisterBackupRoutes(adminAPI, backupService)
	api.RegisterBackupPlanRoutes(adminAPI, db, backupService, sched)

	webRouter := root.NewRoute().MatcherFunc(func(r *http.Request, _ *mux.RouteMatch) bool {
		path := r.URL.Path
		return path != "/login" && !strings.HasPrefix(path, "/static/") && !strings.HasPrefix(path, "/api/")
	}).Subrouter()
	webRouter.Use(auth.SessionMiddleware(sessionStore))
	webHandler.RegisterRoutes(webRouter)

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	server := &http.Server{
		Addr:    addr,
		Handler: root,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutting down...")
		close(retentionStop)
		stopReceiveChecks()
		fleetMgr.Stop()
		sched.Stop()
		receiveServer.Stop()
		server.Close()
	}()

	log.Printf("Hermes started on http://0.0.0.0%s", addr)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}
