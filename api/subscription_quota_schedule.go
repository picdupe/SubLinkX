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

var errPanelExpiryUnconfirmed = errors.New("X-Panel expiry write is unconfirmed")

func validateQuotaSchedule(schedule *models.QuotaSchedule) error {
	if schedule.ExpiryDate != "" {
		if _, err := time.Parse(time.DateOnly, schedule.ExpiryDate); err != nil {
			return errors.New("Invalid subscription expiry date")
		}
	}
	switch schedule.ResetCycle {
	case "", "none", "monthly":
		schedule.ResetDays = 0
	case "days":
		if schedule.ResetDays < 1 || schedule.ResetDays > 36500 {
			return errors.New("Reset interval must be between 1 and 36500 days")
		}
	default:
		return errors.New("Invalid traffic reset cycle")
	}
	return nil
}

func quotaExpiryAt(date string) time.Time {
	day, err := time.ParseInLocation(time.DateOnly, date, time.Local)
	if err != nil {
		return time.Time{}
	}
	return day.AddDate(0, 0, 1)
}

func quotaExpired(quota models.SubscriptionQuota, now time.Time) bool {
	expiry := quotaExpiryAt(quota.ExpiryDate)
	return !expiry.IsZero() && !now.Before(expiry)
}

func nextQuotaReset(schedule models.QuotaSchedule, from time.Time) int64 {
	from = from.In(time.Local)
	switch schedule.ResetCycle {
	case "monthly":
		return time.Date(from.Year(), from.Month()+1, 1, 0, 0, 0, 0, time.Local).Unix()
	case "days":
		return from.AddDate(0, 0, schedule.ResetDays).Unix()
	default:
		return 0
	}
}

func quotaResetAfter(quota models.SubscriptionQuota, now time.Time) int64 {
	if quota.ResetCycle == "days" && quota.ResetDays > 0 {
		anchor := time.Unix(quota.NextResetAt, 0).In(time.Local)
		current := now.In(time.Local)
		// Compare calendar dates in UTC to avoid DST changing the day count.
		date := func(t time.Time) time.Time {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		}
		days := int(date(current).Sub(date(anchor)) / (24 * time.Hour))
		steps := max(1, days/quota.ResetDays)
		next := anchor.AddDate(0, 0, steps*quota.ResetDays)
		for !next.After(now) {
			steps++
			next = anchor.AddDate(0, 0, steps*quota.ResetDays)
		}
		return next.Unix()
	}
	return nextQuotaReset(quota.QuotaSchedule, now)
}

// Older versions stored monthly boundaries at UTC midnight. Reinterpret
// those boundaries as local calendar dates before checking for a rollover.
func normalizeMonthlyReset(db *gorm.DB, quota *models.SubscriptionQuota) error {
	if quota.ResetCycle != "monthly" || quota.NextResetAt <= 0 {
		return nil
	}
	old := time.Unix(quota.NextResetAt, 0).UTC()
	if old.Day() != 1 || old.Hour() != 0 || old.Minute() != 0 || old.Second() != 0 {
		return nil
	}
	local := time.Date(old.Year(), old.Month(), 1, 0, 0, 0, 0, time.Local).Unix()
	if local == quota.NextResetAt {
		return nil
	}
	result := db.Model(&models.SubscriptionQuota{}).
		Where("subscription_id = ? AND next_reset_at = ?", quota.SubscriptionID, quota.NextResetAt).
		Update("next_reset_at", local)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return db.First(quota, quota.SubscriptionID).Error
	}
	quota.NextResetAt = local
	return nil
}

func quotaTraffic(clients []models.SubscriptionClientBinding) (up, down int64) {
	for _, client := range clients {
		if !client.ProvisionPending {
			up = saturatedAdd(up, weightedTraffic(client.Upload, client.TrafficMultiplier))
			down = saturatedAdd(down, weightedTraffic(client.Download, client.TrafficMultiplier))
		}
	}
	return
}

