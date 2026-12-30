package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"sublink/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func resolveXPanelEnableWrite(ctx context.Context, binding *models.SubscriptionClientBinding) error {
	if !binding.EnableWritePending {
		return nil
	}
	client, err := xPanelGetClient(ctx, *binding)
	if err != nil {
		return err
	}
	var actual *bool
	if json.Unmarshal(client["enable"], &actual) != nil || actual == nil || *actual != binding.EnableWriteValue {
		return errors.New("X-Panel enable update is unconfirmed; waiting for the remote result")
	}
	if err := confirmXPanelEnableWrite(*binding); err != nil {
		return err
	}
	return models.DB.Where("uuid = ?", binding.UUID).First(binding).Error
}

// A timed-out update may still be applied by the panel. Persist the intent
// before sending and only read its result until it is resolved.
func setXPanelClientEnabled(ctx context.Context, binding models.SubscriptionClientBinding, enabled bool, allowed func() bool) error {
	var saved models.SubscriptionClientBinding
	if err := models.DB.Where("uuid = ?", binding.UUID).First(&saved).Error; err != nil {
		return err
	}
	client, err := xPanelGetClient(ctx, saved)
	if err != nil {
		return err
	}
	var current *bool
	if err := json.Unmarshal(client["enable"], &current); err != nil || current == nil {
		return errors.New("X-Panel did not report the client enable flag")
	}
	if saved.EnableWritePending {
		if *current != saved.EnableWriteValue {
			return errors.New("X-Panel enable update is unconfirmed; waiting for the remote result")
		}
		if err := confirmXPanelEnableWrite(saved); err != nil {
			return err
		}
	}
	if *current == enabled {
		return nil
	}
	if saved.ExpiryWritePending || saved.ProvisionWritePending || saved.RenameState == renameSent {
		return errors.New("X-Panel client update is waiting for another write to be confirmed")
	}
	attempt := saved.EnableWriteAttempt + 1
	claim := models.DB.Model(&saved).
		Where("COALESCE(enable_write_pending, 0) = 0 AND COALESCE(enable_write_attempt, 0) = ? AND COALESCE(expiry_write_pending, 0) = 0 AND COALESCE(provision_write_pending, 0) = 0 AND COALESCE(rename_state, '') <> ?", saved.EnableWriteAttempt, renameSent).
		Updates(map[string]any{"enable_write_pending": true, "enable_write_value": enabled,
			"enable_write_attempt": attempt, "enable_write_sent_at": time.Now().Unix()})
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected != 1 {
		return errors.New("X-Panel enable update was already claimed")
	}
	client["enable"], _ = json.Marshal(enabled)
	sent := false
	writeErr := xPanelSaveClientChecked(ctx, saved, "/updateClient/"+url.PathEscape(saved.UUID), client, false, func() bool {
		if allowed != nil && !allowed() {
			return false
		}
		sent = true
		return true
	})
	if !sent {
		clear := models.DB.Model(&saved).Where("enable_write_pending = ? AND enable_write_attempt = ?", true, attempt).
			Update("enable_write_pending", false)
		return errors.Join(writeErr, clear.Error)
	}
	// Never replay a write on a session error or a lost response.
	remote, readErr := xPanelGetClient(ctx, saved)
	if readErr == nil {
		var actual *bool
		if json.Unmarshal(remote["enable"], &actual) == nil && actual != nil {
			saved.EnableWriteAttempt = attempt
			if *actual == enabled {
				return confirmXPanelEnableWrite(saved)
			}
			// A panel with native expiry enforcement may accept the request but
			// normalize enable=false after the deadline. Only resolve this when
			// the write itself was acknowledged, never after a timeout.
			if enabled && !*actual && writeErr == nil {
				var quota models.SubscriptionQuota
				if err := models.DB.First(&quota, "subscription_id = ?", saved.SubscriptionID).Error; err == nil && quotaExpired(quota, time.Now()) {
					return errors.Join(errors.New("subscription expired before X-Panel enabled the client"), confirmXPanelEnableWrite(saved))
				}
			}
		}
	}
	return errors.Join(writeErr, readErr, errors.New("X-Panel enable update is unconfirmed"))
}

func confirmXPanelEnableWrite(binding models.SubscriptionClientBinding) error {
	result := models.DB.Model(&models.SubscriptionClientBinding{}).
		Where("uuid = ? AND enable_write_pending = ? AND enable_write_attempt = ?", binding.UUID, true, binding.EnableWriteAttempt).
		Updates(map[string]any{"enable_write_pending": false, "restart_pending": true, "config_revision": gorm.Expr("config_revision + 1")})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("X-Panel enable update state changed")
	}
	return nil
}

// Recovery is explicit because a previously timed-out request can arrive late.
func RecoverPanelEnableWrite(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	uuid := c.Param("uuid")
	var input struct {
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || id <= 0 || !clientUUID.MatchString(uuid) || c.ShouldBindJSON(&input) != nil || input.Attempt == nil {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid enable recovery request"})
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ? AND uuid = ? AND inbound_id > 0", id, uuid).First(&binding).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if !binding.EnableWritePending || binding.EnableWriteAttempt != *input.Attempt || time.Now().Unix()-binding.EnableWriteSentAt < 60 {
		c.JSON(http.StatusConflict, gin.H{"msg": "This enable update is no longer eligible for recovery"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	client, err := xPanelGetClient(ctx, binding)
	var actual *bool
	if err != nil || json.Unmarshal(client["enable"], &actual) != nil || actual == nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": fmt.Sprintf("Cannot confirm X-Panel client state: %v", err)})
		return
	}
	if *actual == binding.EnableWriteValue {
		err = confirmXPanelEnableWrite(binding)
	} else {
		result := models.DB.Model(&binding).Where("enable_write_pending = ? AND enable_write_attempt = ?", true, *input.Attempt).
			Updates(map[string]any{"enable_write_pending": false, "restart_pending": true, "config_revision": gorm.Expr("config_revision + 1")})
		err = result.Error
		if err == nil && result.RowsAffected != 1 {
			err = errors.New("X-Panel enable update state changed")
		}
	}
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
