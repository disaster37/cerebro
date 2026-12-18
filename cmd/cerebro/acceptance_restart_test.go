//go:build acceptance

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRestartRequiredAcceptance drives the real binary as a subprocess and
// pins the exit-75 contract end to end:
//
//  1. a reloadable-only edit (es.gzip) keeps the process alive;
//  2. a basePath edit shuts it down gracefully and exits with 75, and a fresh
//     process on the same file starts clean (no restart loop);
//  3. invalid YAML keeps the process alive with an unchanged generation;
//  4. with --restart-on-config-change=false a basePath edit keeps it alive and
//     only surfaces restartPending.
//
// It needs no cluster: the config has a single unreachable host, and only
// /config/status is exercised.
func TestRestartRequiredAcceptance(t *testing.T) {
	if testing.Short() {
		t.Skip("acceptance test builds and runs the cerebro binary")
	}
	bin := buildCerebroBinary(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "application.yaml")
	writeConfigFile(t, cfgPath, acceptanceConfig("/", false))

	t.Run("reloadable-only change keeps the process up", func(t *testing.T) {
		writeConfigFile(t, cfgPath, acceptanceConfig("/", false))
		p := startCerebro(t, bin, cfgPath)
		waitForCerebroReady(t, p.baseURL()+"/config/status")

		writeConfigFile(t, cfgPath, acceptanceConfig("/", true))
		status := waitForGenerationCerebro(t, p.baseURL()+"/config/status", 1)
		if !status.ESGzip {
			t.Fatalf("esGzip = false after the reload, want true")
		}
		if len(status.RestartPending) != 0 {
			t.Fatalf("restartPending = %#v, want empty for a reloadable-only change", status.RestartPending)
		}
		assertStillRunning(t, p)
	})

	t.Run("restart-required change exits 75 and does not loop", func(t *testing.T) {
		writeConfigFile(t, cfgPath, acceptanceConfig("/", false))
		p := startCerebro(t, bin, cfgPath)
		waitForCerebroReady(t, p.baseURL()+"/config/status")

		writeConfigFile(t, cfgPath, acceptanceConfig("/cerebro", false))
		if code := p.waitExit(t, 10*time.Second); code != ExitCodeRestartRequired {
			t.Fatalf("exit code = %d, want %d\nlogs:\n%s", code, ExitCodeRestartRequired, p.logs())
		}

		// The changed value is now the startup baseline: no pending restart, no
		// second exit — that is the no-crash-loop argument.
		restarted := startCerebro(t, bin, cfgPath)
		statusURL := restarted.baseURL() + "/cerebro/config/status"
		waitForCerebroReady(t, statusURL)
		if status := fetchCerebroStatus(t, statusURL); len(status.RestartPending) != 0 {
			t.Fatalf("restartPending = %#v on the restarted process, want empty", status.RestartPending)
		}
		assertStillRunning(t, restarted)
		writeConfigFile(t, cfgPath, acceptanceConfig("/", false))
	})

	t.Run("invalid yaml keeps the process up", func(t *testing.T) {
		writeConfigFile(t, cfgPath, acceptanceConfig("/", false))
		p := startCerebro(t, bin, cfgPath)
		statusURL := p.baseURL() + "/config/status"
		waitForCerebroReady(t, statusURL)
		before := fetchCerebroStatus(t, statusURL)

		writeConfigFile(t, cfgPath, "hosts: [\n")
		time.Sleep(1500 * time.Millisecond) // several poll intervals

		after := fetchCerebroStatus(t, statusURL)
		if after.Generation != before.Generation {
			t.Fatalf("generation = %d after invalid YAML, want %d", after.Generation, before.Generation)
		}
		if len(after.RestartPending) != 0 {
			t.Fatalf("restartPending = %#v after invalid YAML, want empty", after.RestartPending)
		}
		assertStillRunning(t, p)
	})

	t.Run("policy disabled only reports restartPending", func(t *testing.T) {
		writeConfigFile(t, cfgPath, acceptanceConfig("/", false))
		p := startCerebro(t, bin, cfgPath, "--restart-on-config-change=false")
		statusURL := p.baseURL() + "/config/status"
		waitForCerebroReady(t, statusURL)

		writeConfigFile(t, cfgPath, acceptanceConfig("/cerebro", false))
		status := waitForGenerationCerebro(t, statusURL, 1)
		if len(status.RestartPending) != 1 || status.RestartPending[0] != "basePath" {
			t.Fatalf("restartPending = %#v, want [basePath]", status.RestartPending)
		}
		assertStillRunning(t, p)
	})
}

