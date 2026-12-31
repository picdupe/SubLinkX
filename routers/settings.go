package routers

import (
	"sublink/api"
	"sublink/middlewares"

	"github.com/gin-gonic/gin"
)

func Settings(r *gin.Engine) {
	group := r.Group("/api/v1/admin/settings")
	group.Use(middlewares.RequireAdmin)
	group.GET("/upstream-proxy", api.GetUpstreamProxy)
	group.PUT("/upstream-proxy", api.UpdateUpstreamProxy)
	group.POST("/upstream-proxy/test", api.TestUpstreamProxy)
}
