package api

import (
	"encoding/json"

	"sublink/models"
)

func hasPanelAllTime(raw json.RawMessage) bool {
	var fields struct {
		AllTime *int64 `json:"allTime"`
	}
	return json.Unmarshal(raw, &fields) == nil && fields.AllTime != nil
}

var panelTrafficColumns = []string{
	"Upload", "Download", "Total", "Expiry", "TrafficFailures",
	"PanelSampleInitialized", "PanelAllTimeKnown", "LastPanelUpload", "LastPanelDownload", "LastPanelAllTime",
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
	return map[string]any{
		"upload": client.Upload, "download": client.Download,
		"total": client.Total, "expiry": client.Expiry,
		"panel_sample_initialized": client.PanelSampleInitialized,
		"panel_all_time_known":     client.PanelAllTimeKnown,
		"last_panel_upload":        client.LastPanelUpload, "last_panel_download": client.LastPanelDownload,
		"last_panel_all_time": client.LastPanelAllTime,
	}
}
