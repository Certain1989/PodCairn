package podcairn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"errors"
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

// servePhase is everything after a complete start.
const servePhase = "running or stopping"

func startupError(phase string, cause error) error {
	return &startupFailure{phase: phase, category: failureCategory(cause), cause: cause}
}

func uncertainSave(e error) bool {
	return errors.Is(e, errCatalogueUncertain) || errors.Is(e, errSettingsUncertain)
}

func failureCategory(cause error) string {
	category := "something unexpected happened"
	var moved *movedArchiveError
	var begun *newArchiveError
	switch {
	case errors.As(cause, &begun) && uncertainSave(cause):
		category = "it is not certain that the new archive is set up completely. Check the disk, then start PodCairn. If it can’t open the archive, start again with new, empty folders, because the present ones can hold some of its files already"
	case errors.As(cause, &begun):
		category = "the new archive was not set up completely"
		if errors.Is(begun.cause, errBudget) {
			category += ": not enough free space, or a limit was exceeded"
		}
		category += ". Check the free space, the owner and the permissions of both folders, then start again with new, empty folders, because the present ones can hold some of its files already"
	case errors.Is(cause, errRestoreUnsynced):
		category = "the backup is restored completely, but the disk did not confirm the last step. Check the disk, then start again"
	case errors.As(cause, &moved):
		category = "moving the archive here from the backup folder in the config directory was refused: " + restoreRefusal(moved.cause) + ". Correct this and start again. If the config directory now holds more than the backup folder, leave it as it is and copy the backup folder into a new, empty config directory for that"
	case errors.Is(cause, errSnapshotMediaMismatch), errors.Is(cause, errCatalogueSnapshot):
		category = restoreRefusal(cause)
	case errors.Is(cause, errUpgradeBackup):
		category = "the backup before the database upgrade could not be written. Check the free space and the permissions of config/backups, and keep the backups that are there"
	case errors.Is(cause, errUpgradeHeld):
		category = "downloads, repairs or deletions are unfinished. Start the previous version, let them finish, then upgrade"
	case errors.Is(cause, errUpgradeSchema):
		category = "the database upgrade failed. Keep the backup made before it and see the recovery guide before you try again"
	case uncertainSave(cause):
		category = "it is not certain that the last change was saved; see the recovery guide"
	case errors.Is(cause, errUnfinishedStart):
		category = "a restore, or a recovery of the settings, was not finished here; see the recovery guide"
	case errors.Is(cause, context.Canceled):
		category = "it was interrupted"
	case errors.Is(cause, errBudget):
		category = "not enough free space, or a limit was exceeded"
	case errors.Is(cause, errFilesystem):
		category = "the config, media or backup folder is on a file system that is not supported. Use a local disk with ext4, XFS, Btrfs or ZFS; the log names the reason"
	case errors.Is(cause, errSeparateVolume):
		category = "a folder inside the media folder is a volume of its own; the log names it"
	case errors.Is(cause, errUnsafePath):
		category = "a folder or file of the archive can’t be used, or has the wrong owner or permissions"
	case errors.Is(cause, errOccupied):
		category = "the folder is not empty, or it is unclear which archive it belongs to"
	case errors.Is(cause, errWriterBusy):
		category = "another PodCairn is using this archive, or its lock file is missing"
	case errors.Is(cause, errCatalogueNewer):
		category = "this database was created by a newer PodCairn version; start that version or a later one, nothing was changed"
	case errors.Is(cause, errCatalogueSkipped):
		category = "this database was created by an earlier version; start 2.0.0-beta.6 once with this archive, then this version. Nothing was changed"
	case errors.Is(cause, errCatalogueOlder):
		category = "this database was created by an earlier version whose format is no longer supported; nothing was changed"
	case errors.Is(cause, errArchiveNotFound), errors.Is(cause, errCatalogue), errors.Is(cause, errLegacyState):
		category = "there is no archive here, or its database or the backup is missing, damaged or can’t be read or written"
	case errors.Is(cause, errSettingsVersion):
		category = "the saved settings are from another PodCairn version that this one can’t read; start that version, nothing was changed"
	case errors.Is(cause, errLocalSettings):
		category = "the saved settings can’t be read; see the recovery guide"
	case errors.Is(cause, errManagementConfig):
		category = "the address, sign-in or certificate settings are not valid, or the port is in use"
	}
	return category
}

