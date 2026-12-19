package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// DefaultSecret is the sample secret shipped in conf/application.yaml (also
// shipped by the original Scala cerebro). Deployments with auth enabled must
// replace it: it is public, and the session cookie HMAC is only as strong as
// this value.
const DefaultSecret = "ki:s:[[@=Ag?QI`W2jMwkY:eqvrJ]JqoJyi2axj3ZvOvOv^/KavOT4ViJSv?6YY4[N"

// MaxConfigBytes caps configuration files at 1 MiB (matching Kubernetes' 1 MiB
// ConfigMap limit) to prevent unbounded memory allocation on malformed inputs.
const MaxConfigBytes = 1 << 20

// Config holds the application configuration loaded from conf/application.yaml
// (or an explicit --config path) with environment variable overrides.
type Config struct {
	Secret string
	// SecretFile names a file whose contents replace Secret (unless
	// CEREBRO_SECRET is set, which always wins) — used to deliver the session
	// key from a volume-mounted Secret so rotation hot-reloads.
	SecretFile      string
	BasePath        string
	DataPath        string
	RestHistorySize int
	ESGzip          bool
	Auth            AuthConfig
	Hosts           []HostConfig
}

// AuthConfig holds the authentication type and settings.
type AuthConfig struct {
	Type     string
	Settings AuthSettings
}

// AuthSettings holds basic and LDAP authentication settings.
type AuthSettings struct {
	Username, Password string
	// PasswordFile and BindPWFile name files whose contents replace Password
	// and BindPW (unless BASIC_AUTH_PWD / LDAP_BIND_PWD are set).
	PasswordFile, BindPWFile          string
	URL, BaseDN, Method, UserTemplate string
	BindDN, BindPW                    string
	GroupSearch                       GroupSearchConfig
}

// GroupSearchConfig holds LDAP group membership search settings.
type GroupSearchConfig struct {
	BaseDN, UserAttr, UserAttrTemplate, Group string
}

// HostConfig is a single configured ES host entry.
type HostConfig struct {
	Host string
	Name string
	Type string  `yaml:"type"` // "", "elasticsearch" or "opensearch"; optional, auto-detected when empty
	Auth *ESAuth `yaml:"auth"`
	// mapstructure tag required: viper.UnmarshalKey matches dash-less field
	// names case-insensitively, so "headers-whitelist" would not bind without it.
	HeadersWhitelist []string `yaml:"headers-whitelist" mapstructure:"headers-whitelist"`
}

// ESAuth mirrors domain.ESAuth for config parsing.
type ESAuth struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// NewConfig loads conf/application.yaml (or the given path) with env overrides.
func NewConfig(path string) (*Config, error) {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("resolve config path %s: %w", path, err)
	}
	raw, err := readConfigFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", absPath, err)
	}
	cfg, _, err := parseConfigBytes(raw, filepath.Dir(absPath))
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", absPath, err)
	}
	return cfg, nil
}

// readConfigFile reads path in a single open/read (no TOCTOU window across
// atomic symlink swaps), capped at MaxConfigBytes.
func readConfigFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxConfigBytes {
		return nil, fmt.Errorf("config %s exceeds max size (%d bytes)", path, MaxConfigBytes)
	}
	return data, nil
}

