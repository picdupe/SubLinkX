package api

import (
	"encoding/json"
	"math"

	"sublink/models"

	"gorm.io/gorm"
)

func hasPanelAllTime(raw json.RawMessage) bool {
	var fields struct {
		AllTime *int64 `json:"allTime"`
	}
	return json.Unmarshal(raw, &fields) == nil && fields.AllTime != nil
}

// X-Panel can reset its current counters independently of SubLinkX. Keep
// cumulative counters locally and use allTime to recover traffic between polls
// when a reset has occurred. A missing allTime falls back to counter deltas.
func applyPanelTraffic(client *models.SubscriptionClientBinding, sample panelTraffic) {
	lastUp, lastDown, lastAll := client.LastPanelUpload, client.LastPanelDownload, client.LastPanelAllTime
	if !client.PanelSampleInitialized {
		// Existing databases stored the last raw sample in Upload/Download.
		lastUp, lastDown, lastAll = client.Upload, client.Download, 0
	}
	delta := func(current, previous int64) int64 {
		if current < previous {
			return current
		}
		return current - previous
	}
	up, down := delta(sample.Up, lastUp), delta(sample.Down, lastDown)
	// A positive stored value predating PanelAllTimeKnown is also a valid baseline.
	known := client.PanelSampleInitialized && (client.PanelAllTimeKnown || lastAll > 0)
	if known && sample.AllTimePresent && sample.AllTime >= lastAll {
		lifetimeDelta := sample.AllTime - lastAll
		if counted := saturatedAdd(up, down); lifetimeDelta > counted {
			// The panel does not expose the direction of traffic lost during
			// a reset. Attribute the remainder to download for accounting.
			down = saturatedAdd(down, lifetimeDelta-counted)
		}
	}
	client.Upload = saturatedAdd(client.Upload, up)
	client.Download = saturatedAdd(client.Download, down)
	client.Total, client.Expiry = sample.Total, sample.Expiry
	client.PanelSampleInitialized = true
	client.LastPanelUpload, client.LastPanelDownload = sample.Up, sample.Down
	client.PanelAllTimeKnown = sample.AllTimePresent
	client.LastPanelAllTime = 0
	if sample.AllTimePresent {
		client.LastPanelAllTime = sample.AllTime
	}
}

func panelTrafficUpdates(client models.SubscriptionClientBinding) map[string]any {
	updates := map[string]any{
		"upload": client.Upload, "download": client.Download,
		"total": client.Total, "expiry": client.Expiry,
		"panel_sample_initialized": client.PanelSampleInitialized,
		"panel_all_time_known":     client.PanelAllTimeKnown,
		"last_panel_upload":        client.LastPanelUpload, "last_panel_download": client.LastPanelDownload,
		"last_panel_all_time": client.LastPanelAllTime,
	}
	if client.RelayRouteID != 0 && !client.RateAccounting {
		// Use persisted counters before this sample and preserve any cutoff
		// already committed by another write.
		const migrate = "NOT rate_accounting AND EXISTS (SELECT 1 FROM relay_routes WHERE id = ?)"
		rate := int64(max(1, client.TrafficMultiplier))
		routeID := client.RelayRouteID
		updates["rate_start_upload"] = gorm.Expr("CASE WHEN "+migrate+" THEN upload ELSE rate_start_upload END", routeID)
		updates["rate_start_download"] = gorm.Expr("CASE WHEN "+migrate+" THEN download ELSE rate_start_download END", routeID)
		updates["rate_settled_upload"] = gorm.Expr("CASE WHEN "+migrate+" THEN CASE WHEN upload > ? THEN ? ELSE upload * ? END ELSE rate_settled_upload END", routeID, math.MaxInt64/rate, int64(math.MaxInt64), rate)
		updates["rate_settled_download"] = gorm.Expr("CASE WHEN "+migrate+" THEN CASE WHEN download > ? THEN ? ELSE download * ? END ELSE rate_settled_download END", routeID, math.MaxInt64/rate, int64(math.MaxInt64), rate)
		updates["rate_accounting"] = gorm.Expr("rate_accounting OR EXISTS (SELECT 1 FROM relay_routes WHERE id = ?)", routeID)
	}
	return updates
}

// Use the stored counters from before the sample. CASE preserves a baseline
// already saved by a rollover or an earlier successful update.
func addLegacyCycleBaseline(updates map[string]any, quota models.SubscriptionQuota) {
	if (quota.ResetCycle != "days" && quota.ResetCycle != "monthly") ||
		(quota.CycleUpload == 0 && quota.CycleDownload == 0) {
		return
	}
	updates["client_cycle_upload"] = gorm.Expr("CASE WHEN client_cycle_known THEN client_cycle_upload ELSE upload END")
	updates["client_cycle_download"] = gorm.Expr("CASE WHEN client_cycle_known THEN client_cycle_download ELSE download END")
	updates["client_cycle_known"] = true
}

func saveQuotaClientTraffic(client *models.SubscriptionClientBinding, sample panelTraffic) error {
	return models.DB.Transaction(func(tx *gorm.DB) error {
		var quota models.SubscriptionQuota
		if !client.ClientCycleKnown {
			if err := tx.First(&quota, client.SubscriptionID).Error; err != nil {
				return err
			}
		}
		applyPanelTraffic(client, sample)
		updates := panelTrafficUpdates(*client)
		updates["traffic_failures"] = client.TrafficFailures
		addLegacyCycleBaseline(updates, quota)
		return tx.Model(client).Updates(updates).Error
	})
}
