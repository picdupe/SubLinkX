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

// quotaDayStart interprets the components of a UTC calendar date in the service
// time zone. Work through offset intervals in chronological order so a skipped
// midnight uses the first valid instant and a repeated midnight uses the first.
func quotaDayStart(day time.Time) time.Time {
	for start := day.Add(-48 * time.Hour).In(time.Local); ; {
		_, offset := start.Zone()
		_, end := start.ZoneBounds()
		if !end.IsZero() && !end.After(start) {
			// Go's extrapolated final offset interval can end one UTC day
			// early in leap years. It remains in effect through year end.
			end = time.Date(start.UTC().Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		candidate := day.Add(-time.Duration(offset) * time.Second)
		if candidate.Before(start) {
			candidate = start
		}
		if end.IsZero() || candidate.Before(end) {
			return candidate.In(time.Local)
		}
		start = end.In(time.Local)
	}
}

func quotaExpiryAt(date string) time.Time {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}
	}
	return quotaDayStart(day)
}

func quotaExpired(quota models.SubscriptionQuota, now time.Time) bool {
	expiry := quotaExpiryAt(quota.ExpiryDate)
	return !expiry.IsZero() && !now.Before(expiry)
}

func quotaCalendarDate(at time.Time) time.Time {
	local := at.In(time.Local)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

func nextQuotaReset(schedule models.QuotaSchedule, from time.Time) (int64, string) {
	day := quotaCalendarDate(from)
	switch schedule.ResetCycle {
	case "monthly":
		day = time.Date(day.Year(), day.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	case "days":
		day = day.AddDate(0, 0, schedule.ResetDays)
	default:
		return 0, ""
	}
	return quotaDayStart(day).Unix(), day.Format(time.DateOnly)
}

func quotaResetAfter(quota models.SubscriptionQuota, now time.Time) (int64, string) {
	if quota.ResetCycle == "days" && quota.ResetDays > 0 {
		anchor, err := time.Parse(time.DateOnly, quota.NextResetDate)
		if err != nil {
			anchor = quotaCalendarDate(time.Unix(quota.NextResetAt, 0))
		}
		current := quotaCalendarDate(now)
		days := int(current.Sub(anchor) / (24 * time.Hour))
		steps := max(1, days/quota.ResetDays)
		for {
			day := anchor.AddDate(0, 0, steps*quota.ResetDays)
			if next := quotaDayStart(day); next.After(now) {
				return next.Unix(), day.Format(time.DateOnly)
			}
			steps++
		}
	}
	return nextQuotaReset(quota.QuotaSchedule, now)
}

func quotaResetBoundary(quota models.SubscriptionQuota) (int64, string, error) {
	if quota.NextResetAt <= 0 || (quota.ResetCycle != "days" && quota.ResetCycle != "monthly") {
		return quota.NextResetAt, quota.NextResetDate, nil
	}
	date := quota.NextResetDate
	if date == "" {
		// Legacy schedules used Beijing calendar dates.
		saved := time.Unix(quota.NextResetAt, 0).In(time.FixedZone("UTC+08:00", 8*60*60))
		if quota.ResetCycle == "monthly" {
			saved = time.Date(saved.Year(), saved.Month(), 1, 0, 0, 0, 0, saved.Location())
		}
		date = saved.Format(time.DateOnly)
	}
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return 0, "", err
	}
	return quotaDayStart(day).Unix(), date, nil
}

// Normalize saved reset dates before checking for a rollover.
func normalizeQuotaReset(db *gorm.DB, quota *models.SubscriptionQuota) error {
	local, date, err := quotaResetBoundary(*quota)
	if err != nil {
		return err
	}
	if local == quota.NextResetAt && date == quota.NextResetDate {
		return nil
	}
	result := db.Model(&models.SubscriptionQuota{}).
		Where("subscription_id = ? AND next_reset_at = ?", quota.SubscriptionID, quota.NextResetAt).
		Updates(map[string]any{"next_reset_at": local, "next_reset_date": date})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return db.First(quota, quota.SubscriptionID).Error
	}
	quota.NextResetAt = local
	quota.NextResetDate = date
	return nil
}

func billedClientTraffic(client models.SubscriptionClientBinding, rate int) (up, down int64) {
	if client.RelayRouteID == 0 {
		return client.Upload, client.Download
	}
	if !client.RateAccounting {
		// Existing bindings were billed at their saved rate before migration.
		rate = max(1, client.TrafficMultiplier)
	}
	return saturatedAdd(client.RateSettledUpload, weightedTraffic(max(0, client.Upload-client.RateStartUpload), rate)),
		saturatedAdd(client.RateSettledDownload, weightedTraffic(max(0, client.Download-client.RateStartDownload), rate))
}

