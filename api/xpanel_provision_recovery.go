package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"sublink/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func resolveXPanelProvisionWrite(ctx context.Context, binding *models.SubscriptionClientBinding) error {
	if !binding.ProvisionWritePending {
		return nil
	}
	client, err := xPanelFindClient(ctx, *binding)
	if err != nil {
		return err
	}
	var email string
	if json.Unmarshal(client["email"], &email) != nil || email != binding.Email {
		return errors.New("provisioned UUID belongs to a different X-Panel client")
	}
	if err := confirmXPanelProvision(*binding); err != nil {
		return err
	}
	return models.DB.Where("uuid = ?", binding.UUID).First(binding).Error
}

func confirmXPanelProvision(binding models.SubscriptionClientBinding) error {
	if !binding.ProvisionWritePending {
		return nil
	}
	result := models.DB.Model(&models.SubscriptionClientBinding{}).
		Where("uuid = ? AND provision_write_pending = ? AND provision_write_attempt = ?", binding.UUID, true, binding.ProvisionWriteAttempt).
		Updates(map[string]any{"provision_write_pending": false, "restart_pending": true, "config_revision": gorm.Expr("config_revision + 1")})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("X-Panel creation state changed")
	}
	return nil
}

func RecoverPanelProvisionWrite(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	uuid := c.Param("uuid")
	var input struct {
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || id <= 0 || !clientUUID.MatchString(uuid) || c.ShouldBindJSON(&input) != nil || input.Attempt == nil {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid creation recovery request"})
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ? AND uuid = ? AND inbound_id > 0", id, uuid).First(&binding).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if !binding.ProvisionWritePending || binding.ProvisionWriteAttempt != *input.Attempt || time.Now().Unix()-binding.ProvisionWriteSentAt < 60 {
		c.JSON(http.StatusConflict, gin.H{"msg": "This creation is no longer eligible for recovery"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	client, err := xPanelFindClient(ctx, binding)
	if err == nil {
		var email string
		if json.Unmarshal(client["email"], &email) != nil || email != binding.Email {
			c.JSON(http.StatusConflict, gin.H{"msg": "UUID belongs to a different X-Panel client"})
			return
		}
		err = confirmXPanelProvision(binding)
	} else if errors.Is(err, errXPanelClientMissing) {
		// The operator has verified the previous request can no longer arrive.
		result := models.DB.Model(&binding).Where("provision_write_pending = ? AND provision_write_attempt = ?", true, *input.Attempt).
			Update("provision_write_pending", false)
		err = result.Error
		if err == nil && result.RowsAffected != 1 {
			err = errors.New("X-Panel creation state changed")
		}
	}
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
