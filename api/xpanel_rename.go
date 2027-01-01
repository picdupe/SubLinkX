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

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"sublink/models"
)

const (
	renameReady    = "ready"
	renameSent     = "sent"
	renameRejected = "rejected"
)

func renameLegacyXPanelClients(ctx context.Context, id int, clients []models.SubscriptionClientBinding) error {
	var legacy []models.SubscriptionClientBinding
	for _, client := range clients {
		if client.InboundID > 0 && !client.ProvisionPending && !client.Blocked &&
			!client.RestartPending && client.RestartBatchID == 0 && client.PendingEmail == "" &&
			client.Email == "sublinkx-"+client.UUID {
			legacy = append(legacy, client)
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	views, err := describeQuotaClients(id, legacy)
	if err != nil {
		return err
	}
	var result error
	for _, view := range views {
		if view.NodeName == "" || (view.RelayRouteID != 0 && view.RouteName == "") {
			continue
		}
		client := view.SubscriptionClientBinding
		state, err := xPanelGetClient(ctx, client)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		var enabled bool
		if json.Unmarshal(state["enable"], &enabled) != nil || !enabled {
			continue
		}
		record, err := xPanelTrafficRecordByEmail(ctx, client, client.Email)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if record.ID <= 0 {
			result = errors.Join(result, errors.New("X-Panel did not provide a stable traffic record ID"))
			continue
		}
		target := xPanelClientIdentifier(models.Node{Name: view.NodeName}, view.RelayRouteID, view.RouteName, client.UUID)
		applyPanelTraffic(&client, record.panelTraffic)
		updated, err := saveRenameTraffic(client.SubscriptionID, time.Now, func(tx *gorm.DB, quota models.SubscriptionQuota) *gorm.DB {
			updates := panelTrafficUpdates(client)
			addLegacyCycleBaseline(updates, quota)
			updates["pending_email"], updates["rename_state"], updates["rename_error"] = target, renameReady, ""
			updates["rename_traffic_id"], updates["rename_all_time"] = record.ID, record.AllTime
			updates["rename_upload"], updates["rename_download"] = record.Up, record.Down
			return tx.Model(&client).Where("email = ? AND COALESCE(pending_email, '') = ''", client.Email).
				Updates(updates)
		})
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if !updated {
			continue
		}
		client.PendingEmail, client.RenameTrafficID, client.RenameAllTime = target, record.ID, record.AllTime
		client.RenameState = renameReady
		client.RenameUpload, client.RenameDownload = record.Up, record.Down
		result = errors.Join(result, completeXPanelClientRename(ctx, &client))
	}
	return result
}

func completeXPanelClientRename(ctx context.Context, binding *models.SubscriptionClientBinding) error {
	return completeXPanelClientRenameWithClock(ctx, binding, time.Now)
}

func completeXPanelClientRenameWithClock(ctx context.Context, binding *models.SubscriptionClientBinding, now func() time.Time) (resultErr error) {
	defer func() {
		if resultErr != nil && binding.RenameError != resultErr.Error() {
			update := models.DB.Model(binding).Where("pending_email = ? AND COALESCE(rename_state, '') = ? AND rename_attempt = ?", binding.PendingEmail, binding.RenameState, binding.RenameAttempt).
				Update("rename_error", resultErr.Error())
			resultErr = errors.Join(resultErr, update.Error)
		}
	}()
	state, err := xPanelFindClient(ctx, *binding)
	if err != nil {
		return err
	}
	var email string
	_ = json.Unmarshal(state["email"], &email)
	var writeErr error
	switch email {
	case binding.Email:
		if binding.RenameState == renameRejected {
			if binding.RenameError != "" {
				return errors.New(binding.RenameError)
			}
			return errors.New("X-Panel rejected the rename; review the target identifier and retry explicitly")
		}
		if binding.RenameState != renameReady {
			return errors.New("X-Panel still reports the old identifier; the previous rename result is uncertain")
		}
		var pendingExpiry int64
		if err := models.DB.Model(&models.SubscriptionClientBinding{}).
			Where("uuid = ? AND expiry_write_pending = ?", binding.UUID, true).Count(&pendingExpiry).Error; err != nil {
			return err
		}
		if pendingExpiry != 0 {
			return errors.New("X-Panel rename is waiting for expiry write confirmation")
		}
		attempt := binding.RenameAttempt + 1
		claim := models.DB.Model(binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ? AND COALESCE(enable_write_pending, 0) = 0 AND COALESCE(expiry_write_pending, 0) = 0 AND COALESCE(provision_write_pending, 0) = 0", binding.PendingEmail, renameReady, binding.RenameAttempt).
			Updates(map[string]any{"rename_state": renameSent, "rename_attempt": attempt})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return errors.New("X-Panel rename attempt was already claimed")
		}
		binding.RenameState, binding.RenameAttempt = renameSent, attempt
		// Keep the UUID, enable flag, limits and every other setting intact.
		state["email"], _ = json.Marshal(binding.PendingEmail)
		var enabled *bool
		_ = json.Unmarshal(state["enable"], &enabled)
		var guardErr error
		dispatchReady := false
		writeErr = xPanelSaveClientChecked(ctx, *binding, "/updateClient/"+url.PathEscape(binding.UUID), state, false, func() bool {
			if enabled != nil && !*enabled {
				dispatchReady = true
				return true
			}
			var quota models.SubscriptionQuota
			err := models.DB.First(&quota, binding.SubscriptionID).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				guardErr = err
			} else if quotaExpired(quota, now()) {
				guardErr = errors.New("X-Panel rename postponed because the subscription expired")
			}
			dispatchReady = guardErr == nil
			return dispatchReady
		})
		if guardErr == nil && errors.Is(writeErr, errXPanelWritePrevented) {
			guardErr = writeErr
		}
		if !dispatchReady {
			// The request was stopped before sending, so it can be attempted again.
			reset := models.DB.Model(binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameSent, attempt).
				Update("rename_state", renameReady)
			if reset.Error == nil && reset.RowsAffected == 1 {
				binding.RenameState = renameReady
			}
			return errors.Join(writeErr, guardErr, reset.Error)
		}
		if errors.Is(writeErr, errXPanelRejected) {
			rejected := models.DB.Model(binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameSent, binding.RenameAttempt).Update("rename_state", renameRejected)
			if rejected.Error == nil && rejected.RowsAffected == 1 {
				binding.RenameState = renameRejected
			}
			return errors.Join(fmt.Errorf("X-Panel rejected the target identifier %q: %w", binding.PendingEmail, writeErr), rejected.Error)
		}
	case binding.PendingEmail:
		// The panel may already have committed the previous request.
	default:
		return errors.New("X-Panel client identity changed while renaming")
	}
	record, err := xPanelTrafficRecordByEmail(ctx, *binding, binding.PendingEmail)
	if err != nil {
		return errors.Join(writeErr, err)
	}
	lastUp, lastDown := binding.Upload, binding.Download
	if binding.PanelSampleInitialized {
		lastUp, lastDown = binding.LastPanelUpload, binding.LastPanelDownload
	}
	minUpload := max(binding.RenameUpload, lastUp)
	minDownload := max(binding.RenameDownload, lastDown)
	if record.ID != binding.RenameTrafficID || record.AllTime < binding.RenameAllTime ||
		record.Up < minUpload || record.Down < minDownload {
		return fmt.Errorf("X-Panel traffic verification failed: record ID %d (expected %d), upload %d (minimum %d), download %d (minimum %d), lifetime %d (minimum %d)",
			record.ID, binding.RenameTrafficID, record.Up, minUpload, record.Down, minDownload, record.AllTime, binding.RenameAllTime)
	}
	verified := *binding
	verified.Email = binding.PendingEmail
	if _, err := xPanelGetClient(ctx, verified); err != nil {
		return err
	}
	applyPanelTraffic(binding, record.panelTraffic)
	updated, err := saveRenameTraffic(binding.SubscriptionID, now, func(tx *gorm.DB, quota models.SubscriptionQuota) *gorm.DB {
		updates := panelTrafficUpdates(*binding)
		addLegacyCycleBaseline(updates, quota)
		updates["email"], updates["pending_email"], updates["rename_state"], updates["rename_error"] = verified.Email, "", "", ""
		updates["rename_traffic_id"], updates["rename_all_time"], updates["rename_upload"], updates["rename_download"] = 0, 0, 0, 0
		updates["config_revision"], updates["restart_pending"] = gorm.Expr("config_revision + 1"), true
		return tx.Model(binding).Where("email = ? AND pending_email = ? AND rename_attempt = ?", binding.Email, binding.PendingEmail, binding.RenameAttempt).
			Updates(updates)
	})
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("X-Panel rename state changed for client %s", binding.UUID)
	}
	binding.Email, binding.PendingEmail = verified.Email, ""
	binding.RenameState, binding.RenameError = "", ""
	return nil
}

