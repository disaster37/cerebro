package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v3"

	"cerebro/internal/auth"
	"cerebro/internal/config"
	"cerebro/internal/domain"
	"cerebro/internal/handler"
	"cerebro/internal/repository"
	elastic "cerebro/internal/repository/elastic"
	"cerebro/internal/server"
	"cerebro/internal/service"
)

// ExitCodeRestartRequired is EX_TEMPFAIL: the process must be restarted to
// apply restart-required config changes (basePath, data.path, auth.type). It is
// non-zero so supervisor policies such as restart:on-failure also restart.
const ExitCodeRestartRequired = 75

// errRestartRequired marks a run that must be restarted to apply a reloaded
// restart-required field. It carries no field values (the names are logged by
// the signal waiter before shutdown).
var errRestartRequired = errors.New("restart-required configuration change detected; exiting so the supervisor restarts the process")

// exitProcess is os.Exit, replaceable in tests.
var exitProcess = os.Exit

func main() {
	if err := newApp().Run(context.Background(), os.Args); err != nil {
		exitOnError(err)
	}
}

// newApp builds the CLI application (extracted so tests can inspect the flag set).
func newApp() *cli.Command {
	return &cli.Command{
		Name:  "cerebro",
		Usage: "Elasticsearch admin web tool",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Aliases: []string{"c"},
				Value:   "conf/application.yaml",
				Usage:   "Path to configuration file",
			},
			&cli.IntFlag{
				Name:    "port",
				Aliases: []string{"p"},
				Value:   9000,
				Usage:   "HTTP port to listen on",
				Sources: cli.EnvVars("CEREBRO_PORT"),
			},
			&cli.BoolFlag{
				Name:    "config-watch",
				Value:   true,
				Usage:   "Watch configuration file for changes and hot-reload reloadable settings (hosts, es.gzip, rest.history.size, secret/auth.settings when file-delivered)",
				Sources: cli.EnvVars("CEREBRO_CONFIG_WATCH"),
			},
			&cli.BoolFlag{
				Name:    "restart-on-config-change",
				Value:   true,
				Usage:   "Exit with code 75 (after graceful shutdown) when a config reload changes a restart-required field (basePath, data.path, auth.type), so the container supervisor restarts the process with the new config; set false to only log and expose restartPending",
				Sources: cli.EnvVars("CEREBRO_RESTART_ON_CONFIG_CHANGE"),
			},
			&cli.DurationFlag{
				Name:    "config-watch-interval",
				Value:   config.DefaultPollInterval,
				Usage:   "Polling fallback interval for configuration file changes (0 disables polling)",
				Sources: cli.EnvVars("CEREBRO_CONFIG_WATCH_INTERVAL"),
			},
		},
		Action: run,
	}
}

// exitOnError is main's error branch: it prints the error and exits with the
// code its kind maps to. exitProcess is faked in tests, so a test can assert
// the code without terminating the test binary.
func exitOnError(err error) {
	fmt.Fprintln(os.Stderr, err)
	exitProcess(exitCodeForErr(err))
}

// exitCodeForErr maps a run error onto the process exit code: the restart
// sentinel must be distinguishable from a real startup error.
func exitCodeForErr(err error) int {
	if errors.Is(err, errRestartRequired) {
		return ExitCodeRestartRequired
	}
	return 1
}