func restoreRefusal(cause error) string {
	switch {
	case uncertainSave(cause):
		return "it is not certain that the last change was saved; check the disk"
	case errors.Is(cause, errUnfinishedStart):
		return "a restore, or a recovery of the settings, was not finished here"
	case errors.Is(cause, errPlacedSnapshot):
		return "the config directory must hold exactly one backup folder (snapshot-…) and nothing else"
	case errors.Is(cause, errSnapshotMediaMissing):
		return "archived files are missing or changed. If the media directory was not copied completely, copy it again. Otherwise run restore-catalogue with --accept-missing"
	case errors.Is(cause, errSnapshotMediaMismatch):
		return "the media directory differs from the backup: a folder is missing, or files have another owner, other permissions, a second name or another type"
	case errors.Is(cause, errFilesystem):
		return "the config, media or backup directory is on a file system that is not supported. Use a local disk with ext4, XFS, Btrfs or ZFS; the log names the reason"
	case errors.Is(cause, errSeparateVolume):
		return "a folder inside the media directory is a volume of its own; the log names it"
	case errors.Is(cause, errUnsafePath):
		return "a directory or file has the wrong owner or permissions, or config and media are not separate mounts"
	case errors.Is(cause, errWriterBusy):
		return "another PodCairn is using the config or media directory, or a lock file there is missing or can’t be created"
	case errors.Is(cause, errSettingsVersion):
		return "the settings in the backup are from another PodCairn version that this one can’t read"
	case errors.Is(cause, errCatalogueNewer):
		return "the backup was made by a newer PodCairn version; use that version or a later one"
	case errors.Is(cause, errCatalogueSkipped):
		return "the backup was made by an earlier PodCairn version; move it with 2.0.0-beta.6 first, then start this version"
	case errors.Is(cause, errCatalogueOlder):
		return "the backup was made by an earlier PodCairn version whose format this one can’t restore"
	case errors.Is(cause, errUpgradeHeld), errors.Is(cause, errUpgradeSchema), errors.Is(cause, errUpgradeBackup):
		return "the database of the backup could not be upgraded to this version"
	case errors.Is(cause, errManagementConfig):
		return "the settings for sign-in, permissions or the address do not fit"
	case errors.Is(cause, errBudget):
		return "not enough free space, or a limit was exceeded"
	case errors.Is(cause, context.Canceled):
		return "interrupted"
	}
	return "the backup folder is incomplete, renamed, damaged or from an incompatible version, or the media directory belongs to another archive, or a file could not be read or written"
}

// OfflineDiagnostic names a fixed category for a failed stopped command.
func OfflineDiagnostic(err error) string {
	if errors.Is(err, errRestoreUnsynced) {
		return "The restore is complete, but the disk did not confirm its last step. Check the disk. If PodCairn does not start because of an unfinished restore, repeat it into empty folders."
	}
	return "The command did not finish: " + failureCategory(err) + ". Leave the files as they are."
}

// StartupDiagnostic is safe for a CLI diagnostic, even for an unknown error.
func StartupDiagnostic(err error) string {
	var failure *startupFailure
	if errors.As(err, &failure) {
		if failure.phase == servePhase {
			return "PodCairn stopped with a fault: " + failure.category + "."
		}
		return "PodCairn could not start. While " + failure.phase + ": " + failure.category + "."
	}
	return "PodCairn could not start. The log may name the reason."
}

// interruptedStart names the reason if the start was stopped. What it was doing
// then failed only because of that. What may be left behind is still named.
func interruptedStart(ctx context.Context, e error) error {
	var failure *startupFailure
	var begun *newArchiveError
	var moved *movedArchiveError
	switch {
	case ctx.Err() == nil, !errors.As(e, &failure), failure.phase == servePhase, errors.As(e, &begun):
		return e
	case errors.Is(e, errRestoreUnsynced), uncertainSave(e):
		return e
	case errors.As(e, &moved):
		return startupError(failure.phase, &movedArchiveError{context.Canceled})
	}
	return startupError(failure.phase, context.Canceled)
}