func settleRelayRateChange(tx *gorm.DB, route models.RelayRoute) error {
	var clients []models.SubscriptionClientBinding
	if err := tx.Where("relay_route_id = ?", route.ID).Find(&clients).Error; err != nil {
		return err
	}
	for _, client := range clients {
		up, down := billedClientTraffic(client, max(1, route.TrafficMultiplier))
		if err := tx.Model(&client).Updates(map[string]any{
			"rate_accounting":   true,
			"rate_start_upload": client.Upload, "rate_start_download": client.Download,
			"rate_settled_upload": up, "rate_settled_download": down,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

func billedQuotaTraffic(db *gorm.DB, clients []models.SubscriptionClientBinding) (up, down int64, err error) {
	var routeIDs []uint
	for _, client := range clients {
		if !client.ProvisionPending && client.RelayRouteID != 0 {
			routeIDs = append(routeIDs, client.RelayRouteID)
		}
	}
	rates := make(map[uint]int)
	if len(routeIDs) > 0 {
		var routes []models.RelayRoute
		if err = db.Unscoped().Select("id", "traffic_multiplier").Where("id IN ?", routeIDs).Find(&routes).Error; err != nil {
			return
		}
		for _, route := range routes {
			rates[route.ID] = max(1, route.TrafficMultiplier)
		}
	}
	for _, client := range clients {
		if client.ProvisionPending {
			continue
		}
		rate := rates[client.RelayRouteID]
		if rate == 0 {
			rate = max(1, client.TrafficMultiplier)
		}
		clientUp, clientDown := billedClientTraffic(client, rate)
		up = saturatedAdd(up, clientUp)
		down = saturatedAdd(down, clientDown)
	}
	return
}

func quotaUsage(db *gorm.DB, quota models.SubscriptionQuota, clients []models.SubscriptionClientBinding) (total, cycleUp, cycleDown int64, err error) {
	up, down, err := billedQuotaTraffic(db, clients)
	if err != nil {
		return 0, 0, 0, err
	}
	return saturatedAdd(up, down), max(0, up-quota.CycleUpload), max(0, down-quota.CycleDownload), nil
}

func resetQuotaCycle(db *gorm.DB, quota *models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now time.Time) error {
	if quota.NextResetAt <= 0 || now.Unix() < quota.NextResetAt {
		return nil
	}
	// Use the last saved counters before collecting a new sample. A delayed
	// poll must not fold traffic from the new cycle into the baseline.
	next, date := quotaResetAfter(*quota, now)
	var updated bool
	var up, down int64
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		if err := tx.Where("subscription_id = ?", quota.SubscriptionID).Find(&clients).Error; err != nil {
			return err
		}
		up, down, err = billedQuotaTraffic(tx, clients)
		if err != nil {
			return err
		}
		result := tx.Model(&models.SubscriptionQuota{}).Where("subscription_id = ? AND next_reset_at = ?", quota.SubscriptionID, quota.NextResetAt).Updates(map[string]any{
			"next_reset_at": next, "next_reset_date": date, "cycle_upload": up, "cycle_download": down,
			"recovering": quota.Exhausted,
		})
		if result.Error != nil {
			return result.Error
		}
		updated = result.RowsAffected == 1
		if !updated {
			return nil
		}
		for _, client := range clients {
			if client.ProvisionPending {
				continue
			}
			if err := tx.Model(&models.SubscriptionClientBinding{}).
				Where("subscription_id = ? AND uuid = ?", quota.SubscriptionID, client.UUID).
				Updates(map[string]any{"client_cycle_upload": client.Upload, "client_cycle_download": client.Download, "client_cycle_known": true}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !updated {
		return db.First(quota, quota.SubscriptionID).Error
	}
	quota.Recovering = quota.Exhausted
	quota.NextResetAt = next
	quota.NextResetDate = date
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
		if err := syncPanelClientExpiry(ctx, binding, saved.ExpiryWriteValue); err != nil {
			return err
		}
		var current models.SubscriptionClientBinding
		if err := models.DB.Where("uuid = ?", binding.UUID).First(&current).Error; err != nil {
			return err
		}
		if current.ExpiryWritePending {
			return errPanelExpiryUnconfirmed
		}
		return syncPanelClientExpiry(ctx, current, expiry)
	}
	confirm := func() error {
		if !saved.ExpiryWritePending {
			return nil
		}
		result := models.DB.Model(&saved).Where("expiry_write_pending = ? AND expiry_write_value = ? AND expiry_write_attempt = ?", true, expiry, saved.ExpiryWriteAttempt).
			Updates(map[string]any{"expiry_write_pending": false, "expiry_write_value": 0,
				"config_revision": gorm.Expr("config_revision + 1"), "restart_pending": true})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("X-Panel expiry write state changed during confirmation")
		}
		return nil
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
	if err := models.DB.First(&quota, "subscription_id = ?", id).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"msg": "Subscription expiry changed"})
		return
	}
	// First try read-only confirmation. A network failure must not authorize a resend.
	expiry := panelExpiryMillis(quota.ExpiryDate)
	err = syncPanelClientExpiry(c.Request.Context(), binding, binding.ExpiryWriteValue)
	if err == nil {
		if expiry != binding.ExpiryWriteValue {
			if err := syncPanelClientExpiry(c.Request.Context(), binding, expiry); err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
				return
			}
		}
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
	if err := syncPanelClientExpiry(c.Request.Context(), binding, expiry); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
