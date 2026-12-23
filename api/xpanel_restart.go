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
	var clients []models.SubscriptionClientBinding
	if err := models.DB.Where("restart_batch_id = ?", batch.ID).Order("uuid").Find(&clients).Error; err != nil {
		return err
	}
	if len(clients) == 0 {
		return removeEmptyXPanelRestartBatch(batch)
	}
	if batch.State == restartQueued {
		sentAt := time.Now().Unix()
		attempt := batch.Attempt + 1
		claim := models.DB.Model(&batch).Where("state = ? AND COALESCE(attempt, 0) = ?", restartQueued, batch.Attempt).
			Updates(map[string]any{"state": restartSending, "sent_at": sentAt, "attempt": attempt})
		if claim.Error != nil || claim.RowsAffected != 1 {
			return claim.Error
		}
		restartCtx, cancel := context.WithTimeout(ctx, restartRequestTimeout)
		err := xPanelRestartXray(restartCtx, clients[0])
		cancel()
		claimState := func() *gorm.DB {
			return models.DB.Model(&batch).Where("state = ? AND attempt = ?", restartSending, attempt)
		}
		if err != nil {
			if errors.Is(err, errXPanelRejected) || errors.Is(err, errXPanelSession) || errors.Is(err, errXPanelLogin) {
				return errors.Join(err, claimState().Update("state", restartQueued).Error)
			}
			// A transport or decode failure may mean the restart already ran.
			return fmt.Errorf("restart result uncertain; automatic resend is paused: %w", err)
		}
		result := claimState().Update("state", restartConfirm)
		if result.Error != nil || result.RowsAffected != 1 {
			return result.Error
		}
	}
	if err := confirmXPanelXrayRunning(ctx, clients[0]); err != nil {
		return err
	}
	var result error
	for _, client := range clients {
		disabled, err := xPanelClientDisabled(ctx, client)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		// If an external change re-enabled this client, the quota worker will disable it
		// and enqueue a fresh batch.
		err = models.DB.Model(&client).Where("restart_batch_id = ?", batch.ID).Updates(map[string]any{
			"restart_batch_id": 0, "restart_pending": false, "blocked": disabled, "runtime_blocked": disabled,
		}).Error
		result = errors.Join(result, err)
	}
	if result != nil {
		return result
	}
	return removeEmptyXPanelRestartBatch(batch)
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
	result := models.DB.Model(&models.XPanelRestartBatch{}).
		Where("id = ? AND id IN (?)", batchID, members).
		Where("state = ? AND COALESCE(attempt, 0) = ? AND COALESCE(sent_at, 0) <= ?", restartSending, *input.Attempt, time.Now().Add(-restartRecoveryDelay).Unix()).
		Update("state", target)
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
