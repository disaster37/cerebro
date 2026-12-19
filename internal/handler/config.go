package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"

	"cerebro/internal/domain"
)

// ConfigStatus serves GET /config/status: the live configuration generation,
// digest and reloadable values, plus the names of restart-pending fields. The
// payload is public (like /connect/hosts) and contains no secrets.
func (h *Handlers) ConfigStatus(ctx context.Context, c *app.RequestContext) {
	var status domain.ConfigStatus
	if h.Config != nil {
		status = h.Config.ConfigStatus()
	}
	body, err := json.Marshal(status)
	if err != nil {
		c.JSON(http.StatusOK, domain.ErrorResponse(500, err.Error()))
		return
	}
	c.JSON(http.StatusOK, domain.NewResponse(200, body))
}
