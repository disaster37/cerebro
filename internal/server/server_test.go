package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/sirupsen/logrus"

	"cerebro/internal/auth"
	"cerebro/internal/config"
	"cerebro/internal/domain"
	"cerebro/internal/handler"
	"cerebro/internal/service"
)

// staticSecret is a SecretProvider stub for server tests.
type staticSecret string

func (s staticSecret) Secret() string { return string(s) }

// staticConfigStatus is a ConfigStatusProvider stub for server tests.
type staticConfigStatus struct{ status domain.ConfigStatus }

func (s staticConfigStatus) ConfigStatus() domain.ConfigStatus { return s.status }

// fakeElastic satisfies the ElasticClient interface for the two methods the
// navbar exercises; the embedded interface panics on anything else.
type fakeElastic struct {
	domain.ElasticClient
}

func (f *fakeElastic) ClusterHealth(ctx context.Context, t domain.ElasticServer) (*domain.Response, error) {
	return &domain.Response{Status: 200, Body: json.RawMessage(`{"cluster_name":"c","status":"green"}`)}, nil
}

func (f *fakeElastic) BackendInfo(ctx context.Context, t domain.ElasticServer) (domain.BackendInfo, error) {
	return domain.BackendInfo{Type: "elasticsearch", Version: "9.4.3"}, nil
}

// newServerEngine returns handlers + config for NewServer with the given
// auth type, in a temp CWD that contains a minimal SPA shell so
// ServeFileUncompressed("output/public/index.html") resolves.
func newServerEngine(t *testing.T, authType string) (*handler.Handlers, *config.Config) {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join("output", "public"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join("output", "public", "index.html"), []byte("<html>spa</html>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	for name, content := range map[string]string{
		"favicon.ico": "dummy-ico",
		"favicon.png": "dummy-png",
		"logo.svg":    "dummy-svg",
	} {
		if err := os.WriteFile(filepath.Join("output", "public", name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	cfg := &config.Config{
		Secret:   "server-test-secret",
		BasePath: "/",
		Auth: config.AuthConfig{
			Type:     authType,
			Settings: config.AuthSettings{Username: "u", Password: "p"},
		},
	}
	authSvc, err := auth.NewAuthService(cfg.Auth)
	if err != nil {
		t.Fatalf("NewAuthService: %v", err)
	}
	hosts, err := config.NewHosts([]config.HostConfig{
		{Host: "http://es:9200", Name: "test"},
	})
	if err != nil {
		t.Fatalf("NewHosts: %v", err)
	}
	h := &handler.Handlers{
		Auth:   authSvc,
		Hosts:  hosts,
		Navbar: service.NewNavbarService(&fakeElastic{}),
		Log:    logrus.New(),
		Secret: staticSecret(cfg.Secret),
		Config: staticConfigStatus{},
	}
	return h, cfg
}

func envelope(t *testing.T, body []byte) domain.Response {
	t.Helper()
	var env domain.Response
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v (body %q)", err, body)
	}
	return env
}

func sessionCookieValue(t *testing.T, res *protocol.Response) (string, bool) {
	t.Helper()
	ck := &protocol.Cookie{}
	ck.SetKey(auth.SessionCookie)
	if !res.Header.Cookie(ck) {
		return "", false
	}
	return string(ck.Value()), true
}

func TestServerAuthEnabled_APIBlockedWithoutSession(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	srv := NewServer(0, cfg, h)

	w := ut.PerformRequest(srv.Engine, "POST", "/navbar", &ut.Body{
		Body: strings.NewReader(`{"host":"test"}`),
		Len:  len(`{"host":"test"}`),
	})
	res := w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200 (envelope)", res.StatusCode())
	}
	env := envelope(t, res.Body())
	if env.Status != 303 || string(env.Body) != "null" {
		t.Errorf("envelope = {%d, %s}, want {303, null}", env.Status, env.Body)
	}
}

func TestServerAuthEnabled_BrowserNavigationRedirectsToLogin(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	srv := NewServer(0, cfg, h)

	// Deep link (SPA fallback) without a session -> 302 /login + redirect cookie.
	w := ut.PerformRequest(srv.Engine, "GET", "/overview", nil,
		ut.Header{Key: "Accept", Value: "text/html"})
	res := w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Fatalf("HTTP status = %d, want 302", res.StatusCode())
	}
	if loc := string(res.Header.Peek("Location")); loc != "/login" {
		t.Errorf("Location = %q, want /login", loc)
	}
	ck := &protocol.Cookie{}
	ck.SetKey(auth.RedirectCookie)
	if !res.Header.Cookie(ck) {
		t.Fatalf("redirect cookie not set")
	}
	// Hertz percent-encodes cookie values; browsers echo them back verbatim.
	v, err := url.QueryUnescape(string(ck.Value()))
	if err != nil {
		t.Fatalf("redirect cookie not percent-encoded: %q", ck.Value())
	}
	if v != "/overview" {
		t.Errorf("redirect cookie = %q, want /overview", v)
	}

	// GET / without a session -> 302 /login as well.
	w = ut.PerformRequest(srv.Engine, "GET", "/", nil,
		ut.Header{Key: "Accept", Value: "text/html"})
	res = w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Errorf("GET / HTTP status = %d, want 302", res.StatusCode())
	}
}