func resetQuotaCycle(db *gorm.DB, quota *models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now time.Time) error {
	if quota.NextResetAt <= 0 || now.Unix() < quota.NextResetAt {
		return nil
	}
	// Use the last saved counters before collecting a new sample. A delayed
	// poll must not fold traffic from the new cycle into the baseline.
	up, down := quotaTraffic(clients)
	next := quotaResetAfter(*quota, now)
	result := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ? AND next_reset_at = ?", quota.SubscriptionID, quota.NextResetAt).Updates(map[string]any{
		"next_reset_at": next, "cycle_upload": up, "cycle_download": down,
		"recovering": quota.Exhausted,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return db.First(quota, quota.SubscriptionID).Error
	}
	quota.Recovering = quota.Exhausted
	quota.NextResetAt = next
	quota.CycleUpload, quota.CycleDownload = up, down
	return nil
}

func panelExpiryMillis(date string) int64 {
	if expiry := quotaExpiryAt(date); !expiry.IsZero() {
		return expiry.UnixMilli()
	}
	return 0
}

func syncPanelClientExpiry(ctx context.Context, binding models.SubscriptionClientBinding, expiry int64) error {
	if binding.InboundID == 0 {
		traffic, err := readPanelTraffic(ctx, binding)
		if err != nil || traffic.Expiry == expiry {
			return err
		}
		changes := map[string]any{"expiryTime": expiry}
		if expiry != 0 && time.Now().UnixMilli() >= expiry {
			changes["enable"] = false
		}
		writeErr := panelRequest(ctx, binding, http.MethodPost, "update", changes, nil)
		traffic, err = readPanelTraffic(ctx, binding)
		if err == nil && traffic.Expiry == expiry {
			return nil
		}
		return errors.Join(writeErr, err, errors.New("3X-UI did not confirm client expiry"))
	}
	// A previous request may have reached the panel even if its response was
	// lost. Persist the intent before sending and only confirm it on retry.
	var saved models.SubscriptionClientBinding
	if err := models.DB.Where("uuid = ?", binding.UUID).First(&saved).Error; err != nil {
		return err
	}
	if saved.ExpiryWritePending && saved.ExpiryWriteValue != expiry {
		return errors.New("X-Panel expiry write is awaiting confirmation for a different date")
	}
	confirm := func() error {
		if !saved.ExpiryWritePending {
			return nil
		}
		return models.DB.Model(&saved).Where("expiry_write_pending = ? AND expiry_write_value = ? AND expiry_write_attempt = ?", true, expiry, saved.ExpiryWriteAttempt).
			Updates(map[string]any{"expiry_write_pending": false, "expiry_write_value": 0,
				"config_revision": gorm.Expr("config_revision + 1"), "restart_pending": true}).Error
	}
	client, err := xPanelGetClient(ctx, binding)
	if errors.Is(err, errXPanelClientMissing) && binding.ProvisionPending {
		return nil
	}
	if err != nil {
		return err
	}
	matches := func(fields map[string]json.RawMessage) bool {
		var value int64
		raw := fields["expiryTime"]
		return len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &value) == nil && value == expiry
	}
	if matches(client) {
		var email string
		_ = json.Unmarshal(client["email"], &email)
		record, err := xPanelTrafficRecordByEmail(ctx, binding, email)
		if err != nil {
			return err
		}
		// X-Panel's expiry enforcement uses the traffic record, not just
		// the inbound settings. Both must agree before a restart.
		if record.Expiry == expiry {
			return confirm()
		}
	}
	if saved.ExpiryWritePending {
		return fmt.Errorf("%w; verify the inbound and traffic record expiry is %d ms before retrying", errPanelExpiryUnconfirmed, expiry)
	}
	if binding.RenameState == renameSent {
		return errors.New("X-Panel client expiry update is waiting for rename confirmation")
	}
	client["expiryTime"], _ = json.Marshal(expiry)
	if expiry != 0 && time.Now().UnixMilli() >= expiry {
		client["enable"] = json.RawMessage("false")
	}
	// An enabled client update can add the user to the running Xray process.
	// Do not replay it after a session refresh or send it after its deadline.
	var enabled bool
	_ = json.Unmarshal(client["enable"], &enabled)
	attempt := saved.ExpiryWriteAttempt + 1
	claim := models.DB.Model(&saved).Where("COALESCE(expiry_write_pending, 0) = 0 AND COALESCE(expiry_write_attempt, 0) = ? AND COALESCE(enable_write_pending, 0) = 0 AND COALESCE(provision_write_pending, 0) = 0 AND COALESCE(rename_state, '') <> ?", saved.ExpiryWriteAttempt, renameSent).
		Updates(map[string]any{"expiry_write_pending": true, "expiry_write_value": expiry,
			"expiry_write_attempt": attempt, "expiry_write_sent_at": time.Now().Unix()})
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected != 1 {
		return errors.New("X-Panel expiry write was already claimed")
	}
	saved.ExpiryWriteAttempt = attempt
	allowed := false
	writeErr := xPanelSaveClientChecked(ctx, binding, "/updateClient/"+url.PathEscape(binding.UUID), client, false, func() bool {
		allowed = !enabled || expiry == 0 || time.Now().UnixMilli() < expiry
		return allowed
	})
	if !allowed {
		clearErr := models.DB.Model(&saved).Where("expiry_write_pending = ? AND expiry_write_value = ? AND expiry_write_attempt = ?", true, expiry, saved.ExpiryWriteAttempt).
			Updates(map[string]any{"expiry_write_pending": false, "expiry_write_value": 0}).Error
		return errors.Join(writeErr, clearErr)
	}
	client, err = xPanelGetClient(ctx, binding)
	if err == nil && matches(client) {
		var email string
		_ = json.Unmarshal(client["email"], &email)
		record, trafficErr := xPanelTrafficRecordByEmail(ctx, binding, email)
		if trafficErr == nil && record.Expiry == expiry {
			saved.ExpiryWritePending = true
			return confirm()
		}
		err = trafficErr
	}
	return errors.Join(writeErr, err, errors.New("X-Panel did not confirm client expiry"))
}

