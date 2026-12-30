package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sublink/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	restartQueued         = "queued"
	restartSending        = "sending"
	restartConfirm        = "confirm"
	restartRecoveryDelay  = 60 * time.Second
	restartRequestTimeout = 35 * time.Second
)

func monitorXPanelRestarts() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := queueXPanelRestarts(); err != nil {
			log.Printf("queue X-Panel restarts: %v", err)
		}
		var batches []models.XPanelRestartBatch
		if err := models.DB.Where("state IN ?", []string{restartQueued, restartConfirm}).Order("id").Find(&batches).Error; err != nil {
			log.Printf("load X-Panel restart batches: %v", err)
		} else {
			var group sync.WaitGroup
			workers := make(chan struct{}, 4)
			for _, batch := range batches {
				workers <- struct{}{}
				group.Add(1)
				go func(batch models.XPanelRestartBatch) {
					defer group.Done()
					defer func() { <-workers }()
					if err := processXPanelRestart(context.Background(), batch); err != nil {
						log.Printf("X-Panel restart batch %d: %v", batch.ID, err)
					}
				}(batch)
			}
			group.Wait()
		}
		<-ticker.C
	}
}

func queueXPanelRestarts() error {
	var pending []models.SubscriptionClientBinding
	if err := models.DB.Where("restart_pending = ? AND COALESCE(restart_batch_id, 0) = 0", true).Find(&pending).Error; err != nil {
		return err
	}
	panels := make(map[string][]string)
	for _, client := range pending {
		panel := strings.TrimRight(client.PanelURL, "/")
		panels[panel] = append(panels[panel], client.UUID)
	}
	var result error
	for panel, ids := range panels {
		err := models.DB.Transaction(func(tx *gorm.DB) error {
			var batch models.XPanelRestartBatch
			lookup := tx.Where("panel_url = ?", panel).Limit(1).Find(&batch)
			if lookup.Error != nil {
				return lookup.Error
			}
			if lookup.RowsAffected == 0 {
				batch = models.XPanelRestartBatch{PanelURL: panel, State: restartQueued}
				if err := tx.Create(&batch).Error; err != nil {
					return err
				}
			}
			if batch.State != restartQueued {
				return nil
			}
			return tx.Model(&models.SubscriptionClientBinding{}).
				Where("uuid IN ? AND restart_pending = ? AND COALESCE(restart_batch_id, 0) = 0", ids, true).
				Update("restart_batch_id", batch.ID).Error
		})
		result = errors.Join(result, err)
	}
	return result
}

func processXPanelRestart(ctx context.Context, batch models.XPanelRestartBatch) error {
	return processXPanelRestartWithClock(ctx, batch, time.Now)
}

