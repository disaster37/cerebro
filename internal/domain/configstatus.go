package domain

import "time"

// ConfigStatus is the public, secret-free view of the live configuration
// served by GET /config/status. RestartPending names the fields that changed
// but cannot be applied without a restart (names only, never values).
type ConfigStatus struct {
	Generation      uint64    `json:"generation"`
	Digest          string    `json:"digest"` // hex
	LoadedAt        time.Time `json:"loadedAt"`
	HostsCount      int       `json:"hostsCount"`
	ESGzip          bool      `json:"esGzip"`
	RestHistorySize int       `json:"restHistorySize"`
	AuthType        string    `json:"authType"`
	RestartPending  []string  `json:"restartPending,omitempty"`
}
