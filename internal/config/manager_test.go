package config

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sirupsen/logrus"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newTestLogger() (*logrus.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	log := logrus.New()
	log.SetOutput(buf)
	log.SetLevel(logrus.DebugLevel)
	return log, buf
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func configWithHosts(hosts ...string) string {
	var b strings.Builder
	b.WriteString("secret: \"s\"\nbasePath: \"/\"\nhosts:\n")
	for i, h := range hosts {
		fmt.Fprintf(&b, "  - host: %q\n    name: %q\n", h, fmt.Sprintf("es%d", i+1))
	}
	return b.String()
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func TestManagerReloadTable(t *testing.T) {
	t.Run("valid change", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "application.yaml")
		writeConfig(t, path, configWithHosts("http://es1:9200"))

		reloads := 0
		mgr, err := NewManager(path, WithOnReload(func(_, _ *Snapshot) { reloads++ }))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if snap := mgr.Snapshot(); snap.Generation != 1 {
			t.Fatalf("generation = %d, want 1", snap.Generation)
		}

		writeConfig(t, path, configWithHosts("http://es1:9200", "http://es2:9200"))
		changed, err := mgr.Reload()
		if err != nil || !changed {
			t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
		}
		if got := mgr.GetHostNames(); len(got) != 2 {
			t.Fatalf("hosts = %#v, want 2", got)
		}
		if snap := mgr.Snapshot(); snap.Generation != 2 {
			t.Fatalf("generation = %d, want 2", snap.Generation)
		}
		if reloads != 1 {
			t.Fatalf("onReload calls = %d, want 1", reloads)
		}
	})

	invalid := []struct {
		name    string
		content string
	}{
		{"invalid yaml", "hosts: [\n"},
		{"non-map root", "- just-a-list\n"},
		{"oversized", strings.Repeat("a", MaxConfigBytes+1)},
		{"unknown type", configWithHosts("http://es1:9200") + "    type: mysql\n"},
		{"duplicate name", "hosts:\n  - host: \"http://es1:9200\"\n    name: dup\n  - host: \"http://es2:9200\"\n    name: dup\n"},
		{"empty host", "hosts:\n  - host: \"\"\n    name: es\n"},
		{"whitespace name", "hosts:\n  - host: \"http://es1:9200\"\n    name: \"   \"\n"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "application.yaml")
			writeConfig(t, path, configWithHosts("http://es1:9200"))
			log, buf := newTestLogger()
			mgr, err := NewManager(path, WithLogger(log))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			before := mgr.Snapshot()

			writeConfig(t, path, tc.content)
			changed, err := mgr.Reload()
			if err == nil || changed {
				t.Fatalf("Reload = (%t, %v), want (false, error)", changed, err)
			}
			after := mgr.Snapshot()
			if after != before {
				t.Fatal("snapshot changed after failed reload")
			}
			if before.Generation != after.Generation {
				t.Fatalf("generation = %d, want %d", after.Generation, before.Generation)
			}
			if !strings.Contains(buf.String(), "configuration reload failed") {
				t.Fatalf("expected error log, got %q", buf.String())
			}
		})
	}

	t.Run("remove all hosts warns", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "application.yaml")
		writeConfig(t, path, configWithHosts("http://es1:9200"))
		log, buf := newTestLogger()
		mgr, err := NewManager(path, WithLogger(log))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		writeConfig(t, path, "secret: \"s\"\nhosts: []\n")
		changed, err := mgr.Reload()
		if err != nil || !changed {
			t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
		}
		if got := mgr.GetHostNames(); len(got) != 0 {
			t.Fatalf("hosts = %#v, want empty", got)
		}
		if !strings.Contains(buf.String(), "removed all previously configured hosts") {
			t.Fatalf("expected empty-hosts warning, got %q", buf.String())
		}
	})

	t.Run("restart-only warning is not repeated", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "application.yaml")
		writeConfig(t, path, "secret: \"s\"\nbasePath: \"/a\"\nes:\n  gzip: false\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n")
		log, buf := newTestLogger()
		mgr, err := NewManager(path, WithLogger(log))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		writeConfig(t, path, "secret: \"s\"\nbasePath: \"/b\"\nes:\n  gzip: true\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n  - host: \"http://es2:9200\"\n    name: es2\n")
		if changed, err := mgr.Reload(); err != nil || !changed {
			t.Fatalf("first Reload = (%t, %v)", changed, err)
		}
		first := buf.String()
		for _, field := range []string{"basePath"} {
			if !strings.Contains(first, field) {
				t.Fatalf("first reload log missing %q: %s", field, first)
			}
		}
		// es.gzip is reloadable now: it must not be reported as restart-only.
		if strings.Contains(first, "es.gzip") {
			t.Fatalf("reloadable es.gzip reported as restart-only: %s", first)
		}

		writeConfig(t, path, "secret: \"s\"\nbasePath: \"/b\"\nes:\n  gzip: true\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n  - host: \"http://es2:9200\"\n    name: es2\n  - host: \"http://es3:9200\"\n    name: es3\n")
		if changed, err := mgr.Reload(); err != nil || !changed {
			t.Fatalf("second Reload = (%t, %v)", changed, err)
		}
		if strings.Count(buf.String(), "non-reloadable") != 1 {
			t.Fatalf("restart-only warning not emitted exactly once: %s", buf.String())
		}
	})
}