func TestServerAuthEnabled_PublicRoutesReachableWithoutSession(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	srv := NewServer(0, cfg, h)

	// Hosts list is pre-auth (connect screen).
	w := ut.PerformRequest(srv.Engine, "GET", "/connect/hosts", nil)
	res := w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET /connect/hosts HTTP status = %d, want 200", res.StatusCode())
	}
	if env := envelope(t, res.Body()); env.Status != 200 {
		t.Errorf("hosts envelope status = %d, want 200", env.Status)
	}

	// Login page renders the SPA shell (no auth redirect).
	w = ut.PerformRequest(srv.Engine, "GET", "/login", nil,
		ut.Header{Key: "Accept", Value: "text/html"})
	res = w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET /login HTTP status = %d, want 200", res.StatusCode())
	}
	if !strings.Contains(string(res.Body()), "spa") {
		t.Errorf("GET /login body = %q, want the SPA shell", res.Body())
	}

	// Static assets stay reachable without a session.
	for path, want := range map[string]string{
		"/favicon.ico": "dummy-ico",
		"/favicon.png": "dummy-png",
		"/logo.svg":    "dummy-svg",
	} {
		w = ut.PerformRequest(srv.Engine, "GET", path, nil)
		res = w.Result()
		if res.StatusCode() != http.StatusOK {
			t.Errorf("GET %s HTTP status = %d, want 200", path, res.StatusCode())
		}
		if got := string(res.Body()); got != want {
			t.Errorf("GET %s body = %q, want %q", path, got, want)
		}
	}

	// Logout is callable without a session.
	w = ut.PerformRequest(srv.Engine, "POST", "/auth/logout", nil)
	res = w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Errorf("POST /auth/logout HTTP status = %d, want 302", res.StatusCode())
	}
}

func TestServerAuthEnabled_LoginFlow(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	srv := NewServer(0, cfg, h)

	form := "user=u&password=p"
	w := ut.PerformRequest(srv.Engine, "POST", "/auth/login", &ut.Body{
		Body: strings.NewReader(form),
		Len:  len(form),
	}, ut.Header{Key: "Content-Type", Value: "application/x-www-form-urlencoded"})
	res := w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Fatalf("login HTTP status = %d, want 302", res.StatusCode())
	}
	cookie, ok := sessionCookieValue(t, res)
	if !ok || cookie == "" {
		t.Fatalf("session cookie not set after successful login")
	}

	// The session cookie unblocks the API and injects the username.
	w = ut.PerformRequest(srv.Engine, "POST", "/navbar", &ut.Body{
		Body: strings.NewReader(`{"host":"test"}`),
		Len:  len(`{"host":"test"}`),
	}, ut.Header{Key: "Cookie", Value: auth.SessionCookie + "=" + cookie})
	res = w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Fatalf("navbar HTTP status = %d, want 200", res.StatusCode())
	}
	env := envelope(t, res.Body())
	if env.Status != 200 {
		t.Fatalf("navbar envelope status = %d, want 200", env.Status)
	}
	if !strings.Contains(string(env.Body), `"username":"u"`) {
		t.Errorf("navbar body = %s, want username injected", env.Body)
	}

	// Wrong credentials: no session cookie, back to /login.
	bad := "user=u&password=wrong"
	w = ut.PerformRequest(srv.Engine, "POST", "/auth/login", &ut.Body{
		Body: strings.NewReader(bad),
		Len:  len(bad),
	}, ut.Header{Key: "Content-Type", Value: "application/x-www-form-urlencoded"})
	res = w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Fatalf("bad login HTTP status = %d, want 302", res.StatusCode())
	}
	if loc := string(res.Header.Peek("Location")); loc != "/login" {
		t.Errorf("bad login Location = %q, want /login", loc)
	}
	if _, ok := sessionCookieValue(t, res); ok {
		t.Errorf("session cookie must not be set on failed login")
	}
}

