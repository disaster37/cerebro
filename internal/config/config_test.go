package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeYAML(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "application.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	return p
}

func TestNewHostsTypeNormalization(t *testing.T) {
	cfg := []HostConfig{
		{Host: "http://es:9200", Name: "es", Type: "opensearch"},
		{Host: "http://es2:9200", Name: "es2", Type: "OpenSearch"},
		{Host: "http://es3:9200", Name: "es3"}, // no type -> ""
	}
	hosts, err := NewHosts(cfg)
	if err != nil {
		t.Fatalf("NewHosts: %v", err)
	}
	if h, ok := hosts.GetHost("es"); !ok || h.Type != "opensearch" {
		t.Errorf("es type = %q, want opensearch", h.Type)
	}
	if h, ok := hosts.GetHost("es2"); !ok || h.Type != "opensearch" {
		t.Errorf("es2 type = %q, want opensearch (normalized)", h.Type)
	}
	if h, ok := hosts.GetHost("es3"); !ok || h.Type != "" {
		t.Errorf("es3 type = %q, want empty", h.Type)
	}
}

func TestNewHostsUnknownTypeErrors(t *testing.T) {
	cfg := []HostConfig{
		{Host: "http://es:9200", Name: "es", Type: "mysql"},
	}
	_, err := NewHosts(cfg)
	if err == nil {
		t.Fatal("expected error for unknown type, got nil")
	}
}

func TestNewHostsFallbackNameByURL(t *testing.T) {
	cfg := []HostConfig{
		{Host: "http://es:9200", Auth: &ESAuth{Username: "u", Password: "p"}},
	}
	hosts, err := NewHosts(cfg)
	if err != nil {
		t.Fatalf("NewHosts: %v", err)
	}
	h, ok := hosts.GetHost("http://es:9200")
	if !ok {
		t.Fatal("expected host keyed by URL")
	}
	if h.Name != "http://es:9200" {
		t.Errorf("Name = %q, want URL", h.Name)
	}
	if h.Auth == nil || h.Auth.Username != "u" || h.Auth.Password != "p" {
		t.Errorf("Auth = %+v, want u/p", h.Auth)
	}
}

func TestNewConfigLoadsHosts(t *testing.T) {
	yaml := `
secret: "s"
basePath: "/"
hosts:
  - host: "http://es:9200"
    name: "es"
    type: "opensearch"
`
	p := writeYAML(t, yaml)
	cfg, err := NewConfig(p)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	if len(cfg.Hosts) != 1 {
		t.Fatalf("hosts = %d, want 1", len(cfg.Hosts))
	}
	if cfg.Hosts[0].Type != "opensearch" {
		t.Errorf("type = %q, want opensearch", cfg.Hosts[0].Type)
	}
	hosts, err := NewHosts(cfg.Hosts)
	if err != nil {
		t.Fatalf("NewHosts: %v", err)
	}
	h, ok := hosts.GetHost("es")
	if !ok {
		t.Fatal("expected host 'es'")
	}
	if h.Type != "opensearch" {
		t.Errorf("Host.Type = %q, want opensearch", h.Type)
	}
}

func TestNewConfigSecretEnvOverride(t *testing.T) {
	yaml := `
secret: "file-secret"
basePath: "/"
`
	p := writeYAML(t, yaml)
	t.Setenv("CEREBRO_SECRET", "env-secret")
	cfg, err := NewConfig(p)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	if cfg.Secret != "env-secret" {
		t.Errorf("Secret = %q, want env-secret (env must override file)", cfg.Secret)
	}
}

func TestNewConfigLoadsHeadersWhitelist(t *testing.T) {
	yaml := `
secret: "s"
hosts:
  - host: "http://es:9200"
    name: "es"
    headers-whitelist: ["x-proxy-user", "x-other"]
`
	p := writeYAML(t, yaml)
	cfg, err := NewConfig(p)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	if len(cfg.Hosts) != 1 {
		t.Fatalf("hosts = %d, want 1", len(cfg.Hosts))
	}
	got := cfg.Hosts[0].HeadersWhitelist
	if len(got) != 2 || got[0] != "x-proxy-user" || got[1] != "x-other" {
		t.Errorf("HeadersWhitelist = %#v, want [x-proxy-user x-other]", got)
	}
}