func TestManagerReloadNoOpDigest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	content := configWithHosts("http://es1:9200")
	writeConfig(t, path, content)
	log, buf := newTestLogger()
	mgr, err := NewManager(path, WithLogger(log))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	before := mgr.Snapshot()
	writeConfig(t, path, content)
	changed, err := mgr.Reload()
	if err != nil || changed {
		t.Fatalf("Reload = (%t, %v), want (false, nil)", changed, err)
	}
	if mgr.Snapshot() != before {
		t.Fatal("snapshot changed on identical bytes")
	}
	if strings.Contains(buf.String(), "configuration reloaded") {
		t.Fatalf("unexpected reload log: %q", buf.String())
	}
}

func TestManagerLogsNeverContainCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	initial := `
secret: "super-secret"
auth:
  type: "basic"
  settings:
    password: "basic-password"
    bind-pw: "bind-password"
hosts:
  - host: "http://inlineuser:inlinepass@es1:9200"
    name: "es1"
    auth:
      username: "host-user"
      password: "host-password"
`
	writeConfig(t, path, initial)
	log, buf := newTestLogger()
	mgr, err := NewManager(path, WithLogger(log))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	rotated := strings.NewReplacer(
		"super-secret", "super-secret-2",
		"basic-password", "basic-password-2",
		"bind-password", "bind-password-2",
		"host-password", "host-password-2",
		"inlinepass", "inlinepass-2",
	).Replace(initial)
	writeConfig(t, path, rotated)
	if changed, err := mgr.Reload(); err != nil || !changed {
		t.Fatalf("Reload = (%t, %v)", changed, err)
	}

	writeConfig(t, path, "hosts: [\nsecret: \"super-secret-3\"\n")
	if _, err := mgr.Reload(); err == nil {
		t.Fatal("expected failed reload")
	}

	out := buf.String()
	// The rotation warning must be emitted, naming no value.
	if !strings.Contains(out, "session signing key changed") {
		t.Fatalf("expected session-key rotation warning, got %s", out)
	}
	for _, secret := range []string{
		"super-secret", "basic-password", "bind-password", "host-password",
		"host-user", "inlinepass", "inlineuser", "super-secret-2",
		"basic-password-2", "bind-password-2", "super-secret-3",
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("logs leaked %q: %s", secret, out)
		}
	}
}