func TestServerAuthMe(t *testing.T) {
	authMe := func(t *testing.T, res *protocol.Response) handler.AuthMeResponse {
		t.Helper()
		if res.StatusCode() != http.StatusOK {
			t.Fatalf("HTTP status = %d, want 200", res.StatusCode())
		}
		env := envelope(t, res.Body())
		if env.Status != 200 {
			t.Fatalf("envelope status = %d, want 200", env.Status)
		}
		var body handler.AuthMeResponse
		if err := json.Unmarshal(env.Body, &body); err != nil {
			t.Fatalf("unmarshal auth/me body: %v (body %q)", err, env.Body)
		}
		return body
	}

	t.Run("auth disabled ignores cookies", func(t *testing.T) {
		h, cfg := newServerEngine(t, "")
		srv := NewServer(0, cfg, h)

		w := ut.PerformRequest(srv.Engine, "GET", "/auth/me", nil,
			ut.Header{Key: "Cookie", Value: auth.SessionCookie + "=whatever"})
		res := w.Result()
		body := authMe(t, res)
		if body.AuthEnabled {
			t.Error("authEnabled = true, want false")
		}
		if body.Username != "" {
			t.Errorf("username = %q, want empty", body.Username)
		}
	})

	t.Run("auth enabled unauthenticated", func(t *testing.T) {
		h, cfg := newServerEngine(t, "basic")
		srv := NewServer(0, cfg, h)

		w := ut.PerformRequest(srv.Engine, "GET", "/auth/me", nil)
		res := w.Result()
		body := authMe(t, res)
		if !body.AuthEnabled {
			t.Error("authEnabled = false, want true")
		}
		if body.Username != "" {
			t.Errorf("username = %q, want empty", body.Username)
		}
		if ck := res.Header.Peek("Set-Cookie"); len(ck) > 0 {
			t.Errorf("Set-Cookie = %q, want none (no RedirectCookie interference)", ck)
		}
	})

	t.Run("auth enabled with valid session", func(t *testing.T) {
		h, cfg := newServerEngine(t, "basic")
		srv := NewServer(0, cfg, h)

		form := "user=u&password=p"
		w := ut.PerformRequest(srv.Engine, "POST", "/auth/login", &ut.Body{
			Body: strings.NewReader(form),
			Len:  len(form),
		}, ut.Header{Key: "Content-Type", Value: "application/x-www-form-urlencoded"})
		cookie, ok := sessionCookieValue(t, w.Result())
		if !ok || cookie == "" {
			t.Fatal("session cookie not set after successful login")
		}

		w = ut.PerformRequest(srv.Engine, "GET", "/auth/me", nil,
			ut.Header{Key: "Cookie", Value: auth.SessionCookie + "=" + cookie})
		body := authMe(t, w.Result())
		if !body.AuthEnabled {
			t.Error("authEnabled = false, want true")
		}
		if body.Username != "u" {
			t.Errorf("username = %q, want u", body.Username)
		}
	})

	t.Run("auth enabled with forged cookie", func(t *testing.T) {
		h, cfg := newServerEngine(t, "basic")
		srv := NewServer(0, cfg, h)

		w := ut.PerformRequest(srv.Engine, "GET", "/auth/me", nil,
			ut.Header{Key: "Cookie", Value: auth.SessionCookie + "=forged"})
		body := authMe(t, w.Result())
		if !body.AuthEnabled {
			t.Error("authEnabled = false, want true")
		}
		if body.Username != "" {
			t.Errorf("username = %q, want empty for forged cookie", body.Username)
		}
	})
}

