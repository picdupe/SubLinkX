package routers

import (
	"sublink/api"
	"sublink/middlewares"

	"github.com/gin-gonic/gin"
)

func Subcription(r *gin.Engine) {
	SubcriptionGroup := r.Group("/api/v1/subcription")
	SubcriptionGroup.Use(middlewares.RequireAdmin)
	{
		SubcriptionGroup.POST("/add", api.SubAdd)
		SubcriptionGroup.GET("/creation-status", api.SubCreationStatus)
		SubcriptionGroup.POST("/creation-cancel", api.SubCreationCancel)
		SubcriptionGroup.DELETE("/delete", api.SubDel)
		SubcriptionGroup.GET("/get", api.SubGet)
		SubcriptionGroup.POST("/update", api.SubUpdate)
		SubcriptionGroup.GET("/:id/token", api.SubGetToken)
		SubcriptionGroup.POST("/:id/token", api.SubRotateToken)
		SubcriptionGroup.GET("/:id/quota", api.SubscriptionQuotaGet)
		SubcriptionGroup.POST("/:id/quota/refresh", api.SubscriptionQuotaRefresh)
		SubcriptionGroup.POST("/:id/quota/clients/:uuid/rename/recover", api.RecoverXPanelClientRename)
		SubcriptionGroup.POST("/:id/quota/clients/:uuid/expiry/recover", api.RecoverPanelExpiryWrite)
		SubcriptionGroup.POST("/:id/quota/clients/:uuid/enable/recover", api.RecoverPanelEnableWrite)
		SubcriptionGroup.POST("/:id/quota/clients/:uuid/provision/recover", api.RecoverPanelProvisionWrite)
		SubcriptionGroup.POST("/:id/quota/restart/:batch/recover", api.RecoverXPanelRestart)
		SubcriptionGroup.PUT("/:id/quota", api.SubscriptionQuotaSet)
		SubcriptionGroup.POST("/:id/quota/clients", api.SubscriptionClientBind)
		SubcriptionGroup.PUT("/:id/quota/clients/:uuid", api.SubscriptionClientSetLimit)
		SubcriptionGroup.DELETE("/:id/quota/clients/:uuid", api.SubscriptionClientUnbind)
	}

}