// acceptanceConfig renders a minimal config. No host is reachable: the test
// only touches /config/status, which never contacts a cluster.
func acceptanceConfig(basePath string, gzip bool) string {
	return fmt.Sprintf(`secret: "acceptance-secret"
basePath: %q
rest:
  history:
    size: 50
es:
  gzip: %t
hosts:
  - host: "http://127.0.0.1:1"
    name: es1
`, basePath, gzip)
}

func writeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// buildCerebroBinary compiles the binary under test once per test run.
func buildCerebroBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cerebro")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = "." // the package directory: ./cmd/cerebro
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build cerebro: %v\n%s", err, out)
	}
	return bin
}

// cerebroProcess is a running cerebro subprocess plus its captured output.
type cerebroProcess struct {
	cmd     *exec.Cmd
	port    int
	done    chan error
	mu      sync.Mutex
	output  bytes.Buffer
	exited  bool
	exitErr error
}

func startCerebro(t *testing.T, bin, cfgPath string, extraArgs ...string) *cerebroProcess {
	t.Helper()
	port := freeCerebroPort(t)
	args := append([]string{"--config", cfgPath, "--port", fmt.Sprint(port), "--config-watch-interval", "100ms"}, extraArgs...)
	cmd := exec.Command(bin, args...)
	p := &cerebroProcess{cmd: cmd, port: port, done: make(chan error, 1)}
	cmd.Stdout = p // io.Writer: captures the child's logs
	cmd.Stderr = p
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cerebro: %v", err)
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exited = true
		p.exitErr = err
		p.mu.Unlock()
		p.done <- err
	}()
	t.Cleanup(func() {
		if cmd.Process == nil {
			return
		}
		_ = cmd.Process.Kill()
		p.mu.Lock()
		alreadyExited := p.exited
		p.mu.Unlock()
		if !alreadyExited {
			<-p.done
		}
	})
	return p
}

// Write captures the child's output (it is passed as cmd.Stdout/cmd.Stderr).
func (p *cerebroProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.output.Write(b)
}

func (p *cerebroProcess) baseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", p.port)
}

func (p *cerebroProcess) logs() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.output.String()
}

// waitExit waits for termination and returns the exit code (-1 on a signal).
func (p *cerebroProcess) waitExit(t *testing.T, timeout time.Duration) int {
	t.Helper()
	select {
	case err := <-p.done:
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		t.Fatalf("wait: %v", err)
		return -1
	case <-time.After(timeout):
		t.Fatalf("process still running after %s\nlogs:\n%s", timeout, p.logs())
		return -1
	}
}

// assertStillRunning fails the test if the subprocess already exited.
func assertStillRunning(t *testing.T, p *cerebroProcess) {
	t.Helper()
	p.mu.Lock()
	exited, exitErr, logs := p.exited, p.exitErr, p.output.String()
	p.mu.Unlock()
	if exited {
		t.Fatalf("process exited (%v) but had to keep running\nlogs:\n%s", exitErr, logs)
	}
}

func freeCerebroPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func waitForCerebroReady(t *testing.T, statusURL string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := cerebroHTTPGet(statusURL); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("cerebro did not become ready at %s", statusURL)
}

// cerebroStatus is the subset of GET /config/status this test asserts on.
type cerebroStatus struct {
	Generation     uint64   `json:"generation"`
	ESGzip         bool     `json:"esGzip"`
	RestartPending []string `json:"restartPending"`
}

func fetchCerebroStatus(t *testing.T, statusURL string) cerebroStatus {
	t.Helper()
	resp, err := cerebroHTTPGet(statusURL)
	if err != nil {
		t.Fatalf("GET %s: %v", statusURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var envelope struct {
		Body json.RawMessage `json:"body"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	var status cerebroStatus
	if err := json.Unmarshal(envelope.Body, &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return status
}

// waitForGenerationCerebro polls until the generation exceeds prev.
func waitForGenerationCerebro(t *testing.T, statusURL string, prev uint64) cerebroStatus {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if status := fetchCerebroStatus(t, statusURL); status.Generation > prev {
			return status
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("generation did not advance past %d within 15s", prev)
	return cerebroStatus{}
}

func cerebroHTTPGet(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	return client.Do(req)
}
