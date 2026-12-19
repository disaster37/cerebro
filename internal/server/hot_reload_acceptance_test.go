//go:build acceptance

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"cerebro/internal/auth"
	"cerebro/internal/config"
	"cerebro/internal/domain"
	"cerebro/internal/handler"
	elastic "cerebro/internal/repository/elastic"
	"cerebro/internal/service"
)

// TestHotReloadAcceptance boots the real server against a temp config
// directory and drives the full-configuration hot-reload contract end to end:
// no restart, no process signal — only file edits.
func TestHotReloadAcceptance(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "application.yaml")
	writeAcceptanceFile(t, filepath.Join(dir, "session-key"), "session-key-one")
	writeAcceptanceFile(t, filepath.Join(dir, "basic-auth-password"), "secret-pw")

	// Fake cluster recording the Accept-Encoding of every outbound request.
	var mu sync.Mutex
	var acceptEncodings []string
	fakeES := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		acceptEncodings = append(acceptEncodings, r.Header.Get("Accept-Encoding"))
		mu.Unlock()
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":{"number":"9.4.3"},"cluster_name":"fake","tagline":"You Know, for Search"}`)
	}))
	defer fakeES.Close()

	writeAcceptanceFile(t, cfgPath, fmt.Sprintf(`secretFile: "session-key"
basePath: "/"
rest:
  history:
    size: 50
es:
  gzip: false
auth:
  type: "basic"
  settings:
    username: "admin"
    password-file: "basic-auth-password"
hosts:
  - host: %q
    name: es1
`, fakeES.URL))

	log := logrus.New()
	log.SetOutput(io.Discard)

	mgr, err := config.NewManager(cfgPath,
		config.WithLogger(log),
		config.WithDebounce(50*time.Millisecond),
		config.WithPollInterval(100*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	go mgr.Watch(watchCtx, log)

	// The gzip policy is read per request through the Manager provider.
	esClient, err := elastic.NewMultiClient(mgr.ESGzip)
	if err != nil {
		t.Fatalf("NewMultiClient: %v", err)
	}

	authSvc, err := auth.NewAuthService(mgr.Snapshot().Config.Auth)
	if err != nil {
		t.Fatalf("NewAuthService: %v", err)
	}
	h := &handler.Handlers{
		Auth:   auth.NewDynamicAuthService(authSvc),
		Hosts:  mgr,
		Secret: mgr,
		Config: mgr,
		Log:    log,
		Navbar: service.NewNavbarService(esClient),
	}

	port := freeTestPort(t)
	srv := NewServer(port, mgr.Snapshot().Config, h)
	stop := make(chan struct{})
	srv.SetCustomSignalWaiter(func(errCh chan error) error {
		select {
		case err := <-errCh:
			return err
		case <-stop:
			return nil
		}
	})
	go srv.Spin()
	defer func() { close(stop) }()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !waitForStatus(t, baseURL, 5*time.Second) {
		t.Fatalf("server did not become ready at %s", baseURL)
	}

	// A session cookie issues under the current key.
	cookie := login(t, baseURL, "admin", "secret-pw")
	if !strings.Contains(httpGet(t, baseURL+"/auth/me", cookie), "admin") {
		t.Fatalf("session cookie not accepted right after login")
	}

	// Outbound Accept-Encoding follows es.gzip=false (explicit identity).
	outboundGzip(t, esClient, fakeES.URL)
	if got := lastAcceptEncoding(&mu, &acceptEncodings); got != "identity" {
		t.Fatalf("initial Accept-Encoding = %q, want identity", got)
	}

	// (a) Apply hosts + es.gzip + rest.history.size from disk only.
	writeAcceptanceFile(t, cfgPath, fmt.Sprintf(`secretFile: "session-key"
basePath: "/"
rest:
  history:
    size: 5
es:
  gzip: true
auth:
  type: "basic"
  settings:
    username: "admin"
    password-file: "basic-auth-password"
hosts:
  - host: %q
    name: es1
  - host: %q
    name: es2
`, fakeES.URL, fakeES.URL))

	waitForGeneration(t, baseURL, 1)
	if got := httpGet(t, baseURL+"/connect/hosts", ""); !strings.Contains(got, "es2") {
		t.Fatalf("/connect/hosts did not pick up the new host: %s", got)
	}
	outboundGzip(t, esClient, fakeES.URL)
	if got := lastAcceptEncoding(&mu, &acceptEncodings); got == "identity" {
		t.Fatalf("Accept-Encoding = %q after es.gzip=true, want the header unset/gzip", got)
	}
	if status := configStatus(t, baseURL); status.RestHistorySize != 5 || !status.ESGzip {
		t.Fatalf("status = %+v, want restHistorySize 5 and esGzip true", status)
	}

	// (b) Rotate the volume-mounted session key: the old cookie is rejected.
	writeAcceptanceFile(t, filepath.Join(dir, "session-key"), "session-key-two")
	waitForGeneration(t, baseURL, 2)
	if strings.Contains(httpGet(t, baseURL+"/auth/me", cookie), "admin") {
		t.Fatal("old session cookie still valid after the signing key rotation")
	}
	newCookie := login(t, baseURL, "admin", "secret-pw")
	if !strings.Contains(httpGet(t, baseURL+"/auth/me", newCookie), "admin") {
		t.Fatal("login with the rotated key did not issue a usable session")
	}

	// (c) Invalid YAML keeps the last-known-good snapshot.
	generation := configStatus(t, baseURL).Generation
	writeAcceptanceFile(t, cfgPath, "hosts: [\n")
	time.Sleep(400 * time.Millisecond)
	if after := configStatus(t, baseURL).Generation; after != generation {
		t.Fatalf("generation = %d after invalid YAML, want %d", after, generation)
	}
	if got := httpGet(t, baseURL+"/connect/hosts", ""); !strings.Contains(got, "es2") {
		t.Fatalf("/connect/hosts after invalid YAML = %s, want the last-known-good hosts", got)
	}
}

func writeAcceptanceFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func freeTestPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func waitForStatus(t *testing.T, baseURL string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/config/status") //nolint:noctx // short-lived test request
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func waitForGeneration(t *testing.T, baseURL string, prev uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if configStatus(t, baseURL).Generation > prev {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("generation did not advance past %d within 10s", prev)
}

func configStatus(t *testing.T, baseURL string) domain.ConfigStatus {
	t.Helper()
	body := httpGet(t, baseURL+"/config/status", "")
	var env domain.Response
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v (body %q)", err, body)
	}
	var status domain.ConfigStatus
	if err := json.Unmarshal(env.Body, &status); err != nil {
		t.Fatalf("unmarshal config status: %v (body %q)", err, env.Body)
	}
	return status
}

func httpGet(t *testing.T, url, cookie string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

// noRedirectClient returns redirects to the caller: the login POST answers 302
// and the cookie must be read from that response, not from the followed GET.
var noRedirectClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// login posts the login form and returns the session cookie header value.
func login(t *testing.T, baseURL, user, password string) string {
	t.Helper()
	form := url.Values{"user": {user}, "password": {password}}
	resp, err := noRedirectClient.Post(baseURL+"/auth/login", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())) //nolint:noctx // short-lived test request
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookie {
			return c.Name + "=" + c.Value
		}
	}
	body, _ := io.ReadAll(resp.Body)
	t.Fatalf("login did not set the session cookie (status %d, body %s)", resp.StatusCode, body)
	return ""
}

func outboundGzip(t *testing.T, client *elastic.MultiClient, target string) {
	t.Helper()
	if _, err := client.Main(context.Background(), domain.ElasticServer{
		Host: domain.Host{Name: target},
	}); err != nil {
		t.Fatalf("outbound request: %v", err)
	}
}

func lastAcceptEncoding(mu *sync.Mutex, seen *[]string) string {
	mu.Lock()
	defer mu.Unlock()
	if len(*seen) == 0 {
		return ""
	}
	return (*seen)[len(*seen)-1]
}