func processXPanelRestartWithClock(ctx context.Context, batch models.XPanelRestartBatch, now func() time.Time) error {
	if batch.State != restartQueued && batch.State != restartConfirm {
		return nil
	}
	var clients []models.SubscriptionClientBinding
	if err := models.DB.Where("restart_batch_id = ?", batch.ID).Order("uuid").Find(&clients).Error; err != nil {
		return err
	}
	if len(clients) == 0 {
		return removeEmptyXPanelRestartBatch(batch)
	}
	if batch.State == restartConfirm && batch.ConfirmationSource != "api" && batch.ConfirmationSource != "operator" {
		// Older batches did not record proof of an acknowledged restart.
		return models.DB.Model(&batch).Where("state = ? AND COALESCE(confirmation_source, '') NOT IN ?", restartConfirm, []string{"api", "operator"}).
			Update("state", restartSending).Error
	}
	if batch.State == restartQueued {
		type expiryProtection struct {
			date    string
			attempt uint64
			expired bool
		}
		protected := make(map[string]expiryProtection)
		candidates, err := panelExpiryCandidates(batch.PanelURL)
		if err != nil {
			return err
		}
		for _, candidate := range candidates {
			expiry := quotaExpiryAt(candidate.ExpiryDate)
			expired := !expiry.IsZero() && !now().Before(expiry)
			if err := prepareXPanelClientExpiryForRestart(ctx, candidate, expired, now); err != nil {
				return err
			}
			protected[candidate.UUID] = expiryProtection{candidate.ExpiryDate, candidate.RenameAttempt, expired}
		}
		// Authenticate with a read before claiming the non-idempotent restart.
		if err := xPanelRequest(ctx, clients[0], http.MethodGet, "/panel/api/server/status", nil, nil); err != nil {
			return err
		}
		sentAt := now().Unix()
		attempt := batch.Attempt + 1
		claim := models.DB.Model(&batch).Where("state = ? AND COALESCE(attempt, 0) = ?", restartQueued, batch.Attempt).
			Updates(map[string]any{"state": restartSending, "sent_at": sentAt, "attempt": attempt, "confirmation_source": ""})
		if claim.Error != nil || claim.RowsAffected != 1 {
			return claim.Error
		}
		restartCtx, cancel := context.WithTimeout(ctx, restartRequestTimeout)
		restartPrevented := false
		dispatchReady := false
		err = xPanelRestartXray(restartCtx, clients[0], func() bool {
			// This runs under the panel mutation lock immediately before sending.
			// A late client write could otherwise change the config being loaded.
			var uncertain int64
			check := models.DB.Model(&models.SubscriptionClientBinding{}).
				Where("RTRIM(panel_url, '/') = ? AND inbound_id > 0 AND (COALESCE(enable_write_pending, 0) = 1 OR COALESCE(expiry_write_pending, 0) = 1 OR COALESCE(provision_write_pending, 0) = 1 OR rename_state = ?)", strings.TrimRight(batch.PanelURL, "/"), renameSent).
				Count(&uncertain)
			if check.Error != nil || uncertain != 0 {
				restartPrevented = true
				return false
			}
			current, checkErr := panelExpiryCandidates(batch.PanelURL)
			if checkErr == nil {
				for _, candidate := range current {
					expiry := quotaExpiryAt(candidate.ExpiryDate)
					expired := !expiry.IsZero() && !now().Before(expiry)
					if protected[candidate.UUID] != (expiryProtection{candidate.ExpiryDate, candidate.RenameAttempt, expired}) ||
						(!expiry.IsZero() && !now().Before(expiry) && candidate.RenameState == renameSent) {
						restartPrevented = true
						return false
					}
				}
			}
			if checkErr == nil {
				checkErr = models.DB.Model(&models.SubscriptionClientBinding{}).Where("restart_batch_id = ?", batch.ID).
					UpdateColumn("restart_revision", gorm.Expr("config_revision")).Error
			}
			restartPrevented = checkErr != nil
			dispatchReady = !restartPrevented
			return !restartPrevented
		})
		cancel()
		claimState := func() *gorm.DB {
			return models.DB.Model(&batch).Where("state = ? AND attempt = ?", restartSending, attempt)
		}
		if err != nil {
			if restartPrevented || !dispatchReady {
				return errors.Join(err, claimState().Update("state", restartQueued).Error)
			}
			// Even 401/3xx may come from a proxy after the restart ran.
			// Leave the attempt in sending state for explicit recovery.
			return fmt.Errorf("restart result uncertain; automatic resend is paused: %w", err)
		}
		// X-Panel returns success only after RestartXray has started the
		// generated configuration. A running status alone is insufficient.
		result := claimState().Updates(map[string]any{"state": restartConfirm, "confirmation_source": "api"})
		if result.Error != nil || result.RowsAffected != 1 {
			return result.Error
		}
	}
	if err := confirmXPanelXrayRunning(ctx, clients[0]); err != nil {
		return err
	}
	var result error
	for _, client := range clients {
		unlock := lockSubscriptionQuota(client.SubscriptionID)
		if err := models.DB.Where("uuid = ? AND restart_batch_id = ?", client.UUID, batch.ID).First(&client).Error; err != nil {
			unlock()
			result = errors.Join(result, err)
			continue
		}
		var quota models.SubscriptionQuota
		quotaErr := models.DB.First(&quota, "subscription_id = ?", client.SubscriptionID).Error
		if quotaErr != nil && !errors.Is(quotaErr, gorm.ErrRecordNotFound) {
			unlock()
			result = errors.Join(result, quotaErr)
			continue
		}
		expired := quotaExpired(quota, now())
		disabled, err := xPanelClientDisabled(ctx, client)
		if err != nil {
			unlock()
			result = errors.Join(result, err)
			continue
		}
		changedAfterDispatch := expired && !disabled
		if expired {
			if err := ensureExpiredXPanelClientDisabled(ctx, client); err != nil {
				unlock()
				result = errors.Join(result, err)
				continue
			}
		}
		disabled, err = xPanelClientDisabled(ctx, client)
		if err != nil {
			unlock()
			result = errors.Join(result, err)
			continue
		}
		// If expiry happened after dispatch, the panel may have loaded the
		// earlier configuration. Queue a fresh restart after the disable.
		restartAgain := changedAfterDispatch || client.ConfigRevision != client.RestartRevision ||
			client.EnableWritePending || client.ExpiryWritePending || client.RenameState == renameSent ||
			(expired && quotaExpiryAt(quota.ExpiryDate).Unix() > batch.SentAt)
		// If an external change re-enabled this client, the quota worker will disable it
		// and enqueue a fresh batch.
		err = models.DB.Model(&client).Where("restart_batch_id = ?", batch.ID).Updates(map[string]any{
			"restart_batch_id": 0, "restart_pending": restartAgain, "blocked": disabled, "runtime_blocked": disabled && !restartAgain,
		}).Error
		unlock()
		result = errors.Join(result, err)
	}
	if result != nil {
		return result
	}
	return removeEmptyXPanelRestartBatch(batch)
}

