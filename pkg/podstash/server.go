package podstash

import (
	"context"
	"crypto/tls"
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
// archive before starting the ordinary writer. Existing settings still win.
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
	if err != nil {
		return nil, errManagementConfig
	}
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}, nil
}

func run(cfg Config, initIfEmpty bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, cfg, err := openStartupArchive(ctx, cfg, true, initIfEmpty)
	if err != nil {
		return err
	}
	defer root.Close()
	InitLogger(cfg.LogFormat)
	gate, err := managementGate(cfg)
	if err != nil {
		return err
	}
	tlsConfig, err := managementTLSConfig(cfg)
	if err != nil {
		return err
	}
	if err = inventoryRootClaims(ctx, root); err != nil {
		return err
	}
	if err = recoverAcquisitions(ctx, root); err != nil {
		return err
	}
	ids, err := catalogueIDs(ctx, root.catalogue)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err = inventoryPodcastClaims(ctx, root, id); err != nil {
			return err
		}
	}
	app := &App{Roots: root, DataDir: anchorDir(root.media), Client: newCheckedClient(ctx), Tmpl: loadTemplates(), DownloadWorkers: cfg.DownloadWorkers, Heartbeat: NewPollHeartbeat(), coverSlots: make(chan struct{}, 2)}
	app.scheduler = newScheduler(ctx, app)
	app.scheduler.verifyInterval = cfg.VerifyInterval
	var srv *http.Server
	var listener net.Listener
	if gate != nil {
		listener, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			return errManagementConfig
		}
		listener = &limitedListener{Listener: listener, slots: make(chan struct{}, 64)}
		srv = &http.Server{Handler: gate.middleware(app.routes()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: maxHeaderBytes, ErrorLog: log.New(io.Discard, "", 0), TLSConfig: tlsConfig}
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
	if proxyDone != nil {
		<-proxyDone
	}
	slog.Info("archive worker stopped")
	return err
}

func (app *App) routes() http.Handler {
	mux := http.NewServeMux()
	staticSub, _ := fs.Sub(staticFiles, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))
	mux.HandleFunc("GET /{$}", app.expensivePage(app.handleHome))
	mux.HandleFunc("GET /add", app.handleAddPage)
	mux.HandleFunc("GET /podcasts/{slug}", app.expensivePage(app.handlePodcast))
	mux.HandleFunc("GET /podcasts/{slug}/episodes/after/{after}", app.expensivePage(app.catalogueDetailPage))
	mux.HandleFunc("GET /podcasts/{slug}/cover.jpg", app.handleServeCover)
	mux.HandleFunc("GET /jobs/{id}", app.handleJob)
	mux.HandleFunc("GET /podcasts/{slug}/repair/{episode}", app.handleRepairPage)
	mux.HandleFunc("POST /podcasts/{slug}/repair/{episode}/{action}", app.handleRepairAction)
	mux.HandleFunc("POST /jobs/{id}/cancel", app.handleCancelVerify)
	mux.HandleFunc("GET /healthz", app.handleHealthz)
	mux.HandleFunc("POST /podcasts", app.handleAddPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/refresh", app.handleRefreshPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/verify", app.handleVerifyPodcast)
	mux.HandleFunc("POST /podcasts/{slug}/pause", app.handlePausePodcast)
	mux.HandleFunc("POST /podcasts/{slug}/download-after", app.handleSetDownloadAfter)
	mux.HandleFunc("POST /podcasts/{slug}/skip", app.handleAddSkipPattern)
	mux.HandleFunc("POST /podcasts/{slug}/skip/delete", app.handleDeleteSkipPattern)
	mux.HandleFunc("POST /podcasts/{slug}/source", app.handleSource)
	mux.HandleFunc("POST /opml/import", app.handleOPMLImport)
	mux.HandleFunc("POST /opml/export", app.expensivePage(app.handleOPMLExport))
	return mux
}