// RecoverPanelExpiryWrite is an explicit operator retry after checking that
// the previous remote request can no longer arrive. Automatic polling only
// confirms pending writes and never resends them.
func RecoverPanelExpiryWrite(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	uuid := c.Param("uuid")
	var input struct {
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || id <= 0 || !clientUUID.MatchString(uuid) || c.ShouldBindJSON(&input) != nil || input.Attempt == nil {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid expiry recovery request"})
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ? AND uuid = ? AND inbound_id > 0", id, uuid).First(&binding).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if !binding.ExpiryWritePending || binding.ExpiryWriteAttempt != *input.Attempt || time.Now().Unix()-binding.ExpiryWriteSentAt < 60 {
		c.JSON(http.StatusConflict, gin.H{"msg": "This expiry write is no longer eligible for recovery"})
		return
	}
	var quota models.SubscriptionQuota
	if err := models.DB.First(&quota, "subscription_id = ?", id).Error; err != nil || panelExpiryMillis(quota.ExpiryDate) != binding.ExpiryWriteValue {
		c.JSON(http.StatusConflict, gin.H{"msg": "Subscription expiry changed"})
		return
	}
	// First try read-only confirmation. A network failure must not authorize a resend.
	err = syncPanelClientExpiry(c.Request.Context(), binding, binding.ExpiryWriteValue)
	if err == nil {
		c.JSON(http.StatusOK, gin.H{"code": "00000"})
		return
	}
	if !errors.Is(err, errPanelExpiryUnconfirmed) {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	claim := models.DB.Model(&binding).Where("expiry_write_pending = ? AND expiry_write_attempt = ?", true, *input.Attempt).
		Updates(map[string]any{"expiry_write_pending": false, "expiry_write_value": 0})
	if claim.Error != nil || claim.RowsAffected != 1 {
		c.JSON(http.StatusConflict, gin.H{"msg": "Expiry recovery state changed"})
		return
	}
	if err := syncPanelClientExpiry(c.Request.Context(), binding, panelExpiryMillis(quota.ExpiryDate)); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