func TestManagerWatchDebounceCoalescesBurst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithHosts("http://es1:9200"))
	mgr, err := NewManager(path, WithDebounce(80*time.Millisecond), WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	defer func() { _ = mgr.Close() }()
	time.Sleep(150 * time.Millisecond)

	for i := 0; i < 5; i++ {
		writeConfig(t, path, configWithHosts("http://es1:9200", "http://es2:9200"))
		time.Sleep(4 * time.Millisecond)
	}

	if !waitFor(t, 2*time.Second, func() bool { return mgr.Snapshot().Generation >= 2 }) {
		t.Fatal("reload did not happen")
	}
	time.Sleep(250 * time.Millisecond)
	if got := mgr.Snapshot().Generation; got != 2 {
		t.Fatalf("generation = %d, want 2 (burst not coalesced)", got)
	}
}

func TestManagerWatchKubernetesSymlinkSwap(t *testing.T) {
	if err := probeFSNotify(t.TempDir()); err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeTimestamped(t, dir, "..2026_11_24_01", map[string]string{"application.yaml": configWithHosts("http://es1:9200")})
	linkTimestamped(t, dir, "..2026_11_24_01", "application.yaml")

	mgr, err := NewManager(path, WithDebounce(50*time.Millisecond), WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	defer func() { _ = mgr.Close() }()
	time.Sleep(150 * time.Millisecond)

	swapTimestamped(t, dir, "..2026_11_24_02", map[string]string{
		"application.yaml": configWithHosts("http://es1:9200", "http://es2:9200"),
	}, "..2026_11_24_01")
	if !waitFor(t, 2*time.Second, func() bool { return len(mgr.GetHostNames()) == 2 }) {
		t.Fatalf("swap #1 not picked up: %#v", mgr.GetHostNames())
	}

	swapTimestamped(t, dir, "..2026_11_24_03", map[string]string{
		"application.yaml": configWithHosts("http://es3:9200"),
	}, "..2026_11_24_02")
	if !waitFor(t, 2*time.Second, func() bool {
		names := mgr.GetHostNames()
		return len(names) == 1 && names[0] == "es1"
	}) {
		t.Fatalf("swap #2 not picked up: %#v", mgr.GetHostNames())
	}
}

func probeFSNotify(dir string) error {
	probe, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer func() { _ = probe.Close() }()
	return probe.Add(dir)
}

// writeTimestamped writes a kubelet-style timestamped directory holding the
// projected files (application.yaml plus any volume-mounted Secret file).
func writeTimestamped(t *testing.T, dir, name string, files map[string]string) {
	t.Helper()
	sub := filepath.Join(dir, name)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", sub, err)
	}
	for file, content := range files {
		writeConfig(t, filepath.Join(sub, file), content)
	}
}

// linkTimestamped creates the ..data symlink plus one symlink per projected
// file, mirroring kubelet's AtomicWriter layout.
func linkTimestamped(t *testing.T, dir, target string, files ...string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(dir, "..data")); err != nil {
		t.Fatalf("symlink ..data: %v", err)
	}
	for _, file := range files {
		if err := os.Symlink(filepath.Join("..data", file), filepath.Join(dir, file)); err != nil {
			t.Fatalf("symlink %s: %v", file, err)
		}
	}
}

