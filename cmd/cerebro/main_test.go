package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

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
	waiter := waitForSignals(mgr, log, func() {}, ready)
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
