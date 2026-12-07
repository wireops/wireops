package routes

import (
	"net/http"

	"github.com/pocketbase/pocketbase/core"

	"github.com/wireops/wireops/internal/rbac"
)

func (rr routeRegistrar) registerRetentionPreviewRoute() {
	rr.r.GET("/api/custom/retention/preview", func(e *core.RequestEvent) error {
		if rr.scheduler == nil {
			return e.JSON(http.StatusServiceUnavailable, map[string]string{"error": "stack scheduler unavailable"})
		}
		report, err := rr.scheduler.PreviewRetention(e.Request.Context())
		if err != nil {
			return e.InternalServerError("could not preview stack retention", err)
		}
		return e.JSON(http.StatusOK, report)
	}).BindFunc(rbac.Require(rbac.CapManageSettings))
}
