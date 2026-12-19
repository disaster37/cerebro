package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v3"

	"cerebro/internal/auth"
	"cerebro/internal/config"
)

func TestSignalWaiterSIGHUPReloadsWithoutStopping(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	initial := "hosts:\n  - host: \"http://es1:9200\"\n    name: es1\n"
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	log := logrus.New()
	log.SetOutput(os.Stderr)

	mgr, err := config.NewManager(path, config.WithLogger(log), config.WithFSNotify(false), config.WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ready := make(chan struct{})
	result := make(chan error, 1)
	waiter := waitForSignals(mgr, log, func() {}, nil, ready)
	go func() {
		result <- waiter(make(chan error))
	}()

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("signal waiter did not become ready")
	}

	updated := "hosts:\n  - host: \"http://es1:9200\"\n    name: es1\n  - host: \"http://es2:9200\"\n    name: es2\n"
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatalf("update config: %v", err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(mgr.GetHostNames()) != 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := mgr.GetHostNames(); len(got) != 2 {
		t.Fatalf("hosts after SIGHUP = %#v, want 2", got)
	}

	select {
	case err := <-result:
		t.Fatalf("signal waiter returned after SIGHUP: %v", err)
	default:
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("signal waiter returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("signal waiter did not return after SIGTERM")
	}
}

// fakeClearer counts flavor-cache clear calls from the reload policy.
type fakeClearer struct{ clears int }

func (f *fakeClearer) ClearFlavorCache() { f.clears++ }

func reloadSnapshot(t *testing.T, authType string, settings config.AuthSettings, hosts ...string) *config.Snapshot {
	t.Helper()
	hostsCfg := make([]config.HostConfig, 0, len(hosts))
	for i, h := range hosts {
		hostsCfg = append(hostsCfg, config.HostConfig{Host: h, Name: fmt.Sprintf("es%d", i+1)})
	}
	registry, err := config.NewHosts(hostsCfg)
	if err != nil {
		t.Fatalf("NewHosts: %v", err)
	}
	return &config.Snapshot{
		Config: &config.Config{
			Auth: config.AuthConfig{Type: authType, Settings: settings},
		},
		Hosts: registry,
	}
}

func TestReloadHandlerPolicy(t *testing.T) {
	basic := config.AuthSettings{Username: "u", Password: "p"}
	rotated := config.AuthSettings{Username: "u", Password: "p2"}

	newHandler := func(t *testing.T) (*reloadHandler, *fakeClearer, *auth.DynamicAuthService) {
		t.Helper()
		svc, err := auth.NewAuthService(config.AuthConfig{Type: "basic", Settings: basic})
		if err != nil {
			t.Fatalf("NewAuthService: %v", err)
		}
		dyn := auth.NewDynamicAuthService(svc)
		clearer := &fakeClearer{}
		log := logrus.New()
		log.SetOutput(io.Discard)
		return &reloadHandler{client: func() flavorCacheClearer { return clearer }, auth: dyn, log: log}, clearer, dyn
	}

	t.Run("hosts change clears the flavor cache only", func(t *testing.T) {
		h, clearer, dyn := newHandler(t)
		prev := reloadSnapshot(t, "basic", basic, "http://es1:9200")
		next := reloadSnapshot(t, "basic", basic, "http://es1:9200", "http://es2:9200")
		h.onReload(prev, next)
		if clearer.clears != 1 {
			t.Errorf("clears = %d, want 1", clearer.clears)
		}
		if _, ok := dyn.Auth("u", "p"); !ok {
			t.Error("auth service must be unchanged when only hosts changed")
		}
	})

	t.Run("non-host change leaves the flavor cache alone", func(t *testing.T) {
		h, clearer, _ := newHandler(t)
		prev := reloadSnapshot(t, "basic", basic, "http://es1:9200")
		next := reloadSnapshot(t, "basic", basic, "http://es1:9200")
		h.onReload(prev, next)
		if clearer.clears != 0 {
			t.Errorf("clears = %d, want 0", clearer.clears)
		}
	})

	t.Run("auth settings change swaps the service", func(t *testing.T) {
		h, _, dyn := newHandler(t)
		prev := reloadSnapshot(t, "basic", basic)
		next := reloadSnapshot(t, "basic", rotated)
		h.onReload(prev, next)
		if _, ok := dyn.Auth("u", "p2"); !ok {
			t.Error("auth service not swapped to the reloaded settings")
		}
		if _, ok := dyn.Auth("u", "p"); ok {
			t.Error("previous password still accepted after the swap")
		}
	})

	t.Run("auth type change keeps the service", func(t *testing.T) {
		h, _, dyn := newHandler(t)
		prev := reloadSnapshot(t, "basic", basic)
		next := reloadSnapshot(t, "ldap", rotated)
		h.onReload(prev, next)
		if _, ok := dyn.Auth("u", "p"); !ok {
			t.Error("auth service must keep running when auth.type changes (restart-required)")
		}
	})

	t.Run("invalid settings keep the previous service", func(t *testing.T) {
		h, _, dyn := newHandler(t)
		// Same auth.type (ldap) but the reload dropped the URL: NewAuthService
		// fails, so the previously running service must survive.
		prev := reloadSnapshot(t, "ldap", config.AuthSettings{URL: "ldap://directory:389"})
		next := reloadSnapshot(t, "ldap", config.AuthSettings{})
		h.onReload(prev, next)
		if _, ok := dyn.Auth("u", "p"); !ok {
			t.Error("auth service must be kept when the reloaded settings are invalid")
		}
	})
}

// restartPolicyHandler builds a reloadHandler whose restart policy is under
// test. Callers pass a channel they can read; callers also pass cap 1 so the
// buffered, non-blocking send is exercised exactly as in run().
func restartPolicyHandler(restartOnChange bool, restartCh chan []string) *reloadHandler {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return &reloadHandler{
		client:          func() flavorCacheClearer { return nil },
		log:             log,
		restartOnChange: restartOnChange,
		requestRestart:  restartCh,
	}
}

func TestReloadHandlerRestartRequests(t *testing.T) {
	base := config.AuthSettings{Username: "u", Password: "p"}

	cases := []struct {
		name            string
		restartOnChange bool
		pending         []string
		want            []string
	}{
		{"restart-required change requests a restart", true, []string{"auth.type"}, []string{"auth.type"}},
		{"multiple restart-required fields all reported", true, []string{"basePath", "data.path"}, []string{"basePath", "data.path"}},
		{"policy disabled keeps the process up", false, []string{"auth.type"}, nil},
		{"reloadable-only change never restarts", true, nil, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan []string, 1)
			h := restartPolicyHandler(tc.restartOnChange, ch)
			next := reloadSnapshot(t, "ldap", base)
			next.RestartPending = tc.pending
			h.onReload(reloadSnapshot(t, "basic", base), next)

			select {
			case got := <-ch:
				if len(got) != len(tc.want) {
					t.Fatalf("restart request = %#v, want %#v", got, tc.want)
				}
				for i := range got {
					if got[i] != tc.want[i] {
						t.Fatalf("restart request = %#v, want %#v", got, tc.want)
					}
				}
			default:
				if tc.want != nil {
					t.Fatalf("no restart request on the channel, want %#v", tc.want)
				}
			}
		})
	}
}