func TestParseConfigResolvesCredentialFiles(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "session-key"), "file-secret\n")
	writeConfig(t, filepath.Join(dir, "basic-pw"), "basic-file-pw\r\n")
	writeConfig(t, filepath.Join(dir, "sub", "bind-pw"), "bind-file-pw")

	yaml := `
secretFile: "session-key"
auth:
  type: "basic"
  settings:
    password-file: "basic-pw"
    bind-pw-file: "sub/bind-pw"
`
	p := filepath.Join(dir, "application.yaml")
	writeConfig(t, p, yaml)
	cfg, refs, err := parseConfigBytes([]byte(yaml), dir)
	if err != nil {
		t.Fatalf("parseConfigBytes: %v", err)
	}
	if cfg.Secret != "file-secret" {
		t.Errorf("Secret = %q, want file-secret (trailing newline trimmed)", cfg.Secret)
	}
	if cfg.Auth.Settings.Password != "basic-file-pw" {
		t.Errorf("Password = %q, want basic-file-pw", cfg.Auth.Settings.Password)
	}
	if cfg.Auth.Settings.BindPW != "bind-file-pw" {
		t.Errorf("BindPW = %q, want bind-file-pw", cfg.Auth.Settings.BindPW)
	}
	if len(refs) != 3 {
		t.Errorf("resolved refs = %#v, want 3 (one per distinct credential file)", refs)
	}
}

// Two refs naming the same file must read it once, not twice: the digest
// covers each resolved file exactly once.
func TestParseConfigDedupesSharedCredentialFile(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "shared-pw"), "shared\n")
	cfg, refs, err := parseConfigBytes([]byte(`
secretFile: "shared-pw"
auth:
  settings:
    password-file: "shared-pw"
`), dir)
	if err != nil {
		t.Fatalf("parseConfigBytes: %v", err)
	}
	if cfg.Secret != "shared" || cfg.Auth.Settings.Password != "shared" {
		t.Errorf("Secret = %q, Password = %q, want both shared", cfg.Secret, cfg.Auth.Settings.Password)
	}
	if len(refs) != 1 {
		t.Errorf("refs = %#v, want 1 (shared path read once)", refs)
	}
}

func TestParseConfigAbsoluteCredentialFile(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(dir, "abs-key")
	writeConfig(t, abs, "abs-secret")
	p := filepath.Join(dir, "application.yaml")
	writeConfig(t, p, "secretFile: "+abs+"\n")
	cfg, err := NewConfig(p)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	if cfg.Secret != "abs-secret" {
		t.Errorf("Secret = %q, want abs-secret", cfg.Secret)
	}
}

func TestParseConfigCredentialFileEnvWins(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "session-key"), "file-secret")
	writeConfig(t, filepath.Join(dir, "basic-pw"), "file-basic-pw")
	writeConfig(t, filepath.Join(dir, "bind-pw"), "file-bind-pw")
	p := filepath.Join(dir, "application.yaml")
	writeConfig(t, p, `
secretFile: "session-key"
auth:
  settings:
    password-file: "basic-pw"
    bind-pw-file: "bind-pw"
`)
	t.Setenv("CEREBRO_SECRET", "env-secret")
	t.Setenv("BASIC_AUTH_PWD", "env-basic-pw")
	t.Setenv("LDAP_BIND_PWD", "env-bind-pw")

	cfg, err := NewConfig(p)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}
	if cfg.Secret != "env-secret" {
		t.Errorf("Secret = %q, want env-secret (env must win over the file ref)", cfg.Secret)
	}
	if cfg.Auth.Settings.Password != "env-basic-pw" {
		t.Errorf("Password = %q, want env-basic-pw", cfg.Auth.Settings.Password)
	}
	if cfg.Auth.Settings.BindPW != "env-bind-pw" {
		t.Errorf("BindPW = %q, want env-bind-pw", cfg.Auth.Settings.BindPW)
	}
}

func TestParseConfigCredentialFileErrors(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, filepath.Join(dir, "oversized"), strings.Repeat("a", MaxConfigBytes+1))
	cases := []struct {
		name string
		yaml string
	}{
		{"missing secret file", "secretFile: \"nope\"\n"},
		{"missing password file", "auth:\n  settings:\n    password-file: \"nope\"\n"},
		{"missing bind-pw file", "auth:\n  settings:\n    bind-pw-file: \"nope\"\n"},
		{"oversized secret file", "secretFile: \"oversized\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "application.yaml")
			writeConfig(t, p, tc.yaml)
			if _, err := NewConfig(p); err == nil {
				t.Fatal("expected error for unreadable/oversized credential file")
			}
		})
	}
}

func TestRestartOnlyDiff(t *testing.T) {
	base := &Config{
		BasePath:        "/",
		DataPath:        "/data/db",
		RestHistorySize: 50,
		ESGzip:          true,
		Secret:          "s",
		Auth: AuthConfig{
			Type:     "basic",
			Settings: AuthSettings{Username: "u", Password: "p"},
		},
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   []string
	}{
		{"no change", func(*Config) {}, nil},
		{"basePath", func(c *Config) { c.BasePath = "/cerebro" }, []string{"basePath"}},
		{"data.path", func(c *Config) { c.DataPath = "/data/other.db" }, []string{"data.path"}},
		{"auth.type", func(c *Config) { c.Auth.Type = "ldap" }, []string{"auth.type"}},
		{"reloadable fields only", func(c *Config) {
			c.Secret = "other"
			c.RestHistorySize = 10
			c.ESGzip = false
			c.Auth.Settings.Password = "other"
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := *base
			tc.mutate(&next)
			got := restartOnlyDiff(base, &next)
			if len(got) != len(tc.want) {
				t.Fatalf("restartOnlyDiff = %#v, want %#v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("restartOnlyDiff = %#v, want %#v", got, tc.want)
				}
			}
		})
	}
}