func TestServerAuthEnabled_PostLoginOpenRedirectBlocked(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	srv := NewServer(0, cfg, h)

	form := "user=u&password=p"
	w := ut.PerformRequest(srv.Engine, "POST", "/auth/login", &ut.Body{
		Body: strings.NewReader(form),
		Len:  len(form),
	},
		ut.Header{Key: "Content-Type", Value: "application/x-www-form-urlencoded"},
		// Attacker-influenceable redirect cookie (protocol-relative URL).
		ut.Header{Key: "Cookie", Value: auth.RedirectCookie + "=//evil.com"},
	)
	res := w.Result()
	if res.StatusCode() != http.StatusFound {
		t.Fatalf("login HTTP status = %d, want 302", res.StatusCode())
	}
	if loc := string(res.Header.Peek("Location")); loc != "/" {
		t.Errorf("post-login Location = %q, want / (open redirect blocked)", loc)
	}
}

func TestServerAuthDisabled_BehaviorUnchanged(t *testing.T) {
	h, cfg := newServerEngine(t, "")
	srv := NewServer(0, cfg, h)

	// API routes work without any session and without the 303 envelope.
	w := ut.PerformRequest(srv.Engine, "POST", "/navbar", &ut.Body{
		Body: strings.NewReader(`{"host":"test"}`),
		Len:  len(`{"host":"test"}`),
	})
	res := w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200", res.StatusCode())
	}
	env := envelope(t, res.Body())
	if env.Status != 200 {
		t.Errorf("envelope status = %d, want 200 (auth disabled)", env.Status)
	}
	if strings.Contains(string(env.Body), "username") {
		t.Errorf("navbar body = %s, want no username when auth disabled", env.Body)
	}

	// GET / serves the SPA directly (no redirect).
	w = ut.PerformRequest(srv.Engine, "GET", "/", nil,
		ut.Header{Key: "Accept", Value: "text/html"})
	res = w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET / HTTP status = %d, want 200", res.StatusCode())
	}
}