func TestReloadHandlerRestartRequestIsNonBlocking(t *testing.T) {
	ch := make(chan []string, 1)
	h := restartPolicyHandler(true, ch)
	next := reloadSnapshot(t, "basic", config.AuthSettings{Username: "u", Password: "p"})
	next.RestartPending = []string{"basePath"}

	h.onReload(next, next) // fills the single slot
	done := make(chan struct{})
	go func() {
		// A blocking send would hang here: onReload also runs inside the SIGHUP
		// path, which is the signal waiter's own goroutine.
		h.onReload(next, next)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second restart request blocked; the send must be non-blocking")
	}
	if got := <-ch; len(got) != 1 || got[0] != "basePath" {
		t.Fatalf("saturated channel holds %#v, want [basePath]", got)
	}
}

func TestSignalWaiterReturnsNilOnRestartRequest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	if err := os.WriteFile(path, []byte(configWithBasePath("/a")), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	log := logrus.New()
	log.SetOutput(io.Discard)

	mgr, err := config.NewManager(path, config.WithLogger(log), config.WithFSNotify(false), config.WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	restartCh := make(chan []string, 1)
	ready := make(chan struct{})
	result := make(chan error, 1)
	stopped := make(chan struct{})
	waiter := waitForSignals(mgr, log, func() { close(stopped) }, restartCh, ready)
	go func() { result <- waiter(make(chan error)) }()

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("signal waiter did not become ready")
	}

	// Nothing is pending yet: the waiter must keep running.
	select {
	case err := <-result:
		t.Fatalf("waiter returned before any restart request: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	restartCh <- []string{"basePath"}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("waiter returned %v, want nil (graceful Hertz shutdown)", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not return after a restart request")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("stopWatch was not called before the waiter returned")
	}
}