func run(ctx context.Context, c *cli.Command) error {
	pollInterval := c.Duration("config-watch-interval")
	if pollInterval < 0 {
		return fmt.Errorf("--config-watch-interval must be >= 0 (got %s)", pollInterval)
	}

	log := logrus.New()
	log.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})

	restartOnChange := c.Bool("restart-on-config-change")

	var esClientAtomic atomic.Pointer[elastic.MultiClient]
	// restartCh carries the names of restart-required fields that changed. It is
	// buffered (cap 1) because onReload also runs inside the signal waiter's own
	// goroutine on SIGHUP, so a blocking send would deadlock.
	restartCh := make(chan []string, 1)
	// reload holds the reload policy for components that cannot read the
	// Manager providers directly; its auth service is assigned after startup.
	reload := &reloadHandler{
		client: func() flavorCacheClearer {
			if client := esClientAtomic.Load(); client != nil {
				return client
			}
			return nil
		},
		log:             log,
		restartOnChange: restartOnChange,
		requestRestart:  restartCh,
	}

	mgr, err := config.NewManager(
		c.String("config"),
		config.WithLogger(log),
		config.WithPollInterval(pollInterval),
		config.WithOnReload(reload.onReload),
	)
	if err != nil {
		return err
	}
	defer func() { _ = mgr.Close() }()

	snap := mgr.Snapshot()
	cfg := snap.Config

	// repository: optional REST history (nil interface when data.path unset).
	// Assign only inside the branch so a nil concrete pointer is never stuffed
	// into the interface (which would make it non-nil and break the
	// s.history == nil guard in RestService).
	var historyRepo domain.RestHistoryRepository
	if cfg.DataPath != "" {
		r, err := repository.NewSQLiteHistoryRepository(cfg.DataPath)
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		historyRepo = r
	}

	authSvc, err := auth.NewAuthService(cfg.Auth)
	if err != nil {
		return err
	}
	if cfg.Auth.Type != "" {
		// Fail fast on a misconfigured signing secret: with an empty secret
		// securecookie cannot encode sessions, so nobody could ever log in.
		if cfg.Secret == "" {
			return fmt.Errorf("auth is enabled (auth.type=%q) but secret is empty: set a secret to sign session cookies", cfg.Auth.Type)
		}
		if cfg.Secret == config.DefaultSecret {
			log.Warn("auth is enabled and secret is the sample value shipped in conf/application.yaml: " +
				"set a unique secret, or session cookies can be forged by anyone who knows the default")
		}
	}

	// es.gzip is read per request from the live configuration.
	esClient, err := elastic.NewMultiClient(mgr.ESGzip)
	if err != nil {
		return err
	}
	esClientAtomic.Store(esClient)

	// Services, wired inside-out. esClient is passed for every narrow
	// capability interface since *elastic.MultiClient implements the full
	// domain.ElasticClient.
	dynAuth := auth.NewDynamicAuthService(authSvc)
	reload.auth = dynAuth

	h := &handler.Handlers{
		Auth:   dynAuth,
		Hosts:  mgr,
		Secret: mgr,
		Config: mgr,
		Log:    log,

		Connect:         service.NewConnectService(esClient),
		Overview:        service.NewOverviewService(esClient, esClient, esClient, esClient, esClient),
		Nodes:           service.NewNodesService(esClient, esClient),
		Navbar:          service.NewNavbarService(esClient),
		Rest:            service.NewRestService(esClient, esClient, esClient, esClient, historyRepo, mgr.RestHistorySize),
		Aliases:         service.NewAliasesService(esClient),
		Analysis:        service.NewAnalysisService(esClient, esClient),
		Cat:             service.NewCatService(esClient),
		ClusterChanges:  service.NewClusterChangesService(esClient),
		ClusterSettings: service.NewClusterSettingsService(esClient),
		Commons:         service.NewCommonsService(esClient, esClient),
		CreateIndex:     service.NewCreateIndexService(esClient),
		IndexSettings:   service.NewIndexSettingsService(esClient),
		Repositories:    service.NewRepositoriesService(esClient),
		Snapshots:       service.NewSnapshotsService(esClient, esClient),
		Templates:       service.NewTemplatesService(esClient),
		Policies:        service.NewPoliciesService(esClient, esClient),
		DataStreams:     service.NewDataStreamsService(esClient, esClient),
	}

	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	if c.Bool("config-watch") {
		go mgr.Watch(watchCtx, log)
	}

	srv := server.NewServer(c.Int("port"), cfg, h)
	srv.SetCustomSignalWaiter(makeSignalWaiter(mgr, log, watchCancel, restartCh))
	srv.Spin()

	// Spin returns after the graceful shutdown drained in-flight requests (nil
	// from the waiter), or after Hertz closed the engine on a server error.
	// Deferred closes (watchCancel, mgr.Close, historyRepo.Close) run when run
	// returns, before main exits, so nothing leaks.
	if restartOnChange {
		if snap := mgr.Snapshot(); snap != nil && len(snap.RestartPending) > 0 {
			return errRestartRequired
		}
	}
	return nil
}