type panelExpiryCandidate struct {
	models.SubscriptionClientBinding
	ExpiryDate string
}

func panelExpiryCandidates(panel string) ([]panelExpiryCandidate, error) {
	var candidates []panelExpiryCandidate
	err := models.DB.Model(&models.SubscriptionClientBinding{}).
		Select("subscription_client_bindings.*, quota.expiry_date").
		Joins("JOIN (?) AS quota ON quota.subscription_id = subscription_client_bindings.subscription_id",
			models.DB.Model(&models.SubscriptionQuota{}).Select("subscription_id", "expiry_date").Where("expiry_date <> '' OR panel_expiry_managed = ?", true)).
		Where("RTRIM(subscription_client_bindings.panel_url, '/') = ? AND subscription_client_bindings.inbound_id > 0", strings.TrimRight(panel, "/")).
		Find(&candidates).Error
	return candidates, err
}

func prepareXPanelClientExpiryForRestart(ctx context.Context, candidate panelExpiryCandidate, expired bool, now func() time.Time) error {
	client := candidate.SubscriptionClientBinding
	defer lockSubscriptionQuota(client.SubscriptionID)()
	if err := models.DB.Where("uuid = ?", client.UUID).First(&client).Error; err != nil {
		return err
	}
	// The candidate was collected before taking the subscription lock. A renewal
	// may have changed its expiry while this worker was waiting for the lock.
	var quota models.SubscriptionQuota
	if err := models.DB.First(&quota, "subscription_id = ?", client.SubscriptionID).Error; err != nil {
		return err
	}
	if quota.ExpiryDate != candidate.ExpiryDate || quotaExpired(quota, now()) != expired {
		return errors.New("subscription expiry changed while preparing Xray restart; retrying")
	}
	if expired && client.RenameState == renameSent {
		// A timed-out write can still be running. Confirm it before loading the inbound.
		if err := completeXPanelClientRenameWithClock(ctx, &client, now); err != nil {
			return fmt.Errorf("Xray restart deferred for expired client %s: rename result still unconfirmed: %w", client.UUID, err)
		}
	}
	if err := syncPanelClientExpiry(ctx, client, panelExpiryMillis(candidate.ExpiryDate)); err != nil {
		return err
	}
	if expired {
		return ensureExpiredXPanelClientDisabled(ctx, client)
	}
	return nil
}

func ensureExpiredXPanelClientDisabled(ctx context.Context, client models.SubscriptionClientBinding) error {
	disabled, err := xPanelClientDisabled(ctx, client)
	if errors.Is(err, errXPanelClientMissing) && client.ProvisionPending {
		return nil
	}
	if err != nil || disabled {
		return err
	}
	writeErr := setXPanelClientEnabled(ctx, client, false, nil)
	disabled, err = xPanelClientDisabled(ctx, client)
	if err != nil || !disabled {
		return errors.Join(writeErr, err, errors.New("X-Panel did not confirm expired client disable before restart"))
	}
	return nil
}

func removeEmptyXPanelRestartBatch(batch models.XPanelRestartBatch) error {
	return models.DB.Where("NOT EXISTS (?)", models.DB.Model(&models.SubscriptionClientBinding{}).
		Select("1").Where("restart_batch_id = ?", batch.ID)).Delete(&batch).Error
}

func RecoverXPanelRestart(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	batchID, batchErr := strconv.ParseUint(c.Param("batch"), 10, 64)
	var input struct {
		Action  string  `json:"action"`
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || batchErr != nil || id <= 0 || batchID == 0 || c.ShouldBindJSON(&input) != nil || input.Attempt == nil ||
		(input.Action != "confirm" && input.Action != "retry") {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid restart recovery request"})
		return
	}
	target := restartConfirm
	if input.Action == "retry" {
		target = restartQueued
	}
	members := models.DB.Model(&models.SubscriptionClientBinding{}).Select("restart_batch_id").
		Where("subscription_id = ? AND restart_batch_id = ?", id, batchID)
	updates := map[string]any{"state": target, "confirmation_source": ""}
	if input.Action == "confirm" {
		// The operator explicitly verified the restart outside SubLinkX.
		updates["confirmation_source"] = "operator"
	}
	result := models.DB.Model(&models.XPanelRestartBatch{}).
		Where("id = ? AND id IN (?)", batchID, members).
		Where("state = ? AND COALESCE(attempt, 0) = ? AND COALESCE(sent_at, 0) <= ?", restartSending, *input.Attempt, time.Now().Add(-restartRecoveryDelay).Unix()).
		Updates(updates)
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Could not recover Xray restart"})
		return
	}
	if result.RowsAffected != 1 {
		c.JSON(http.StatusConflict, gin.H{"msg": "This restart is no longer eligible for recovery"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
