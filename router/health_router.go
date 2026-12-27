package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

// SetHealthRouter registers probes ahead of the web fallback and business middleware.
func SetHealthRouter(engine *gin.Engine) {
	probes := controller.NewHealthProbes()
	engine.Any("/livez", middleware.RouteTag("probe"), probes.Live)
	engine.Any("/readyz", middleware.RouteTag("probe"), probes.Ready)
}