// reloadHandler is the OnReload policy for state that cannot be read from the
// Manager providers on demand: the ES flavor cache and the auth service
// implementation.
type reloadHandler struct {
	client func() flavorCacheClearer
	auth   *auth.DynamicAuthService
	log    logrus.FieldLogger
	// restartOnChange enables the exit-75 policy; requestRestart is a buffered
	// (cap 1) channel drained by the signal waiter. The send must be
	// non-blocking: onReload also runs inside the SIGHUP path, which is the
	// waiter's own goroutine (a blocking send would deadlock).
	restartOnChange bool
	requestRestart  chan<- []string
}

// flavorCacheClearer is the narrow client capability the reload policy needs
// (satisfied by *elastic.MultiClient).
type flavorCacheClearer interface {
	ClearFlavorCache()
}

func (r *reloadHandler) onReload(prev, next *config.Snapshot) {
	// Single choke point for the restart policy: whichever branch below applies
	// the reload, the request is issued once, last.
	defer r.requestRestartIfPending(next)

	if !config.DiffHosts(prev.Hosts, next.Hosts).IsEmpty() {
		if client := r.client(); client != nil {
			client.ClearFlavorCache()
		}
	}
	// auth.type is restart-required; only settings changes are applied live.
	// Invalid new settings keep the previous service.
	if r.auth == nil || prev.Config.Auth.Type != next.Config.Auth.Type ||
		prev.Config.Auth.Settings == next.Config.Auth.Settings {
		return
	}
	svc, err := auth.NewAuthService(next.Config.Auth)
	if err != nil {
		r.log.WithError(err).Error("reloaded auth.settings invalid; keeping previous auth service")
		return
	}
	r.auth.Swap(svc)
	r.log.Info("auth.settings applied from reloaded configuration")
}

// requestRestartIfPending asks the signal waiter to shut down gracefully when
// the applied reload contains restart-required fields. The send is
// non-blocking and carries field names only, never values.
func (r *reloadHandler) requestRestartIfPending(next *config.Snapshot) {
	if !r.restartOnChange || r.requestRestart == nil || len(next.RestartPending) == 0 {
		return
	}
	select {
	case r.requestRestart <- next.RestartPending:
	default:
	}
}

func makeSignalWaiter(mgr *config.Manager, log *logrus.Logger, stopWatch context.CancelFunc, restartCh <-chan []string) func(chan error) error {
	return waitForSignals(mgr, log, stopWatch, restartCh, nil)
}

// waitForSignals installs Hertz's custom signal waiter. Unlike Hertz's default
// waiter, SIGHUP reloads the configuration instead of shutting the server
// down. When ready is non-nil it is closed once signal notification is
// installed (used by tests to avoid racing the first signal). A value on
// restartCh means a reload applied a restart-required change: the waiter then
// returns nil so Hertz shuts down gracefully.
func waitForSignals(mgr *config.Manager, log *logrus.Logger, stopWatch context.CancelFunc, restartCh <-chan []string, ready chan<- struct{}) func(chan error) error {
	return func(errCh chan error) error {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(signals)
		if ready != nil {
			close(ready)
		}

		for {
			select {
			case sig := <-signals:
				if sig == syscall.SIGHUP {
					log.Info("SIGHUP received: triggering configuration reload")
					if changed, err := mgr.Reload(); err == nil && !changed {
						log.Info("SIGHUP reload complete: configuration unchanged")
					}
					continue
				}
				log.WithField("signal", sig.String()).Info("shutdown signal received")
				stopWatch()
				return nil
			case fields := <-restartCh:
				// Field names only — never values.
				log.WithField("fields", fields).Warn("restart-required configuration change detected; shutting down gracefully so the supervisor restarts the process (exit code 75)")
				stopWatch()
				// nil => Hertz Spin runs a graceful Shutdown bound by ExitWaitTimeout.
				return nil
			case err := <-errCh:
				stopWatch()
				return err
			}
		}
	}
}