// Persist the rollover and the rename sample atomically, in that order.
func saveRenameTraffic(id int, now func() time.Time, update func(*gorm.DB, models.SubscriptionQuota) *gorm.DB) (bool, error) {
	var updated bool
	err := models.DB.Transaction(func(tx *gorm.DB) error {
		var quota models.SubscriptionQuota
		err := tx.First(&quota, id).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil {
			if err := normalizeQuotaReset(tx, &quota); err != nil {
				return err
			}
		}
		at := now()
		if quota.NextResetAt > 0 && at.Unix() >= quota.NextResetAt {
			var clients []models.SubscriptionClientBinding
			if err := tx.Where("subscription_id = ?", id).Find(&clients).Error; err != nil {
				return err
			}
			if err := resetQuotaCycle(tx, &quota, clients, at); err != nil {
				return err
			}
		}
		result := update(tx, quota)
		updated = result.RowsAffected == 1
		return result.Error
	})
	return updated, err
}

func refreshBoundClientTraffic(ctx context.Context, binding *models.SubscriptionClientBinding, now func() time.Time) (panelTraffic, error) {
	if binding.PendingEmail != "" {
		if err := completeXPanelClientRenameWithClock(ctx, binding, now); err != nil {
			// A rejected rename leaves the old identity usable for accounting.
			traffic, readErr := readPanelTraffic(ctx, *binding)
			if readErr != nil {
				return panelTraffic{}, errors.Join(err, readErr)
			}
			return traffic, nil
		}
	}
	return readPanelTraffic(ctx, *binding)
}