func TestSignalWaiterSIGHUPRestartRequiredChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	if err := os.WriteFile(path, []byte(configWithBasePath("/a")), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	log := logrus.New()
	log.SetOutput(io.Discard)

	restartCh := make(chan []string, 1)
	handler := restartPolicyHandler(true, restartCh)

	mgr, err := config.NewManager(path,
		config.WithLogger(log),
		config.WithFSNotify(false),
		config.WithPollInterval(0),
		config.WithOnReload(handler.onReload),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ready := make(chan struct{})
	result := make(chan error, 1)
	waiter := waitForSignals(mgr, log, func() {}, restartCh, ready)
	go func() { result <- waiter(make(chan error)) }()

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("signal waiter did not become ready")
	}

	if err := os.WriteFile(path, []byte(configWithBasePath("/b")), 0o600); err != nil {
		t.Fatalf("update config: %v", err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("waiter returned %v, want nil (graceful Hertz shutdown)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not return after a SIGHUP-triggered restart-required change")
	}
	if got := mgr.Snapshot().RestartPending; len(got) != 1 || got[0] != "basePath" {
		t.Fatalf("RestartPending = %#v, want [basePath]", got)
	}
}

// configWithBasePath renders a minimal config whose only restart-required
// field is basePath.
func configWithBasePath(basePath string) string {
	return fmt.Sprintf("secret: \"s\"\nbasePath: %q\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n", basePath)
}

func TestExitCodeForErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"restart sentinel", errRestartRequired, ExitCodeRestartRequired},
		{"wrapped restart sentinel", fmt.Errorf("run: %w", errRestartRequired), ExitCodeRestartRequired},
		{"startup error", fmt.Errorf("parse config: bad yaml"), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitCodeForErr(tc.err); got != tc.want {
				t.Fatalf("exitCodeForErr = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestExitOnErrorUsesInjectedExit(t *testing.T) {
	// exitProcess is faked so a failing assertion can never take the test
	// binary down with a real os.Exit.
	exitCodes := make([]int, 0, 1)
	orig := exitProcess
	exitProcess = func(code int) { exitCodes = append(exitCodes, code) }
	t.Cleanup(func() { exitProcess = orig })

	exitOnError(errRestartRequired)
	if len(exitCodes) != 1 || exitCodes[0] != ExitCodeRestartRequired {
		t.Fatalf("exit codes = %#v, want [%d]", exitCodes, ExitCodeRestartRequired)
	}

	exitCodes = exitCodes[:0]
	exitOnError(fmt.Errorf("parse config: bad yaml"))
	if len(exitCodes) != 1 || exitCodes[0] != 1 {
		t.Fatalf("exit codes = %#v, want [1]", exitCodes)
	}
}

func TestRestartFlagDefaultsOn(t *testing.T) {
	// The exit-75 policy must be on by default: Kubernetes restartPolicy and the
	// shipped compose file rely on it.
	app := newApp()
	for _, f := range app.Flags {
		bf, ok := f.(*cli.BoolFlag)
		if !ok || bf.Name != "restart-on-config-change" {
			continue
		}
		if !bf.Value {
			t.Error("restart-on-config-change must default to true")
		}
		if envKeys := bf.Sources.EnvKeys(); len(envKeys) != 1 || envKeys[0] != "CEREBRO_RESTART_ON_CONFIG_CHANGE" {
			t.Errorf("env sources = %#v, want [CEREBRO_RESTART_ON_CONFIG_CHANGE]", envKeys)
		}
		return
	}
	t.Fatal("restart-on-config-change flag is not registered")
}

// runWithCapturedFlags exercises the full cli v3 parse pipeline (Sources /
// cli.EnvVars included) against newApp with the Action swapped for a value
// capturer, so the CEREBRO_* environment contract is regression-tested at
// runtime, not just by inspecting the flag set.
func runWithCapturedFlags(t *testing.T, args []string) (port int, watch, restart bool, interval time.Duration, err error) {
	t.Helper()
	app := newApp()
	app.Action = func(ctx context.Context, c *cli.Command) error {
		port = c.Int("port")
		watch = c.Bool("config-watch")
		restart = c.Bool("restart-on-config-change")
		interval = c.Duration("config-watch-interval")
		return nil
	}
	err = app.Run(context.Background(), args)
	return
}

func TestEnvVarSourcesSetFlags(t *testing.T) {
	t.Setenv("CEREBRO_PORT", "9999")
	t.Setenv("CEREBRO_CONFIG_WATCH", "false")
	t.Setenv("CEREBRO_RESTART_ON_CONFIG_CHANGE", "false")
	t.Setenv("CEREBRO_CONFIG_WATCH_INTERVAL", "45s")

	port, watch, restart, interval, err := runWithCapturedFlags(t, []string{"cerebro"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if port != 9999 {
		t.Errorf("port = %d, want 9999 from CEREBRO_PORT", port)
	}
	if watch {
		t.Error("config-watch = true, want false from CEREBRO_CONFIG_WATCH=false")
	}
	if restart {
		t.Error("restart-on-config-change = true, want false from CEREBRO_RESTART_ON_CONFIG_CHANGE=false")
	}
	if interval != 45*time.Second {
		t.Errorf("config-watch-interval = %s, want 45s from CEREBRO_CONFIG_WATCH_INTERVAL", interval)
	}
}

func TestEnvVarSourcesDefaultWhenUnset(t *testing.T) {
	port, watch, restart, interval, err := runWithCapturedFlags(t, []string{"cerebro"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if port != 9000 {
		t.Errorf("port = %d, want default 9000", port)
	}
	if !watch || !restart {
		t.Errorf("config-watch/restart-on-config-change = %v/%v, want true/true defaults", watch, restart)
	}
	if interval != config.DefaultPollInterval {
		t.Errorf("config-watch-interval = %s, want default %s", interval, config.DefaultPollInterval)
	}
}

func TestFlagOverridesEnvVarSource(t *testing.T) {
	t.Setenv("CEREBRO_PORT", "9999")
	port, _, _, _, err := runWithCapturedFlags(t, []string{"cerebro", "--port", "7777"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if port != 7777 {
		t.Errorf("port = %d, want 7777: an explicit flag must beat the env source", port)
	}
}

func TestInvalidEnvVarSourceFailsRun(t *testing.T) {
	t.Setenv("CEREBRO_CONFIG_WATCH", "bogus")
	_, _, _, _, err := runWithCapturedFlags(t, []string{"cerebro"})
	if err == nil {
		t.Fatal("Run succeeded with CEREBRO_CONFIG_WATCH=bogus, want a parse error")
	}
}