// TestRestartOnlyDiffNilPrev pins the startup case: no previous snapshot means
// no restart-required diff, so a process never exits 75 at startup no matter
// how its configuration differs from a previous run.
func TestRestartOnlyDiffNilPrev(t *testing.T) {
	next := &Config{BasePath: "/cerebro", DataPath: "/data/db", Auth: AuthConfig{Type: "ldap"}}
	if got := restartOnlyDiff(nil, next); len(got) != 0 {
		t.Fatalf("restartOnlyDiff(nil, next) = %#v, want empty", got)
	}
	if got := restartOnlyDiff(next, nil); len(got) != 0 {
		t.Fatalf("restartOnlyDiff(next, nil) = %#v, want empty", got)
	}
}

// TestEnvPrecedencePreventsRestartLoop proves the no-crash-loop argument for
// the exit-75 policy: when an environment variable overrides a
// restart-required field, editing that field in the file changes nothing at
// parse time on the next reload, so no diff (and no exit) is ever computed.
// With the env var unset the file is authoritative and the edited value
// produces exactly one diff.
func TestEnvPrecedencePreventsRestartLoop(t *testing.T) {
	type field struct {
		name    string
		env     string
		envVal  string
		fileA   string
		fileB   string
		get     func(*Config) string
		wantKey string
	}
	fields := []field{
		{
			name:    "basePath",
			env:     "BASEPATH", // AutomaticEnv + "." -> "_" replacer
			envVal:  "/from-env",
			fileA:   "basePath: \"/from-file-a\"\n",
			fileB:   "basePath: \"/from-file-b\"\n",
			get:     func(c *Config) string { return c.BasePath },
			wantKey: "basePath",
		},
		{
			name:    "data.path",
			env:     "DATA_PATH",
			envVal:  "/data/from-env.db",
			fileA:   "data:\n  path: /data/from-file-a.db\n",
			fileB:   "data:\n  path: /data/from-file-b.db\n",
			get:     func(c *Config) string { return c.DataPath },
			wantKey: "data.path",
		},
		{
			name:    "auth.type",
			env:     "AUTH_TYPE", // explicit BindEnv
			envVal:  "basic",
			fileA:   "auth:\n  type: \"ldap\"\n  settings:\n    url: ldap://directory:389\n",
			fileB:   "auth:\n  type: \"\"\n",
			get:     func(c *Config) string { return c.Auth.Type },
			wantKey: "auth.type",
		},
	}

	for _, f := range fields {
		t.Run(f.name+" env override suppresses the diff", func(t *testing.T) {
			t.Setenv(f.env, f.envVal)
			dir := t.TempDir()
			a, _, err := parseConfigBytes([]byte(f.fileA), dir)
			if err != nil {
				t.Fatalf("parse A: %v", err)
			}
			b, _, err := parseConfigBytes([]byte(f.fileB), dir)
			if err != nil {
				t.Fatalf("parse B: %v", err)
			}
			if got := f.get(a); got != f.envVal {
				t.Fatalf("parsed value = %q, want the env value %q", got, f.envVal)
			}
			if got := restartOnlyDiff(a, b); len(got) != 0 {
				t.Fatalf("restartOnlyDiff = %#v, want empty (the file edit is inert)", got)
			}
		})

		t.Run(f.name+" file change without env produces one diff", func(t *testing.T) {
			unsetEnv(t, f.env)
			dir := t.TempDir()
			a, _, err := parseConfigBytes([]byte(f.fileA), dir)
			if err != nil {
				t.Fatalf("parse A: %v", err)
			}
			b, _, err := parseConfigBytes([]byte(f.fileB), dir)
			if err != nil {
				t.Fatalf("parse B: %v", err)
			}
			got := restartOnlyDiff(a, b)
			if len(got) != 1 || got[0] != f.wantKey {
				t.Fatalf("restartOnlyDiff = %#v, want [%s]", got, f.wantKey)
			}
			// After the exit-75 restart the edited file is the startup baseline,
			// so the very same content yields no further diff: no loop.
			if again := restartOnlyDiff(b, b); len(again) != 0 {
				t.Fatalf("restartOnlyDiff(b, b) = %#v, want empty", again)
			}
		})
	}
}

// unsetEnv removes key for the duration of the test and restores the original
// value afterwards (t.Setenv cannot express "unset").
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	orig, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, orig)
			return
		}
		_ = os.Unsetenv(key)
	})
}