func RecoverXPanelClientRename(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	uuid := c.Param("uuid")
	var input struct {
		Action  string  `json:"action"`
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || id <= 0 || !clientUUID.MatchString(uuid) || c.ShouldBindJSON(&input) != nil || input.Attempt == nil ||
		(input.Action != "confirm" && input.Action != "retry") {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid rename recovery request"})
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	err = models.DB.Where("subscription_id = ? AND uuid = ?", id, uuid).First(&binding).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && binding.PendingEmail == "") {
		c.JSON(http.StatusConflict, gin.H{"msg": "This client has no pending rename"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Could not load rename state"})
		return
	}
	if binding.RenameAttempt != *input.Attempt {
		c.JSON(http.StatusConflict, gin.H{"msg": "Rename attempt changed; reload before recovering"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if input.Action == "retry" {
		if binding.RenameState != renameRejected {
			c.JSON(http.StatusConflict, gin.H{"msg": "Only a confirmed rejection can be retried; check the remote result instead"})
			return
		}
		update := models.DB.Model(&binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameRejected, *input.Attempt).Update("rename_state", renameReady)
		if update.Error != nil || update.RowsAffected != 1 {
			c.JSON(http.StatusConflict, gin.H{"msg": "Rename state changed; reload before retrying"})
			return
		}
		binding.RenameState = renameReady
	} else if binding.RenameState == renameReady {
		c.JSON(http.StatusConflict, gin.H{"msg": "The rename has not been submitted yet"})
		return
	}
	if err := completeXPanelClientRename(ctx, &binding); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
