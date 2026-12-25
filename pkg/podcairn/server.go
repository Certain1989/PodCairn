package podcairn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed static/*
var staticFiles embed.FS

//go:embed templates/*
var templateFiles embed.FS

func Run(cfg Config) error {
	return run(cfg, false)
}

// RunWithInitialization explicitly opts in to provisioning a verified empty
// archive before starting the ordinary writer. Explicit deployment overrides apply.
func RunWithInitialization(cfg Config) error {
	return run(cfg, true)
}

// Check listener configuration without reserving a socket. Availability of
// a local address/port can change; an actual bind is still required at startup.
func validateInitialListener(ctx context.Context, cfg Config) error {
	if cfg.ManagementMode == "headless" {
		return nil
	}
	host, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		return errManagementConfig
	}
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err = net.DefaultResolver.LookupPort(lookup, "tcp", port); err != nil {
		return errManagementConfig
	}
	if host != "" {
		if _, err = netip.ParseAddr(host); err != nil {
			// Native TLS also supports a local hostname. Proxy mode already
			// requires a literal private, loopback or wildcard address.
			if ips, e := net.DefaultResolver.LookupIPAddr(lookup, host); e != nil || len(ips) == 0 {
				return errManagementConfig
			}
		}
	}
	return nil
}

// Use the same keypair loader for initial preflight and the actual listener.
// External TLS files can change between checks, so startup checks them again.
func managementTLSConfig(cfg Config) (*tls.Config, error) {
	if cfg.ManagementMode == "headless" || cfg.TrustedProxyIP != "" || cfg.TrustedProxyHost != "" {
		return nil, nil
	}
	pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil || len(pair.Certificate) == 0 {
		return nil, errManagementConfig
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	now := time.Now()
	if err != nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errManagementConfig
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

// Startup diagnostics are intentionally limited to fixed phases and categories.
// The wrapped cause remains available to errors.Is; it is never rendered or
// logged, since filesystem and upstream errors can contain private values.
type startupFailure struct {
	phase, category string
	cause           error
}

func (e *startupFailure) Error() string { return e.phase + ": " + e.category }
func (e *startupFailure) Unwrap() error { return e.cause }
func startupError(phase string, cause error) error {
	return &startupFailure{phase: phase, category: failureCategory(cause), cause: cause}
}

func failureCategory(cause error) string {
	category := "operation failed; state preserved or held"
	var moved *movedArchiveError
	switch {
	case errors.As(cause, &moved):
		category = "moving the archive here from the backup folder in the config directory was refused: " + restoreRefusal(moved.cause) + ". Correct this and start again; if the config directory now holds more than the backup folder, remove the other files first"
	case errors.Is(cause, errSnapshotMediaMismatch), errors.Is(cause, errCatalogueSnapshot):
		category = restoreRefusal(cause)
	case errors.Is(cause, errUpgradeBackup):
		category = "catalogue upgrade backup failed; check free space and the restricted config/backups directory; preserve existing backup files"
	case errors.Is(cause, errUpgradeHeld):
		category = "catalogue upgrade blocked by unresolved acquisition/repair/deletion or staging evidence; reconcile with the compatible writer before upgrading"
	case errors.Is(cause, errUpgradeSchema):
		category = "catalogue upgrade failed; preserve the pre-upgrade backup and investigate before retrying"
	case errors.Is(cause, errUnsafePath):
		category = "unsafe or inaccessible archive roots or paths"
	case errors.Is(cause, errOccupied):
		category = "nonempty or ambiguous archive state"
	case errors.Is(cause, errWriterBusy):
		category = "archive writer lock unavailable"
	case errors.Is(cause, errCatalogueUncertain), errors.Is(cause, errSettingsUncertain):
		category = "durable state uncertain; recovery required"
	case errors.Is(cause, errCatalogueNewer):
		category = "this database was created by a newer PodCairn version; start that version or a later one, nothing was changed"
	case errors.Is(cause, errCatalogueSkipped):
		category = "this database was created by an earlier version; start 2.0.0-beta.6 once with this archive, then this version. Nothing was changed"
	case errors.Is(cause, errCatalogueOlder):
		category = "this database was created by an earlier version whose format is no longer supported; nothing was changed"
	case errors.Is(cause, errArchiveNotFound), errors.Is(cause, errCatalogue), errors.Is(cause, errLegacyState):
		category = "archive or catalogue unavailable or invalid"
	case errors.Is(cause, errLocalSettings):
		category = "local operating preferences unavailable or invalid; preserve the store and use stopped recovery"
	case errors.Is(cause, errManagementConfig):
		category = "management configuration or listener invalid"
	}
	return category
}

func restoreRefusal(cause error) string {
	switch {
	case errors.Is(cause, errPlacedSnapshot):
		return "the config directory must hold exactly one backup folder (snapshot-…) and nothing else"
	case errors.Is(cause, errSnapshotUnfinished):
		return "downloads or repairs were unfinished when the backup was made; finish them on the original installation and make a new backup"
	case errors.Is(cause, errSnapshotMediaMismatch):
		return "the media directory differs from the backup: files are missing, changed or additional, or have a different owner or permissions"
	case errors.Is(cause, errUnsafePath):
		return "a directory or file has the wrong owner or permissions, or config and media are not separate mounts"
	case errors.Is(cause, errWriterBusy):
		return "the lock in the media directory is missing or held by a running instance"
	case errors.Is(cause, errManagementConfig):
		return "the management, permission or listener configuration does not fit"
	case errors.Is(cause, errBudget):
		return "not enough free space, or a limit was exceeded"
	case errors.Is(cause, context.Canceled):
		return "interrupted"
	}
	return "the backup folder is incomplete, renamed, damaged or from an incompatible version, or the media directory belongs to another archive"
}

// OfflineDiagnostic names a fixed category for a failed stopped command.
func OfflineDiagnostic(err error) string {
	return "offline operation failed (" + failureCategory(err) + "); preserve all partial state"
}

// StartupDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func StartupDiagnostic(err error) string {
	var failure *startupFailure
	if errors.As(err, &failure) {
		return fmt.Sprintf("PodCairn startup/shutdown failed (%s)", failure.Error())
	}
	return "PodCairn startup/shutdown failed; state preserved or held"
}

func run(cfg Config, initIfEmpty bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, cfg, err := openStartupArchive(ctx, cfg, true, initIfEmpty)
	if err != nil {
		return startupError("open bound archive and settings", err)
	}
	defer root.Close()
	budgets := cfg.budgets
	InitLogger(cfg.LogFormat)
	gate, err := managementGate(cfg)
	if err != nil {
		return startupError("management authentication", err)
	}
	tlsConfig, err := managementTLSConfig(cfg)
	if err != nil {
		return startupError("TLS configuration", err)
	}
	if err = inventoryRootClaims(ctx, root); err != nil {
		if !errors.Is(err, errDirectoryInventoryBudget) {
			return startupError("root inventory", err)
		}
		slog.Warn("root inventory incomplete", "reason", "entry-limit")
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return startupError("acquisition and repair reconciliation", err)
	}
	if err = visitCatalogueIDs(ctx, root.catalogue, func(id string) error {
		m, e := loadCatalogueMeta(ctx, root.catalogue, id)
		if e != nil {
			return e
		}
		if m.Deleting {
			return nil
		}
		return inventoryPodcastClaims(ctx, root, id)
	}); err != nil {
		return startupError("podcast inventory", err)
	}

	app := &App{budgets: budgets, Roots: root, DataDir: anchorDir(root.media), Client: newCatalogueCheckedClientWithBudgets(ctx, root.catalogue, budgets), Tmpl: loadTemplates(cfg.ManagementMode == "oidc"), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	app.backup = newSnapshotScheduler(ctx, root, catalogueSnapshotRoot, true)
	app.scheduler.verifyInterval = cfg.VerifyInterval
	app.scheduler.verifyPassBudget = verificationPassBudget{bytes: cfg.activePreferences.verifyBytes, objects: cfg.activePreferences.verifyObjects, duration: cfg.activePreferences.verifyDuration}
	if err := app.scheduler.measureFreshness(ctx); err != nil {
		return startupError("archive size", err)
	}
	app.notifications = newNotificationWorker(ctx, app)
	// The local opt-in is restart-applied; receiver eligibility is checked
	// against the current catalogue revision when admitting and dispatching.
	app.scheduler.rssHintsEnabled = cfg.activePreferences.verifyRSSHints && cfg.VerifyInterval > 0
	var srv *http.Server
	var listener net.Listener
	if gate != nil {
		app.directory = newDirectoryLookup(cfg)
		app.rss = newRSSDeliveryWithBudgets(ctx, root, cfg.PublicOrigin, budgets)
		app.rss.hint = app.scheduler.enqueueRSSHint
		app.rss.startPreparing(app.scheduler.mediaWorking.Load)
		defer app.rss.stopAndWait()
		gate.rss = app.rss
		listener, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			return startupError("management listener", errManagementConfig)
		}
		listener = &limitedListener{Listener: listener, slots: make(chan struct{}, budgets.HTTPConnections)}
		srv = &http.Server{Handler: app.readableErrors(gate.middleware(app.routes())), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: catalogueRequestWait + 10*time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: maxHeaderBytes, ErrorLog: log.New(io.Discard, "", 0), TLSConfig: tlsConfig}
	}
	var proxyDone chan struct{}
	if gate != nil && gate.proxyHost != nil {
		proxyDone = make(chan struct{})
		go func() {
			defer close(proxyDone)
			gate.proxyHost.run(ctx)
		}()
	}
	done := make(chan struct{})
	go func() { defer close(done); app.scheduler.run(cfg.PollInterval) }()
	go app.backup.run()
	go app.notifications.run()
	failed := make(chan error, 1)
	if srv != nil {
		go func() {
			if tlsConfig != nil {
				failed <- srv.ServeTLS(listener, "", "")
			} else {
				failed <- srv.Serve(listener)
			}
		}()
	}
	slog.Info("archive worker started")
	select {
	case <-ctx.Done():
	case <-root.catalogue.poisoned:
		err = errCatalogueUncertain
		slog.Error("catalogue recovery required; stopping writer")
	case err = <-failed:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	stop()
	if srv != nil {
		shutdown, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		if e := srv.Shutdown(shutdown); e != nil {
			_ = srv.Close()
			err = e
		}
		cancel()
		gate.stopAndWait()
	}
	<-done
	<-app.backup.done
	<-app.notifications.done
	if proxyDone != nil {
		<-proxyDone
	}
	slog.Info("archive worker stopped")
	if err != nil {
		return startupError("serve or shutdown", err)
	}
	return nil
}

func (app *App) routes() http.Handler {
	mux := http.NewServeMux()
	staticSub, _ := fs.Sub(staticFiles, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))
	mux.HandleFunc("GET /{$}", app.expensivePage(app.catalogueHomePage))
	mux.HandleFunc("GET /subscriptions/after/{after}", app.expensivePage(app.catalogueHomePage))
	mux.HandleFunc("POST /theme", app.handleTheme)
	mux.HandleFunc("GET /add", app.handleAddPage)
	mux.HandleFunc("POST /add/search", app.handleDirectorySearch)
	mux.HandleFunc("POST /add/preview", app.handleDirectoryPreview)
	mux.HandleFunc("POST /add/rss-preview", app.handleRSSPreview)
	mux.HandleFunc("POST /add/confirm", app.handleDirectoryConfirm)
	mux.HandleFunc("GET /labels", app.expensivePage(app.handleLabels))
	mux.HandleFunc("POST /labels", app.handleLabels)
	mux.HandleFunc("GET /podcasts/{slug}/labels", app.expensivePage(app.handleLabels))
	mux.HandleFunc("POST /podcasts/{slug}/labels", app.handleLabels)
	mux.HandleFunc("GET /bulk", app.expensivePage(app.handleBulk))
	mux.HandleFunc("POST /bulk", app.expensivePage(app.handleBulk))
	mux.HandleFunc("GET /explorer", app.expensivePage(app.handleArchiveExplorer))
	mux.HandleFunc("GET /problems", app.expensivePage(app.handleProblemOverview))
	mux.HandleFunc("GET /storage", app.expensivePage(app.handleStorageOverview))
	for _, path := range []string{"/settings", "/settings/resources", "/settings/storage"} {
		mux.HandleFunc("GET "+path, app.handleLocalSettings)
		mux.HandleFunc("POST "+path, app.handleLocalSettings)
	}
	mux.HandleFunc("GET /settings/backups", app.handleSnapshotPolicy)
	mux.HandleFunc("POST /settings/backups", app.handleSnapshotPolicy)
	mux.HandleFunc("GET /settings/notifications", app.handleNotifications)
	mux.HandleFunc("POST /settings/notifications", app.handleNotifications)
	mux.HandleFunc("GET /settings/network", app.handleTrustedNetwork)
	mux.HandleFunc("POST /settings/network", app.handleTrustedNetwork)
	mux.HandleFunc("GET /backup", app.handleSnapshotPolicy)
	mux.HandleFunc("POST /backup", app.handleSnapshotPolicy)
	mux.HandleFunc("GET /activity", app.expensivePage(app.handleActivity))
	mux.HandleFunc("GET /activity/live", app.handleActivityLive)
	mux.HandleFunc("GET /settings/distribution", app.rssManagement)
	mux.HandleFunc("POST /settings/distribution", app.rssManagement)
	mux.HandleFunc("GET /podcasts/{slug}/distribution", app.rssManagement)
	mux.HandleFunc("POST /podcasts/{slug}/distribution", app.rssManagement)
	mux.HandleFunc("POST /distribution/opml", app.expensiveExport(app.archiveOPML))
	mux.HandleFunc("GET /podcasts/{slug}", app.expensivePage(app.catalogueDetailPage))
	mux.HandleFunc("GET /podcasts/{slug}/episodes/after/{after}", app.expensivePage(app.catalogueDetailPage))
	mux.HandleFunc("GET /podcasts/{slug}/episode/{episode}", app.expensivePage(app.handleEpisodeInspection))
	mux.HandleFunc("GET /podcasts/{slug}/cover.jpg", app.handleServeCover)
	mux.HandleFunc("GET /jobs/{id}", app.handleJob)
	mux.HandleFunc("GET /podcasts/{slug}/repair/{episode}", app.handleRepairPage)
	mux.HandleFunc("GET /podcasts/{slug}/requalify/{episode}", app.handleRequalify)
	mux.HandleFunc("POST /podcasts/{slug}/requalify/{episode}", app.handleRequalify)
	mux.HandleFunc("POST /podcasts/{slug}/repair/{episode}/{action}", app.handleRepairAction)
	mux.HandleFunc("POST /jobs/{id}/cancel", app.handleCancelVerify)
	mux.HandleFunc("GET /healthz", app.handleHealthz)
	mux.HandleFunc("GET /livez", app.handleLivez)
	mux.HandleFunc("GET /readyz", app.handleReadyz)
	mux.HandleFunc("GET /status.json", app.handleOperationalStatus)
	mux.HandleFunc("POST /podcasts", app.handleAddPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/refresh", app.handleRefreshPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/verify", app.handleVerifyPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/pause", app.handlePausePodcast)
	mux.HandleFunc("POST /podcasts/{slug}/problems", app.handleKnownProblem)
	mux.HandleFunc("GET /podcasts/{slug}/leaving", app.expensivePage(app.handleLeaving))
	mux.HandleFunc("POST /podcasts/{slug}/leaving", app.handleLeavingCheck)
	mux.HandleFunc("POST /podcasts/{slug}/stop", app.handleStop)
	mux.HandleFunc("POST /podcasts/{slug}/resume", app.handleResumePodcast)
	mux.HandleFunc("POST /podcasts/{slug}/plain-http", app.handlePlainHTTP)
	mux.HandleFunc("POST /podcasts/{slug}/feed-login", app.handleFeedLogin)
	mux.HandleFunc("POST /podcasts/{slug}/poll-interval", app.handlePollInterval)
	mux.HandleFunc("POST /podcasts/{slug}/other-versions", app.handleExtraAudio)
	mux.HandleFunc("POST /podcasts/{slug}/audio-format", app.handleAudioFormat)
	mux.HandleFunc("POST /podcasts/{slug}/audio-changes", app.handleAudioChanges)
	mux.HandleFunc("POST /podcasts/{slug}/recordings/remove", app.handleRemoveRecording)
	mux.HandleFunc("POST /podcasts/{slug}/unsubscribe", app.handleUnsubscribe)
	mux.HandleFunc("POST /podcasts/{slug}/resubscribe", app.handleResubscribe)
	mux.HandleFunc("POST /podcasts/{slug}/remove-empty", app.handleRemoveEmpty)
	mux.HandleFunc("POST /podcasts/{slug}/delete", app.handleDeleteSubscription)
	mux.HandleFunc("GET /podcasts/{slug}/filters", app.expensivePage(app.handleFilterPreview))
	mux.HandleFunc("POST /podcasts/{slug}/filters", app.expensivePage(app.handleFilterPreview))
	mux.HandleFunc("POST /podcasts/{slug}/filters/apply", app.handleApplyFilterPreview)
	mux.HandleFunc("POST /podcasts/{slug}/download-after", app.handleSetDownloadAfter)
	mux.HandleFunc("POST /podcasts/{slug}/skip", app.handleAddSkipPattern)
	mux.HandleFunc("POST /podcasts/{slug}/skip/delete", app.handleDeleteSkipPattern)
	mux.HandleFunc("POST /podcasts/{slug}/source", app.handleSource)
	mux.HandleFunc("POST /podcasts/{slug}/reconciliation-resources", app.handleReconciliationResources)
	mux.HandleFunc("POST /podcasts/{slug}/reconciliation", app.handleReconciliationPreview)
	mux.HandleFunc("GET /podcasts/{slug}/reconciliation/{preview}", app.handleReconciliationView)
	mux.HandleFunc("POST /podcasts/{slug}/reconciliation/{preview}", app.handleReconciliationConfirm)
	mux.HandleFunc("POST /opml/import", app.handleOPMLImport)
	mux.HandleFunc("POST /opml/export", app.expensiveExport(app.handleOPMLExport))
	return mux
}