func swapTimestamped(t *testing.T, dir, newDir string, files map[string]string, oldDir string) {
	t.Helper()
	writeTimestamped(t, dir, newDir, files)
	tmp := filepath.Join(dir, "..data_tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(newDir, tmp); err != nil {
		t.Fatalf("symlink ..data_tmp: %v", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatalf("rename ..data: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, oldDir)); err != nil {
		t.Fatalf("remove old dir: %v", err)
	}
}

func TestManagerWatchPollingFallbackWithoutFSNotify(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithHosts("http://es1:9200"))
	mgr, err := NewManager(path, WithFSNotify(false), WithPollInterval(40*time.Millisecond))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	defer func() { _ = mgr.Close() }()

	writeConfig(t, path, configWithHosts("http://es1:9200", "http://es2:9200"))
	if !waitFor(t, 500*time.Millisecond, func() bool { return len(mgr.GetHostNames()) == 2 }) {
		t.Fatalf("polling fallback did not reload: %#v", mgr.GetHostNames())
	}
}

func TestManagerConcurrentReadsAndReloadsRace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithHosts("http://es1:9200"))
	mgr, err := NewManager(path, WithDebounce(10*time.Millisecond), WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	defer func() { _ = mgr.Close() }()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				mgr.GetHost("es1")
				mgr.GetHostNames()
				mgr.Snapshot()
				_ = mgr.Secret()
				_ = mgr.ESGzip()
				_ = mgr.RestHistorySize()
				_ = mgr.AuthConfig()
				_ = mgr.ConfigStatus()
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if (i+j)%2 == 0 {
					writeConfig(t, path, configWithHosts("http://es1:9200", "http://es2:9200"))
				} else {
					writeConfig(t, path, "hosts: [\n")
				}
				_, _ = mgr.Reload()
			}
		}(i)
	}
	time.Sleep(250 * time.Millisecond)
	close(stop)
	wg.Wait()
}

func TestManagerCloseIdempotentAndNoGoroutineLeak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithHosts("http://es1:9200"))

	baseline := runtime.NumGoroutine()
	mgr, err := NewManager(path, WithPollInterval(10*time.Millisecond))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	time.Sleep(50 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := mgr.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()

	if !waitFor(t, 2*time.Second, func() bool { return runtime.NumGoroutine() <= baseline }) {
		t.Fatalf("goroutines = %d, baseline = %d", runtime.NumGoroutine(), baseline)
	}

	neverStarted, err := NewManager(path)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := neverStarted.Close(); err != nil {
		t.Fatalf("Close without Watch: %v", err)
	}
	if err := neverStarted.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func configWithReloadables(gzip bool, histSize int) string {
	return fmt.Sprintf(
		"secret: \"s\"\nbasePath: \"/\"\nes:\n  gzip: %t\nrest:\n  history:\n    size: %d\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n",
		gzip, histSize,
	)
}

func TestManagerReloadAppliesReloadableProviders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithReloadables(false, 50))

	reloads := 0
	mgr, err := NewManager(path, WithOnReload(func(_, _ *Snapshot) { reloads++ }))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.ESGzip() || mgr.RestHistorySize() != 50 {
		t.Fatalf("initial providers = (%t, %d), want (false, 50)", mgr.ESGzip(), mgr.RestHistorySize())
	}

	writeConfig(t, path, configWithReloadables(true, 10))
	changed, err := mgr.Reload()
	if err != nil || !changed {
		t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
	}
	if !mgr.ESGzip() || mgr.RestHistorySize() != 10 {
		t.Fatalf("providers = (%t, %d), want (true, 10)", mgr.ESGzip(), mgr.RestHistorySize())
	}
	// onReload fires on any applied change, not only hosts changes.
	if reloads != 1 {
		t.Fatalf("onReload calls = %d, want 1", reloads)
	}
	snap := mgr.Snapshot()
	if snap.Generation != 2 {
		t.Fatalf("generation = %d, want 2", snap.Generation)
	}
	if len(snap.RestartPending) != 0 {
		t.Fatalf("RestartPending = %#v, want empty (all fields reloadable)", snap.RestartPending)
	}
}

func TestManagerConfigStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithReloadables(true, 50))
	mgr, err := NewManager(path)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	status := mgr.ConfigStatus()
	if status.Generation != 1 {
		t.Errorf("Generation = %d, want 1", status.Generation)
	}
	if len(status.Digest) != 64 {
		t.Errorf("Digest = %q, want 64 hex chars", status.Digest)
	}
	if status.LoadedAt.IsZero() {
		t.Error("LoadedAt is zero")
	}
	if status.HostsCount != 1 {
		t.Errorf("HostsCount = %d, want 1", status.HostsCount)
	}
	if !status.ESGzip || status.RestHistorySize != 50 || status.AuthType != "" {
		t.Errorf("status = %+v, want gzip=true history=50 authType=\"\"", status)
	}
	if len(status.RestartPending) != 0 {
		t.Errorf("RestartPending = %#v, want empty", status.RestartPending)
	}

	// Restart-required changes are surfaced by name, never by value.
	writeConfig(t, path, "secret: \"s\"\nbasePath: \"/cerebro\"\ndata:\n  path: /data/other.db\nauth:\n  type: \"basic\"\n  settings:\n    username: u\n    password: p\n")
	if changed, err := mgr.Reload(); err != nil || !changed {
		t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
	}
	status = mgr.ConfigStatus()
	want := []string{"basePath", "data.path", "auth.type"}
	if len(status.RestartPending) != len(want) {
		t.Fatalf("RestartPending = %#v, want %#v", status.RestartPending, want)
	}
	for i := range want {
		if status.RestartPending[i] != want[i] {
			t.Fatalf("RestartPending = %#v, want %#v", status.RestartPending, want)
		}
	}
	if status.AuthType != "basic" {
		t.Errorf("AuthType = %q, want basic", status.AuthType)
	}
}

// An env-guarded file ref is neither read nor digested: the env var is
// authoritative, so rotating the file must not look like a config change.
func TestManagerEnvGuardedFileRefExcludedFromDigest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	keyPath := filepath.Join(dir, "session-key")
	writeConfig(t, keyPath, "file-secret-one")
	writeConfig(t, path, "secretFile: \"session-key\"\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n")

	t.Setenv("CEREBRO_SECRET", "env-secret")
	mgr, err := NewManager(path)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.Secret() != "env-secret" {
		t.Fatalf("Secret = %q, want env-secret (env must win over the file ref)", mgr.Secret())
	}

	writeConfig(t, keyPath, "file-secret-two")
	changed, err := mgr.Reload()
	if err != nil || changed {
		t.Fatalf("Reload = (%t, %v), want (false, nil): an env-guarded file ref must not be part of the digest", changed, err)
	}
	if mgr.Secret() != "env-secret" {
		t.Fatalf("Secret = %q, want env-secret", mgr.Secret())
	}
}

func TestManagerSecretFileRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	keyPath := filepath.Join(dir, "session-key")
	writeConfig(t, keyPath, "first-secret\n")
	writeConfig(t, path, "secretFile: \"session-key\"\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n")

	log, buf := newTestLogger()
	mgr, err := NewManager(path, WithLogger(log))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	before := mgr.Snapshot()
	if mgr.Secret() != "first-secret" {
		t.Fatalf("Secret = %q, want first-secret", mgr.Secret())
	}

	// Only the projected Secret file changes: the digest must still move.
	writeConfig(t, keyPath, "rotated-secret\n")
	changed, err := mgr.Reload()
	if err != nil || !changed {
		t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
	}
	if mgr.Secret() != "rotated-secret" {
		t.Fatalf("Secret = %q, want rotated-secret", mgr.Secret())
	}
	after := mgr.Snapshot()
	if after.Digest == before.Digest {
		t.Fatal("digest unchanged after a Secret-file-only rotation")
	}
	if after.Generation != before.Generation+1 {
		t.Fatalf("generation = %d, want %d", after.Generation, before.Generation+1)
	}
	if len(after.RestartPending) != 0 {
		t.Fatalf("RestartPending = %#v, want empty (secret is reloadable)", after.RestartPending)
	}

	out := buf.String()
	if !strings.Contains(out, "session signing key changed") {
		t.Fatalf("expected rotation WARN, got %q", out)
	}
	for _, secret := range []string{"first-secret", "rotated-secret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("logs leaked %q: %s", secret, out)
		}
	}

	// A missing referenced file is a parse error: last-known-good is kept.
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	if changed, err := mgr.Reload(); err == nil || changed {
		t.Fatalf("Reload = (%t, %v), want (false, error)", changed, err)
	}
	if mgr.Secret() != "rotated-secret" {
		t.Fatalf("Secret = %q after failed reload, want rotated-secret", mgr.Secret())
	}
}