// parseConfigBytes parses raw YAML into a Config using an isolated viper
// instance so reloads never share mutable state with the running snapshot.
// Credential file references are resolved against dir (the config file's
// directory) so they follow kubelet's ..data symlink swaps. The returned file
// refs carry the exact bytes each credential file was read from, so the
// Manager can digest the same bytes that produced the parsed values.
func parseConfigBytes(raw []byte, dir string) (*Config, []fileRef, error) {
	if len(bytes.TrimSpace(raw)) > 0 {
		var root map[string]any
		if err := yaml.Unmarshal(raw, &root); err != nil {
			return nil, nil, fmt.Errorf("config root must be a YAML mapping: %w", err)
		}
	}

	v := viper.New()
	v.SetConfigType("yaml")
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// Explicit env bindings (see plan §3.2).
	bindings := map[string]string{
		"secret":                                        "CEREBRO_SECRET",
		"secretFile":                                    "CEREBRO_SECRET_FILE",
		"auth.type":                                     "AUTH_TYPE",
		"auth.settings.username":                        "BASIC_AUTH_USER",
		"auth.settings.password":                        "BASIC_AUTH_PWD",
		"auth.settings.password-file":                   "BASIC_AUTH_PWD_FILE",
		"auth.settings.url":                             "LDAP_URL",
		"auth.settings.base-dn":                         "LDAP_BASE_DN",
		"auth.settings.method":                          "LDAP_METHOD",
		"auth.settings.user-template":                   "LDAP_USER_TEMPLATE",
		"auth.settings.bind-dn":                         "LDAP_BIND_DN",
		"auth.settings.bind-pw":                         "LDAP_BIND_PWD",
		"auth.settings.bind-pw-file":                    "LDAP_BIND_PWD_FILE",
		"auth.settings.group-search.base-dn":            "LDAP_GROUP_BASE_DN",
		"auth.settings.group-search.user-attr":          "LDAP_USER_ATTR",
		"auth.settings.group-search.user-attr-template": "LDAP_USER_ATTR_TEMPLATE",
		"auth.settings.group-search.group":              "LDAP_GROUP",
	}
	for key, env := range bindings {
		if err := v.BindEnv(key, env); err != nil {
			return nil, nil, fmt.Errorf("bind env %s: %w", env, err)
		}
	}

	if err := v.ReadConfig(bytes.NewReader(raw)); err != nil {
		return nil, nil, fmt.Errorf("read config: %w", err)
	}

	cfg := &Config{
		Secret:          v.GetString("secret"),
		SecretFile:      v.GetString("secretFile"),
		BasePath:        v.GetString("basePath"),
		DataPath:        v.GetString("data.path"),
		RestHistorySize: v.GetInt("rest.history.size"),
		ESGzip:          v.GetBool("es.gzip"),
		Auth: AuthConfig{
			Type: v.GetString("auth.type"),
			Settings: AuthSettings{
				Username:     v.GetString("auth.settings.username"),
				Password:     v.GetString("auth.settings.password"),
				PasswordFile: v.GetString("auth.settings.password-file"),
				URL:          v.GetString("auth.settings.url"),
				BaseDN:       v.GetString("auth.settings.base-dn"),
				Method:       v.GetString("auth.settings.method"),
				UserTemplate: v.GetString("auth.settings.user-template"),
				BindDN:       v.GetString("auth.settings.bind-dn"),
				BindPW:       v.GetString("auth.settings.bind-pw"),
				BindPWFile:   v.GetString("auth.settings.bind-pw-file"),
				GroupSearch: GroupSearchConfig{
					BaseDN:           v.GetString("auth.settings.group-search.base-dn"),
					UserAttr:         v.GetString("auth.settings.group-search.user-attr"),
					UserAttrTemplate: v.GetString("auth.settings.group-search.user-attr-template"),
					Group:            v.GetString("auth.settings.group-search.group"),
				},
			},
		},
	}

	if err := v.UnmarshalKey("hosts", &cfg.Hosts); err != nil {
		return nil, nil, fmt.Errorf("unmarshal hosts: %w", err)
	}

	refs, err := cfg.resolveCredentialFiles(dir)
	if err != nil {
		return nil, nil, err
	}

	return cfg, refs, nil
}

// fileRef is a credential file resolved during parsing: the resolved path
// and the exact bytes read from it. The Manager digests these bytes so a
// snapshot's digest always describes the same file contents that produced
// its values.
type fileRef struct {
	path    string
	content []byte
}

// resolveCredentialFiles replaces the inline credential values with the
// contents of their *File counterparts, reading every referenced file at
// most once. An env-delivered credential always wins (viper precedence:
// CLI > env > file), so a file reference is inert — and not read at all —
// when its env var is set.
func (c *Config) resolveCredentialFiles(dir string) ([]fileRef, error) {
	refs := []struct {
		file, guardEnv string
		dst            *string
	}{
		{c.SecretFile, "CEREBRO_SECRET", &c.Secret},
		{c.Auth.Settings.PasswordFile, "BASIC_AUTH_PWD", &c.Auth.Settings.Password},
		{c.Auth.Settings.BindPWFile, "LDAP_BIND_PWD", &c.Auth.Settings.BindPW},
	}
	resolved := make([]fileRef, 0, len(refs))
	seen := make(map[string][]byte, len(refs))
	for _, ref := range refs {
		if ref.file == "" || envSet(ref.guardEnv) {
			continue
		}
		full := resolvePath(dir, ref.file)
		content, ok := seen[full]
		if !ok {
			var err error
			content, err = readConfigFile(full)
			if err != nil {
				return nil, fmt.Errorf("read credential file %s: %w", full, err)
			}
			seen[full] = content
			resolved = append(resolved, fileRef{path: full, content: content})
		}
		// Trailing newline is an editor/echo artifact, not part of the secret.
		*ref.dst = strings.TrimRight(string(content), "\r\n")
	}
	return resolved, nil
}

// resolvePath resolves p against dir, leaving absolute paths untouched.
func resolvePath(dir, p string) string {
	if filepath.IsAbs(p) || dir == "" {
		return p
	}
	return filepath.Join(dir, p)
}

// envSet reports whether the environment variable is present (even if empty):
// an explicitly configured env credential is authoritative.
func envSet(env string) bool {
	_, ok := os.LookupEnv(env)
	return ok
}

// restartOnlyDiff returns the names of restart-only fields that changed
// between prev and next. Values are never included.
//
// secret, es.gzip, rest.history.size and auth.settings are reloadable (applied
// live through Manager providers) so they are deliberately absent here.
func restartOnlyDiff(prev, next *Config) []string {
	if prev == nil || next == nil {
		return nil
	}

	fields := make([]string, 0, 3)
	if prev.BasePath != next.BasePath {
		fields = append(fields, "basePath")
	}
	if prev.DataPath != next.DataPath {
		fields = append(fields, "data.path")
	}
	if prev.Auth.Type != next.Auth.Type {
		fields = append(fields, "auth.type")
	}
	return fields
}
