package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/sirupsen/logrus"

	"cerebro/internal/domain"
	"cerebro/internal/service"
)

// HostResolver resolves a configured target host by name. Satisfied by
// *config.Hosts so handler does not import config.
type HostResolver interface {
	GetHost(name string) (domain.Host, bool)
	GetHostNames() []string
}

// SecretProvider returns the current session signing key. Satisfied by
// *config.Manager, so the key hot-reloads without handler importing config.
type SecretProvider interface {
	Secret() string
}

// ConfigStatusProvider reports the live configuration status. Satisfied by
// *config.Manager.
type ConfigStatusProvider interface {
	ConfigStatus() domain.ConfigStatus
}

// Handlers is the aggregate HTTP adapter: auth/host/session plumbing plus
// one field per feature service. The feature methods are one-liner
// delegations to the services via process.
type Handlers struct {
	Auth domain.AuthService // *auth.DynamicAuthService in production
	// Hosts, Secret and Config are live providers backed by *config.Manager,
	// so hosts, the session key and the status payload hot-reload.
	Hosts  HostResolver
	Secret SecretProvider
	Config ConfigStatusProvider
	Log    *logrus.Logger

	Connect         *service.ConnectService
	Overview        *service.OverviewService
	Nodes           *service.NodesService
	Navbar          *service.NavbarService
	Rest            *service.RestService
	Aliases         *service.AliasesService
	Analysis        *service.AnalysisService
	Cat             *service.CatService
	ClusterChanges  *service.ClusterChangesService
	ClusterSettings *service.ClusterSettingsService
	Commons         *service.CommonsService
	CreateIndex     *service.CreateIndexService
	IndexSettings   *service.IndexSettingsService
	Repositories    *service.RepositoriesService
	Snapshots       *service.SnapshotsService
	Templates       *service.TemplatesService
	Policies        *service.PoliciesService
	DataStreams     *service.DataStreamsService
}

// Processor is the uniform service-method signature: every service method
// wired through process is assignable to it, so handlers delegate with a
// plain method value (h.process(ctx, c, h.Xxx.SomeMethod)).
type Processor func(ctx context.Context, req domain.CerebroRequest) (domain.Response, error)

// process builds a domain.CerebroRequest from the HTTP request (session
// user, JSON body, resolved target host with per-request credentials and
// whitelisted headers), runs fn, and writes the {status, body} envelope.
func (h *Handlers) process(c context.Context, ctx *app.RequestContext, fn Processor) {
	var user *domain.User
	if u, ok := ctx.Get("user"); ok {
		user, _ = u.(*domain.User)
	}

	var body json.RawMessage
	if len(ctx.Request.Body()) > 0 {
		body = ctx.Request.Body()
	}

	hostName := extractField(body, "host")
	if hostName == "" {
		ctx.JSON(http.StatusOK, domain.ErrorResponse(400, "missing host"))
		return
	}

	targetHost, found := h.Hosts.GetHost(hostName)
	if !found {
		targetHost = domain.Host{Name: hostName}
	}

	reqUsername := extractField(body, "username")
	reqPassword := extractField(body, "password")
	if reqUsername != "" && reqPassword != "" {
		// Per-request credentials override the host auth. Assign a NEW struct:
		// targetHost.Auth aliases the shared Hosts registry entry, and mutating
		// it would leak these credentials into other requests (and race).
		targetHost.Auth = &domain.ESAuth{Username: reqUsername, Password: reqPassword}
	}

	var headers []domain.KeyValue
	for _, hname := range targetHost.HeadersWhitelist {
		if val := ctx.GetHeader(hname); len(val) > 0 {
			headers = append(headers, domain.KeyValue{Key: hname, Value: string(val)})
		}
	}

	trustCert := extractBool(body, "trustCertificate")
	if trustCert && h.Log != nil {
		h.Log.WithFields(logrus.Fields{
			"host":     domain.RedactHostURL(targetHost.Name),
			"endpoint": string(ctx.Path()),
		}).Warn("TLS certificate verification disabled for target cluster request (trustCertificate=true)")
	}

	target := domain.ElasticServer{
		Host:             targetHost,
		Headers:          headers,
		TrustCertificate: trustCert,
	}
	req := domain.CerebroRequest{Target: target, Body: body, User: user}

	resp, err := fn(c, req)
	if err != nil {
		switch e := err.(type) {
		case *domain.RequestFailedError:
			body, _ := json.Marshal(map[string]string{"error": e.Error()})
			ctx.JSON(http.StatusOK, domain.Response{Status: e.Status, Body: body})
			return
		case *domain.MissingRequiredParamError:
			ctx.JSON(http.StatusOK, domain.ErrorResponse(400, e.Error()))
			return
		default:
			h.Log.Errorf("Error processing request: %v", err)
			ctx.JSON(http.StatusOK, domain.ErrorResponse(500, err.Error()))
			return
		}
	}

	ctx.JSON(http.StatusOK, resp)
}

func extractField(body json.RawMessage, key string) string {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	v := m[key]
	var s string
	_ = json.Unmarshal(v, &s)
	return s
}

// extractBool extracts an optional boolean field from a JSON object body.
// Absent keys, null, non-boolean JSON types (strings like "true", numbers,
// objects, arrays), or malformed JSON all return false so TLS verification is
// never disabled by accident.
func extractBool(body json.RawMessage, key string) bool {
	if len(body) == 0 {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return false
	}
	v, ok := m[key]
	if !ok || len(v) == 0 {
		return false
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return false
	}
	return b
}