// TestServerStaticFilesServeWithoutGzipTempFiles guards against Hertz's
// transparent gzip cache: it writes "*.hertz.gz.tmp" next to the served file,
// which breaks on the read-only root filesystem used by the Helm/Kubernetes
// deployments. Static serving must work without any write access to the
// output directory, even when the client accepts gzip.
func TestServerStaticFilesServeWithoutGzipTempFiles(t *testing.T) {
	h, cfg := newServerEngine(t, "")
	srv := NewServer(0, cfg, h)

	// Drop write permission on the public dir to simulate the read-only
	// container root filesystem (no-op when tests run as root).
	publicDir := filepath.Join("output", "public")
	if err := os.MkdirAll(filepath.Join(publicDir, "_nuxt"), 0o755); err != nil {
		t.Fatalf("mkdir output/public/_nuxt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "_nuxt", "app.js"), []byte("js"), 0o644); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	if err := os.Chmod(publicDir, 0o555); err != nil {
		t.Fatalf("chmod output/public: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(publicDir, 0o755) })

	gzipHeader := ut.Header{Key: "Accept-Encoding", Value: "gzip"}

	// SPA shell on / (ApplicationIndex) with gzip requested.
	w := ut.PerformRequest(srv.Engine, "GET", "/", nil,
		ut.Header{Key: "Accept", Value: "text/html"}, gzipHeader)
	res := w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET / HTTP status = %d, want 200", res.StatusCode())
	}
	if !strings.Contains(string(res.Body()), "spa") {
		t.Errorf("GET / body = %q, want the SPA shell", res.Body())
	}

	// SPA fallback (NoRoute) with gzip requested.
	w = ut.PerformRequest(srv.Engine, "GET", "/overview", nil,
		ut.Header{Key: "Accept", Value: "text/html"}, gzipHeader)
	res = w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET /overview HTTP status = %d, want 200", res.StatusCode())
	}
	if !strings.Contains(string(res.Body()), "spa") {
		t.Errorf("GET /overview body = %q, want the SPA shell", res.Body())
	}

	// StaticFS routes with gzip requested: the original /public asset space and
	// the /_nuxt prefix referenced by the Nuxt-generated SPA shell.
	for path, want := range map[string]string{
		"/public/index.html":   "spa",
		"/public/_nuxt/app.js": "js",
		"/_nuxt/app.js":        "js",
	} {
		w = ut.PerformRequest(srv.Engine, "GET", path, nil, gzipHeader)
		res = w.Result()
		if res.StatusCode() != http.StatusOK {
			t.Errorf("GET %s HTTP status = %d, want 200", path, res.StatusCode())
			continue
		}
		if !strings.Contains(string(res.Body()), want) {
			t.Errorf("GET %s body = %q, want %q", path, res.Body(), want)
		}
	}

	// The same routes with auth enabled (AuthIndex serves the shell on /login).
	h2, cfg2 := newServerEngine(t, "basic")
	srv2 := NewServer(0, cfg2, h2)
	w = ut.PerformRequest(srv2.Engine, "GET", "/login", nil,
		ut.Header{Key: "Accept", Value: "text/html"}, gzipHeader)
	res = w.Result()
	if res.StatusCode() != http.StatusOK {
		t.Errorf("GET /login HTTP status = %d, want 200", res.StatusCode())
	}
	if !strings.Contains(string(res.Body()), "spa") {
		t.Errorf("GET /login body = %q, want the SPA shell", res.Body())
	}

	entries, err := os.ReadDir(publicDir)
	if err != nil {
		t.Fatalf("read output/public: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("unexpected gzip cache file %q created", e.Name())
		}
	}
}

// TestServerConfigStatusIsPublicAndSecretFree pins that GET /config/status is
// reachable without a session and exposes no credentials.
func TestServerConfigStatusIsPublicAndSecretFree(t *testing.T) {
	h, cfg := newServerEngine(t, "basic")
	h.Config = staticConfigStatus{status: domain.ConfigStatus{
		Generation:      7,
		Digest:          strings.Repeat("ab", 32),
		LoadedAt:        time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
		HostsCount:      2,
		ESGzip:          true,
		RestHistorySize: 25,
		AuthType:        "basic",
		RestartPending:  []string{"data.path"},
	}}
	srv := NewServer(0, cfg, h)

	res := ut.PerformRequest(srv.Engine, "GET", "/config/status", nil).Result()
	if res.StatusCode() != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200", res.StatusCode())
	}
	env := envelope(t, res.Body())
	if env.Status != 200 {
		t.Fatalf("envelope status = %d, want 200", env.Status)
	}
	var status domain.ConfigStatus
	if err := json.Unmarshal(env.Body, &status); err != nil {
		t.Fatalf("unmarshal config status: %v (body %q)", err, env.Body)
	}
	if status.Generation != 7 || status.HostsCount != 2 || status.RestHistorySize != 25 {
		t.Errorf("status = %+v, want generation 7, hosts 2, history 25", status)
	}
	if status.Digest != strings.Repeat("ab", 32) || !status.ESGzip || status.AuthType != "basic" {
		t.Errorf("status = %+v, want the configured digest/gzip/authType", status)
	}
	if len(status.RestartPending) != 1 || status.RestartPending[0] != "data.path" {
		t.Errorf("RestartPending = %#v, want [data.path]", status.RestartPending)
	}
	// No credential material may appear in the payload.
	body := string(env.Body)
	if strings.Contains(body, cfg.Secret) || strings.Contains(body, "secret") {
		t.Errorf("config status leaked credential material: %s", body)
	}
}