func TestManagerWatchSecretFileSymlinkSwap(t *testing.T) {
	if err := probeFSNotify(t.TempDir()); err != nil {
		t.Skipf("fsnotify unavailable: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	cfg := "secretFile: \"session-key\"\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n"
	writeTimestamped(t, dir, "..2026_12_18_01", map[string]string{
		"application.yaml": cfg,
		"session-key":      "secret-one",
	})
	linkTimestamped(t, dir, "..2026_12_18_01", "application.yaml", "session-key")

	log, buf := newTestLogger()
	mgr, err := NewManager(path, WithLogger(log), WithDebounce(50*time.Millisecond), WithPollInterval(0))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Watch(ctx, nil)
	defer func() { _ = mgr.Close() }()
	time.Sleep(150 * time.Millisecond)

	if mgr.Secret() != "secret-one" {
		t.Fatalf("Secret = %q, want secret-one", mgr.Secret())
	}

	swapTimestamped(t, dir, "..2026_12_18_02", map[string]string{
		"application.yaml": cfg,
		"session-key":      "secret-two",
	}, "..2026_12_18_01")

	if !waitFor(t, 2*time.Second, func() bool { return mgr.Secret() == "secret-two" }) {
		t.Fatalf("secret swap not picked up: %q", mgr.Secret())
	}
	if gen := mgr.Snapshot().Generation; gen != 2 {
		t.Fatalf("generation = %d, want 2", gen)
	}
	out := buf.String()
	if !strings.Contains(out, "session signing key changed") {
		t.Fatalf("expected rotation WARN, got %q", out)
	}
	if strings.Contains(out, "secret-two") || strings.Contains(out, "secret-one") {
		t.Fatalf("logs leaked the session key: %s", out)
	}
}

// TestManagerRestartPending covers the Snapshot.RestartPending contract the
// exit-75 policy in cmd/cerebro relies on.
func TestManagerRestartPending(t *testing.T) {
	const initial = "secret: \"s\"\nbasePath: \"/a\"\ndata:\n  path: /data/a.db\nes:\n  gzip: false\nrest:\n  history:\n    size: 50\nauth:\n  type: \"basic\"\n  settings:\n    username: u\n    password: p\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n"

	cases := []struct {
		name      string
		content   string
		want      []string
		wantFired bool
	}{
		{
			name:      "basePath only",
			content:   strings.Replace(initial, `basePath: "/a"`, `basePath: "/b"`, 1),
			want:      []string{"basePath"},
			wantFired: true,
		},
		{
			name:      "data.path only",
			content:   strings.Replace(initial, "/data/a.db", "/data/b.db", 1),
			want:      []string{"data.path"},
			wantFired: true,
		},
		{
			name:      "auth.type only",
			content:   strings.Replace(initial, `type: "basic"`, `type: "ldap"`, 1),
			want:      []string{"auth.type"},
			wantFired: true,
		},
		{
			name: "several restart-required fields",
			content: strings.NewReplacer(
				`basePath: "/a"`, `basePath: "/b"`,
				"/data/a.db", "/data/b.db",
			).Replace(initial),
			want:      []string{"basePath", "data.path"},
			wantFired: true,
		},
		{
			name: "reloadable-only change leaves RestartPending empty",
			content: strings.NewReplacer(
				"gzip: false", "gzip: true",
				"size: 50", "size: 5",
			).Replace(initial),
			wantFired: true,
		},
		{
			name:      "invalid yaml keeps the pending set and skips onReload",
			content:   "hosts: [\n",
			want:      nil,
			wantFired: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "application.yaml")
			writeConfig(t, path, initial)

			fired := 0
			log, buf := newTestLogger()
			mgr, err := NewManager(path, WithLogger(log), WithOnReload(func(_, _ *Snapshot) { fired++ }))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			if snap := mgr.Snapshot(); len(snap.RestartPending) != 0 {
				t.Fatalf("RestartPending at startup = %#v, want empty", snap.RestartPending)
			}
			if fired != 0 {
				t.Fatalf("onReload fired %d times at startup, want 0", fired)
			}
			before := mgr.Snapshot()

			writeConfig(t, path, tc.content)
			changed, err := mgr.Reload()
			if !tc.wantFired {
				if err == nil || changed {
					t.Fatalf("Reload = (%t, %v), want (false, error)", changed, err)
				}
				if after := mgr.Snapshot(); after != before {
					t.Fatal("snapshot changed after a failed reload")
				}
				if fired != 0 {
					t.Fatalf("onReload fired %d times on a failed reload, want 0", fired)
				}
				// The names-only WARN must not leak values either.
				if strings.Contains(buf.String(), "/data/a.db") {
					t.Fatalf("reload failure log leaked a config value: %s", buf.String())
				}
				return
			}
			if err != nil || !changed {
				t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
			}
			if fired != 1 {
				t.Fatalf("onReload calls = %d, want 1", fired)
			}

			snap := mgr.Snapshot()
			if snap.Generation != before.Generation+1 {
				t.Fatalf("generation = %d, want %d", snap.Generation, before.Generation+1)
			}
			if len(snap.RestartPending) != len(tc.want) {
				t.Fatalf("RestartPending = %#v, want %#v", snap.RestartPending, tc.want)
			}
			for i := range tc.want {
				if snap.RestartPending[i] != tc.want[i] {
					t.Fatalf("RestartPending = %#v, want %#v", snap.RestartPending, tc.want)
				}
			}

			logs := buf.String()
			for _, field := range tc.want {
				if !strings.Contains(logs, field) {
					t.Fatalf("reload log missing restart-required field name %q: %s", field, logs)
				}
			}
			// Field names only, never values.
			for _, value := range []string{"/b", "/data/b.db", "ldap", "/data/a.db"} {
				if strings.Contains(logs, value) {
					t.Fatalf("reload log leaked the value %q: %s", value, logs)
				}
			}
			if len(tc.want) == 0 && strings.Contains(logs, "non-reloadable") {
				t.Fatalf("reloadable-only change logged a restart warning: %s", logs)
			}
		})
	}
}

