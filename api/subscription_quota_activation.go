package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"sublink/models"

	"gorm.io/gorm"
)

type quotaActivation struct {
	Name       string
	Config     string
	NodeIDs    []int
	RouteIDs   []uint
	TotalBytes int64
	Schedule   models.QuotaSchedule
}

func encodeQuotaActivation(sub models.Subcription, totalBytes int64, schedule models.QuotaSchedule) (string, error) {
	config := quotaActivation{Name: sub.Name, Config: sub.Config, TotalBytes: totalBytes, Schedule: schedule}
	for _, node := range sub.Nodes {
		config.NodeIDs = append(config.NodeIDs, node.ID)
	}
	for _, route := range sub.RelayRoutes {
		config.RouteIDs = append(config.RouteIDs, route.ID)
	}
	raw, err := json.Marshal(config)
	return string(raw), err
}

func advanceQuotaActivation(ctx context.Context, quota models.SubscriptionQuota, clients []models.SubscriptionClientBinding) error {
	var config quotaActivation
	if err := json.Unmarshal([]byte(quota.ActivationConfig), &config); err != nil {
		return err
	}
	var pending []models.SubscriptionClientBinding
	ready := make(map[subscriptionBindingKey]struct{})
	for _, client := range clients {
		if client.ProvisionPending {
			pending = append(pending, client)
			ready[subscriptionBindingKey{client.SourceUUID, client.RelayRouteID}] = struct{}{}
		}
	}
	if len(pending) == 0 {
		return errors.New("No reserved clients for subscription usage activation")
	}
	if err := ensureXPanelClients(ctx, pending, config.Schedule); err != nil {
		return err
	}
	return models.DB.Transaction(func(tx *gorm.DB) error {
		nextReset, resetDate := nextQuotaReset(config.Schedule, time.Now())
		claim := tx.Model(&quota).Where("activation_config = ? AND exhausted = ?", quota.ActivationConfig, false).
			Updates(map[string]any{"activation_config": "", "total_bytes": config.TotalBytes,
				"expiry_date": config.Schedule.ExpiryDate, "panel_expiry_managed": config.Schedule.ExpiryDate != "", "reset_cycle": config.Schedule.ResetCycle,
				"reset_days": config.Schedule.ResetDays, "next_reset_at": nextReset, "next_reset_date": resetDate})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return errors.New("Subscription usage activation state changed")
		}
		var sub models.Subcription
		if err := tx.First(&sub, quota.SubscriptionID).Error; err != nil {
			return err
		}
		target := models.Subcription{Name: config.Name, Config: config.Config}
		for _, id := range config.NodeIDs {
			var node models.Node
			if err := tx.First(&node, id).Error; err != nil {
				return err
			}
			target.Nodes = append(target.Nodes, node)
		}
		for _, id := range config.RouteIDs {
			var route models.RelayRoute
			if err := tx.First(&route, id).Error; err != nil {
				return err
			}
			target.RelayRoutes = append(target.RelayRoutes, route)
		}
		links, _, routeIDs, err := buildSubscriptionLinks(tx, target)
		if err != nil {
			return err
		}
		if len(links) == 0 {
			return errors.New("The staged subscription has no publishable nodes")
		}
		seen := make(map[subscriptionBindingKey]struct{})
		for i, link := range links {
			key := subscriptionBindingKey{subscriptionNodeUUID(strings.TrimSpace(link)), routeIDs[i]}
			if _, ok := ready[key]; !ok {
				return errors.New("Staged subscription nodes changed before usage activation")
			}
			seen[key] = struct{}{}
		}
		if len(seen) != len(ready) {
			return errors.New("Some staged subscription nodes are no longer publishable")
		}
		if err := models.ApplySubscriptionConfig(tx, &sub, &target); err != nil {
			return err
		}
		return tx.Model(&models.SubscriptionClientBinding{}).Where("subscription_id = ? AND provision_pending = ?", sub.ID, true).
			Update("provision_pending", false).Error
	})
}
