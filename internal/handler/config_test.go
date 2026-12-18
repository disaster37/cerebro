package handler

import (
	"encoding/json"
	"testing"

	hertzconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"

	"cerebro/internal/domain"
)

// TestConfigStatusHandler pins the {status, body} envelope and that a missing
// provider degrades to a zero (never panicking) status payload.
func TestConfigStatusHandler(t *testing.T) {
	cases := []struct {
		name     string
		provider ConfigStatusProvider
		want     domain.ConfigStatus
	}{
		{
			name:     "nil provider",
			provider: nil,
			want:     domain.ConfigStatus{},
		},
		{
			name: "populated provider",
			provider: staticConfigStatus{status: domain.ConfigStatus{
				Generation:      3,
				Digest:          "deadbeef",
				HostsCount:      2,
				ESGzip:          true,
				RestHistorySize: 25,
				AuthType:        "ldap",
				RestartPending:  []string{"basePath"},
			}},
			want: domain.ConfigStatus{
				Generation:      3,
				Digest:          "deadbeef",
				HostsCount:      2,
				ESGzip:          true,
				RestHistorySize: 25,
				AuthType:        "ldap",
				RestartPending:  []string{"basePath"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := route.NewEngine(hertzconfig.NewOptions(nil))
			h := &Handlers{Config: tc.provider}
			engine.GET("/config/status", h.ConfigStatus)

			res := ut.PerformRequest(engine, "GET", "/config/status", nil).Result()
			if res.StatusCode() != 200 {
				t.Fatalf("HTTP status = %d, want 200", res.StatusCode())
			}
			var env domain.Response
			if err := json.Unmarshal(res.Body(), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v (body %q)", err, res.Body())
			}
			if env.Status != 200 {
				t.Fatalf("envelope status = %d, want 200", env.Status)
			}
			var got domain.ConfigStatus
			if err := json.Unmarshal(env.Body, &got); err != nil {
				t.Fatalf("unmarshal status: %v (body %q)", err, env.Body)
			}
			if got.Generation != tc.want.Generation || got.Digest != tc.want.Digest ||
				got.HostsCount != tc.want.HostsCount || got.ESGzip != tc.want.ESGzip ||
				got.RestHistorySize != tc.want.RestHistorySize || got.AuthType != tc.want.AuthType {
				t.Errorf("status = %+v, want %+v", got, tc.want)
			}
			if len(got.RestartPending) != len(tc.want.RestartPending) {
				t.Fatalf("RestartPending = %#v, want %#v", got.RestartPending, tc.want.RestartPending)
			}
			for i := range tc.want.RestartPending {
				if got.RestartPending[i] != tc.want.RestartPending[i] {
					t.Fatalf("RestartPending = %#v, want %#v", got.RestartPending, tc.want.RestartPending)
				}
			}
		})
	}
}