// closeArchive also reports a save that work under way at the end left uncertain.
func closeArchive(root *archiveRoots, result *error) {
	c := root.catalogue
	_ = root.Close()
	if c.recoveryRequired() && !uncertainSave(*result) {
		phase := servePhase
		var failure *startupFailure
		if errors.As(*result, &failure) {
			phase = failure.phase
		}
		*result = startupError(phase, errCatalogueUncertain)
	}
}

func run(cfg Config, initIfEmpty bool) (result error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer func() { result = interruptedStart(ctx, result) }()
	root, cfg, err := openStartupArchive(ctx, cfg, true, initIfEmpty)
	if err != nil {
		return startupError("opening the archive and its settings", err)
	}
	defer closeArchive(root, &result)
	budgets := cfg.budgets
	InitLogger(cfg.LogFormat)
	gate, err := managementGate(cfg)
	if err != nil {
		return startupError("reading the sign-in settings", err)
	}
	tlsConfig, err := managementTLSConfig(cfg)
	if err != nil {
		return startupError("reading the certificate", err)
	}
	if err = inventoryRootClaims(ctx, root); err != nil {
		if !passingInventory(err) {
			return startupError("listing the media folder", err)
		}
		slog.Warn("the media folder could not be listed completely", "reason", failureReason(err))
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return startupError("cleaning up interrupted work", err)
	}
	if err = root.results.endUnread(ctx, root.catalogue); err != nil {
		return startupError("reading the results of file checks", err)
	}
	if err = visitCatalogueIDs(ctx, root.catalogue, func(id string) error {
		m, e := loadCatalogueMeta(ctx, root.catalogue, id)
		if e != nil {
			return e
		}
		if m.Deleting {
			return nil
		}
		if e = inventoryPodcastClaims(ctx, root, id); passingInventory(e) {
			slog.Warn("a podcast folder could not be listed completely", "reason", failureReason(e), "podcast", publicID(id))
			return nil // its next check lists it again before anything else
		}
		return e
	}); err != nil {
		return startupError("listing the podcast folders", err)
	}

	app := &App{budgets: budgets, Roots: root, DataDir: anchorDir(root.media), Client: newCatalogueCheckedClientWithBudgets(ctx, root.catalogue, budgets), Tmpl: loadTemplates(cfg.ManagementMode == "oidc"), Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	app.backup = newSnapshotScheduler(ctx, root, catalogueSnapshotRoot, true)
	app.scheduler.verifyInterval = cfg.VerifyInterval
	app.scheduler.verifyPassBudget = verificationPassBudget{bytes: cfg.activePreferences.verifyBytes, objects: cfg.activePreferences.verifyObjects, duration: cfg.activePreferences.verifyDuration}
	if err := app.scheduler.measureFreshness(ctx); err != nil {
		return startupError("measuring the archive", err)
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
			return startupError("opening the address for the browser", errManagementConfig)
		}
		listener = &limitedListener{Listener: listener, slots: make(chan struct{}, budgets.HTTPConnections)}
		srv = &http.Server{Handler: containRequests(app.readableErrors(gate.middleware(app.routes()))), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: catalogueRequestWait + 10*time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: maxHeaderBytes, ErrorLog: log.New(io.Discard, "", 0), TLSConfig: tlsConfig}
	}
	var proxyDone chan struct{}
	if gate != nil && gate.proxyHost != nil {
		proxyDone = make(chan struct{})
		go func() {
			defer close(proxyDone)
			defer root.catalogue.stopOnFault("proxy address")
			gate.proxyHost.run(ctx)
		}()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer root.catalogue.stopOnFault("scheduler")
		app.scheduler.run(cfg.PollInterval)
	}()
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
	slog.Info("PodCairn started")
	select {
	case <-ctx.Done():
	case <-root.catalogue.poisoned:
		err = errCatalogueUncertain
		slog.Error("it is not certain that the last change was saved; PodCairn stops")
	case err = <-failed:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	}
	stop()
	root.catalogue.stop()
	if srv != nil {
		shutdown, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		if srv.Shutdown(shutdown) != nil {
			_ = srv.Close() // what still ran is ended; that is no fault of its own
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
	slog.Info("PodCairn stopped")
	if err != nil {
		return startupError(servePhase, err)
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