// TestManagerRestartPendingSurvivesFailedReload pins the sequence the exit-75
// policy depends on: a restart-required change is applied, a later invalid
// reload keeps both the snapshot and its pending set untouched.
func TestManagerRestartPendingSurvivesFailedReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "application.yaml")
	writeConfig(t, path, configWithHosts("http://es1:9200"))

	fired := 0
	log, _ := newTestLogger()
	mgr, err := NewManager(path, WithLogger(log), WithOnReload(func(_, _ *Snapshot) { fired++ }))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	writeConfig(t, path, "secret: \"s\"\nbasePath: \"/cerebro\"\nhosts:\n  - host: \"http://es1:9200\"\n    name: es1\n")
	if changed, err := mgr.Reload(); err != nil || !changed {
		t.Fatalf("Reload = (%t, %v), want (true, nil)", changed, err)
	}
	pending := mgr.Snapshot()
	if len(pending.RestartPending) != 1 || pending.RestartPending[0] != "basePath" {
		t.Fatalf("RestartPending = %#v, want [basePath]", pending.RestartPending)
	}

	writeConfig(t, path, "hosts: [\n")
	if changed, err := mgr.Reload(); err == nil || changed {
		t.Fatalf("Reload = (%t, %v), want (false, error)", changed, err)
	}
	if got := mgr.Snapshot(); got != pending {
		t.Fatal("failed reload replaced the snapshot (or its RestartPending)")
	}
	if fired != 1 {
		t.Fatalf("onReload calls = %d, want 1 (failed reload must not fire it)", fired)
	}
}
