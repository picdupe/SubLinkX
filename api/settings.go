package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"sublink/models"
	"sublink/utils"

	"github.com/gin-gonic/gin"
)

var upstreamProxyApplyMu sync.Mutex

func GetUpstreamProxy(c *gin.Context) {
	cfg := models.ReadConfig()
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"url": cfg.UpstreamProxyURL, "candidate": cfg.PendingUpstreamProxyURL}, "msg": "ok"})
}

func UpdateUpstreamProxy(c *gin.Context) {
	var req struct {
		URL string `json:"url"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "40000", "msg": "invalid request"})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if _, err := utils.ParseUpstreamProxy(req.URL); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "40000", "msg": err.Error()})
		return
	}
	if req.URL == "" {
		upstreamProxyApplyMu.Lock()
		defer upstreamProxyApplyMu.Unlock()
		if err := models.SetUpstreamProxyURL(""); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"code": "50000", "msg": "save proxy settings failed"})
			return
		}
		if err := utils.SetUpstreamProxy(""); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"code": "50000", "msg": "apply proxy settings failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"code": "00000", "msg": "ok"})
		return
	}
	upstreamProxyApplyMu.Lock()
	defer upstreamProxyApplyMu.Unlock()
	if err := models.SetPendingUpstreamProxyURL(req.URL); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "50000", "msg": "save proxy settings failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "msg": "ok"})
}

func TestUpstreamProxy(c *gin.Context) {
	var req struct {
		URL            string `json:"url"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "40000", "msg": "invalid request"})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if _, err := utils.ParseUpstreamProxy(req.URL); err != nil || req.URL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": "40000", "msg": "invalid proxy URL"})
		return
	}
	if req.TimeoutSeconds < 1 {
		req.TimeoutSeconds = 30
	}
	if req.TimeoutSeconds > 60 {
		req.TimeoutSeconds = 60
	}
	upstreamProxyApplyMu.Lock()
	defer upstreamProxyApplyMu.Unlock()
	if models.ReadConfig().PendingUpstreamProxyURL != req.URL {
		c.JSON(http.StatusConflict, gin.H{"code": "40900", "msg": "proxy settings changed during the test; test again"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()
	ip, elapsed, err := utils.TestUpstreamProxy(ctx, req.URL)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"success": false, "message": err.Error(), "elapsed_ms": elapsed.Milliseconds()}, "msg": "ok"})
		return
	}
	activated, err := models.ActivatePendingUpstreamProxyURL(req.URL)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "50000", "msg": "save proxy settings failed"})
		return
	}
	if !activated {
		c.JSON(http.StatusConflict, gin.H{"code": "40900", "msg": "proxy settings changed during the test; test again"})
		return
	}
	if err := utils.SetUpstreamProxy(req.URL); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "50000", "msg": "apply proxy settings failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"success": true, "ip": ip, "elapsed_ms": elapsed.Milliseconds()}, "msg": "ok"})
}
