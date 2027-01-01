package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sublink/models"
	"sublink/node"
	"sublink/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var quotaLocks [256]sync.Mutex

func lockSubscriptionQuota(id int) func() {
	lock := &quotaLocks[uint(id)%uint(len(quotaLocks))]
	lock.Lock()
	return lock.Unlock
}

var clientUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type panelTraffic struct {
	AllTimePresent bool   `json:"-"`
	Enabled        *bool  `json:"enable"`
	UUID           string `json:"uuid"`
	Up             int64  `json:"up"`
	Down           int64  `json:"down"`
	AllTime        int64  `json:"allTime"`
	Total          int64  `json:"total"`
	Expiry         int64  `json:"expiryTime"`
}

func panelRequest(ctx context.Context, binding models.SubscriptionClientBinding, method, action string, payload any, result any) error {
	if binding.InboundID > 0 {
		return errors.New("X-Panel changes require a tracked client update")
	}
	token, err := decryptSubscriptionToken(binding.Token)
	if err != nil {
		return err
	}
	var body []byte
	if payload != nil {
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	endpoint := strings.TrimRight(binding.PanelURL, "/") + "/panel/api/clients/" + action + "/" + url.PathEscape(binding.Email)
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid panel endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := utils.DoPublicPanelRequest(req)
	if err != nil {
		return errors.New("3X-UI request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("3X-UI returned HTTP %d", resp.StatusCode)
	}
	var envelope struct {
		Success bool            `json:"success"`
		Object  json.RawMessage `json:"obj"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope); err != nil || !envelope.Success {
		return errors.New("3X-UI rejected the request")
	}
	if result != nil {
		return json.Unmarshal(envelope.Object, result)
	}
	return nil
}

func readPanelTraffic(ctx context.Context, binding models.SubscriptionClientBinding) (panelTraffic, error) {
	if binding.InboundID > 0 {
		return xPanelReadTraffic(ctx, binding)
	}
	var traffic panelTraffic
	var raw json.RawMessage
	err := panelRequest(ctx, binding, http.MethodGet, "traffic", nil, &raw)
	if err == nil {
		err = json.Unmarshal(raw, &traffic)
		traffic.AllTimePresent = hasPanelAllTime(raw)
	}
	if err == nil && (!strings.EqualFold(traffic.UUID, binding.UUID) || traffic.Up < 0 || traffic.Down < 0 || traffic.Total < 0) {
		err = errors.New("3X-UI traffic does not match the bound UUID")
	}
	return traffic, err
}

func weightedTraffic(bytes int64, multiplier int) int64 {
	factor := int64(max(1, multiplier))
	if bytes > math.MaxInt64/factor {
		return math.MaxInt64
	}
	return bytes * factor
}

func saturatedAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func refreshSubscriptionQuota(ctx context.Context, id int) error {
	return refreshQuotaUsage(ctx, id, false)
}

func refreshQuotaUsage(ctx context.Context, id int, manual bool) error {
	return refreshQuotaUsageWithClock(ctx, id, manual, time.Now)
}

func refreshQuotaUsageWithClock(ctx context.Context, id int, manual bool, now func() time.Time) error {
	var quota models.SubscriptionQuota
	err := models.DB.First(&quota, "subscription_id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := normalizeQuotaReset(models.DB, &quota); err != nil {
		return err
	}
	var clients []models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ?", id).Find(&clients).Error; err != nil {
		return err
	}
	if quota.Provisioning && !quotaExpired(quota, now()) {
		return provisionXPanelClients(ctx, quota, clients)
	}
	// Persist the previous cycle's baseline before any remote reads can fail
	// or advance the saved traffic counters. Expiry still takes precedence.
	if err := resetQuotaCycle(models.DB, &quota, clients, now()); err != nil {
		if quotaExpired(quota, now()) {
			return errors.Join(err, expireQuotaClients(ctx, quota, clients))
		}
		return err
	}
	// Disable first when the deadline has passed. An unavailable expiry or
	// traffic endpoint must not delay disabling the remaining clients.
	var expiryDisableErr error
	alreadyExpired := quotaExpired(quota, now())
	if alreadyExpired {
		expiryDisableErr = expireQuotaClients(ctx, quota, clients)
		// A failed disable on one panel must not prevent collecting the
		// final counters or syncing expiry for clients on other panels.
		return errors.Join(expiryDisableErr, maintainExpiredQuotaClients(ctx, &quota, clients, now))
	}
	if quota.Exhausted && !quota.Recovering && !quota.TrafficUnavailable {
		_, up, down, err := quotaUsage(models.DB, quota, clients)
		if err != nil {
			return err
		}
		quota.Recovering = quota.TotalBytes <= 0 || saturatedAdd(up, down) < quota.TotalBytes
		if !quota.Recovering && !manual && quota.DisableCursor != "" {
			return disableQuotaClients(ctx, clients)
		}
	}
	var expirySyncErr error
	if quota.PanelExpiryManaged || quota.ExpiryDate != "" {
		expirySyncErr = syncQuotaClientExpiries(ctx, &quota, clients, now)
	}
	if quotaExpired(quota, now()) {
		if !alreadyExpired {
			expiryDisableErr = expireQuotaClients(ctx, quota, clients)
		}
		return errors.Join(expiryDisableErr, expirySyncErr, maintainExpiredQuotaClients(ctx, &quota, clients, now))
	}
	// An unavailable expiry endpoint must not prevent accounting for other
	// clients or enforcing a confirmed quota. It must still block recovery.
	if quota.ExpiryBlocked && expirySyncErr == nil {
		if err := models.DB.Model(&quota).Updates(map[string]any{
			"expiry_blocked": false, "recovering": true,
		}).Error; err != nil {
			return err
		}
		quota.Recovering = true
	}
	if err := resetQuotaCycle(models.DB, &quota, clients, now()); err != nil {
		return err
	}
	recovering := quota.Exhausted && (quota.TrafficUnavailable || quota.Recovering)
	if quota.Exhausted && !recovering && !manual {
		return errors.Join(expirySyncErr, disableQuotaClients(ctx, clients))
	}
	var refreshErr error
	for i := range clients {
		client := &clients[i]
		if client.ProvisionPending {
			continue
		}
		traffic, err := refreshBoundClientTraffic(ctx, client, now)
		if resetErr := resetQuotaCycle(models.DB, &quota, clients, now()); resetErr != nil {
			if quotaExpired(quota, now()) {
				return errors.Join(resetErr, expireQuotaClients(ctx, quota, clients))
			}
			return resetErr
		}
		recovering = quota.Exhausted && (quota.TrafficUnavailable || quota.Recovering)
		if err != nil {
			if quotaExpired(quota, now()) {
				return errors.Join(err, expireQuotaClients(ctx, quota, clients))
			}
			refreshErr = errors.Join(refreshErr, fmt.Errorf("client %s: %w", client.UUID, err))
			if quota.TotalBytes > 0 {
				client.TrafficFailures++
				if err := models.DB.Model(client).Update("traffic_failures", client.TrafficFailures).Error; err != nil {
					return err
				}
			}
			continue
		}
		client.TrafficFailures = 0
		if err := saveQuotaClientTraffic(client, traffic); err != nil {
			return err
		}
		if quotaExpired(quota, now()) {
			return expireQuotaClients(ctx, quota, clients)
		}
	}
	// Reload baselines changed during rollover, rename, or legacy refresh.
	var accountingClients []models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ?", id).Find(&accountingClients).Error; err != nil {
		return err
	}
	_, up, down, err := quotaUsage(models.DB, quota, accountingClients)
	if err != nil {
		return err
	}
	usage := saturatedAdd(up, down)
	if quota.TotalBytes > 0 && usage >= quota.TotalBytes {
		if err := models.DB.Model(&quota).Updates(map[string]any{"exhausted": true, "recovering": false, "traffic_unavailable": false}).Error; err != nil {
			return err
		}
		return errors.Join(expirySyncErr, refreshErr, disableQuotaClients(ctx, clients))
	}
	if expirySyncErr != nil {
		return errors.Join(expirySyncErr, refreshErr)
	}
	if refreshErr != nil && (!quota.Exhausted || recovering) {
		return refreshErr
	}
	if recovering {
		return restoreQuotaClients(ctx, quota, clients, now)
	}
	if quota.Exhausted {
		return errors.Join(refreshErr, disableQuotaClients(ctx, clients))
	}
	return errors.Join(renameLegacyXPanelClients(ctx, id, clients), reconcileSubscriptionRelayBindings(ctx, id))
}

var errExpirySyncPending = errors.New("X-Panel expiry synchronization is continuing in the background")

func syncQuotaClientExpiries(ctx context.Context, quota *models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now func() time.Time) error {
	if len(clients) == 0 {
		return nil
	}
	ordered := append([]models.SubscriptionClientBinding(nil), clients...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].UUID < ordered[j].UUID })
	// Changing the date or the set of clients invalidates an unfinished pass.
	type identity struct {
		UUID, Panel string
		Inbound     int
	}
	identities := make([]identity, 0, len(ordered))
	for _, client := range ordered {
		identities = append(identities, identity{client.UUID, client.PanelURL, client.InboundID})
	}
	expiry := panelExpiryMillis(quota.ExpiryDate)
	encoded, _ := json.Marshal(struct {
		Expiry  int64
		Clients []identity
	}{expiry, identities})
	key := fmt.Sprintf("%x", sha256.Sum256(encoded))
	if quota.ExpirySyncKey != key {
		quota.ExpirySyncKey, quota.ExpirySyncCursor, quota.ExpirySyncError = key, "", ""
		quota.ExpirySyncPassFailed = false
	}
	start := sort.Search(len(ordered), func(i int) bool { return ordered[i].UUID > quota.ExpirySyncCursor })
	if start == len(ordered) {
		start = 0
		quota.ExpirySyncPassFailed, quota.ExpirySyncError = false, ""
	}
	end := min(start+quotaDisableBatchSize, len(ordered))
	var result error
	for _, client := range ordered[start:end] {
		if quotaExpired(*quota, now()) || ctx.Err() != nil {
			result = errors.Join(result, ctx.Err(), errExpirySyncPending)
			break
		}
		clientCtx, cancel := context.WithTimeout(ctx, quotaDisableClientTimeout)
		err := syncPanelClientExpiry(clientCtx, client, expiry)
		cancel()
		if err != nil {
			quota.ExpirySyncPassFailed = true
			quota.ExpirySyncError = fmt.Sprintf("client %s expiry: %v", client.UUID, err)
			result = errors.Join(result, errors.New(quota.ExpirySyncError))
		}
		quota.ExpirySyncCursor = client.UUID
	}
	complete := quota.ExpirySyncCursor == ordered[len(ordered)-1].UUID
	if complete {
		if quota.ExpirySyncPassFailed && result == nil {
			result = errors.New(quota.ExpirySyncError)
		}
		quota.ExpirySyncCursor = ""
		quota.ExpirySyncPassFailed, quota.ExpirySyncError = false, ""
	} else {
		result = errors.Join(result, errExpirySyncPending)
	}
	if err := models.DB.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", quota.SubscriptionID).
		Updates(map[string]any{"expiry_sync_key": quota.ExpirySyncKey, "expiry_sync_cursor": quota.ExpirySyncCursor,
			"expiry_sync_pass_failed": quota.ExpirySyncPassFailed, "expiry_sync_error": quota.ExpirySyncError}).Error; err != nil {
		return errors.Join(result, err)
	}
	return result
}

// Keep final counters and panel expiry in sync in bounded batches. The
// cursor is durable so a slow client cannot starve the rest after a restart.
func maintainExpiredQuotaClients(ctx context.Context, quota *models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now func() time.Time) error {
	if len(clients) == 0 {
		return nil
	}
	ordered := append([]models.SubscriptionClientBinding(nil), clients...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].UUID < ordered[j].UUID })
	expiry := panelExpiryMillis(quota.ExpiryDate)
	if quota.ExpiryMaintenanceDeadline != expiry {
		quota.ExpiryMaintenanceDeadline = expiry
		quota.ExpiryMaintenanceCursor = ""
	}
	start := sort.Search(len(ordered), func(i int) bool { return ordered[i].UUID > quota.ExpiryMaintenanceCursor })
	if start == len(ordered) {
		start = 0
	}
	end := min(start+quotaDisableBatchSize, len(ordered))
	var result error
	for _, client := range ordered[start:end] {
		clientCtx, cancel := context.WithTimeout(ctx, quotaDisableClientTimeout)
		if quota.PanelExpiryManaged || quota.ExpiryDate != "" {
			result = errors.Join(result, syncPanelClientExpiry(clientCtx, client, expiry))
		}
		result = errors.Join(result, collectExpiredQuotaTraffic(clientCtx, quota, []models.SubscriptionClientBinding{client}, now))
		cancel()
		quota.ExpiryMaintenanceCursor = client.UUID
	}
	if end == len(ordered) {
		quota.ExpiryMaintenanceCursor = ""
	} else {
		result = errors.Join(result, errQuotaDisablePending)
	}
	if err := models.DB.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", quota.SubscriptionID).
		Updates(map[string]any{"expiry_maintenance_cursor": quota.ExpiryMaintenanceCursor, "expiry_maintenance_deadline": expiry}).Error; err != nil {
		return errors.Join(result, err)
	}
	return result
}

func collectExpiredQuotaTraffic(ctx context.Context, quota *models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now func() time.Time) error {
	var result error
	for i := range clients {
		client := &clients[i]
		if client.ProvisionPending {
			continue
		}
		if client.RenameState == renameSent {
			if err := completeXPanelClientRenameWithClock(ctx, client, now); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}
		traffic, err := readPanelTraffic(ctx, *client)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("client %s: %w", client.UUID, err))
			continue
		}
		// Roll over using the previous sample before persisting a new one.
		at := now()
		if quota.NextResetAt > 0 && at.Unix() >= quota.NextResetAt {
			var allClients []models.SubscriptionClientBinding
			if err := models.DB.Where("subscription_id = ?", quota.SubscriptionID).Find(&allClients).Error; err != nil {
				return errors.Join(result, err)
			}
			if err := resetQuotaCycle(models.DB, quota, allClients, at); err != nil {
				return errors.Join(result, err)
			}
		}
		if err := saveQuotaClientTraffic(client, traffic); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func expireQuotaClients(ctx context.Context, quota models.SubscriptionQuota, clients []models.SubscriptionClientBinding) error {
	if !quota.ExpiryBlocked || !quota.Exhausted || quota.Recovering {
		if err := models.DB.Model(&quota).Updates(map[string]any{
			"expiry_blocked": true, "exhausted": true, "recovering": false,
		}).Error; err != nil {
			return err
		}
	}
	return disableQuotaClients(ctx, clients)
}

func restoreQuotaClients(ctx context.Context, quota models.SubscriptionQuota, clients []models.SubscriptionClientBinding, now func() time.Time) error {
	if quotaExpired(quota, now()) {
		return expireQuotaClients(ctx, quota, clients)
	}
	if err := models.DB.Model(&quota).Update("recovering", true).Error; err != nil {
		return err
	}
	var pending bool
	for _, client := range clients {
		if quotaExpired(quota, now()) {
			return expireQuotaClients(ctx, quota, clients)
		}
		if client.InboundID > 0 {
			if err := resolveXPanelProvisionWrite(ctx, &client); err != nil {
				return err
			}
			if err := resolveXPanelEnableWrite(ctx, &client); err != nil {
				return err
			}
		}
		if client.RestartPending || client.RestartBatchID != 0 {
			pending = true
			continue
		}
		if client.InboundID == 0 {
			disabled, err := threeXUIClientDisabled(ctx, client)
			if err != nil {
				return err
			}
			if disabled {
				if quotaExpired(quota, now()) {
					return expireQuotaClients(ctx, quota, clients)
				}
				if err := panelRequest(ctx, client, http.MethodPost, "update", map[string]bool{"enable": true}, nil); err != nil {
					return err
				}
				disabled, err = threeXUIClientDisabled(ctx, client)
				if err != nil {
					return err
				}
				if disabled {
					return errors.New("3X-UI did not confirm client enable")
				}
			}
			if err := models.DB.Model(&client).Update("blocked", false).Error; err != nil {
				return err
			}
			continue
		}
		disabled, err := xPanelClientDisabled(ctx, client)
		if client.ProvisionPending && errors.Is(err, errXPanelClientMissing) {
			continue
		}
		if err != nil {
			return err
		}
		if disabled {
			if err := models.DB.Model(&client).Update("blocked", true).Error; err != nil {
				return err
			}
			client.Blocked = true
			writeErr := setXPanelClientEnabled(ctx, client, true, func() bool {
				return !quotaExpired(quota, now())
			})
			if quotaExpired(quota, now()) {
				return expireQuotaClients(ctx, quota, clients)
			}
			disabled, err = xPanelClientDisabled(ctx, client)
			if err != nil || disabled {
				return errors.Join(writeErr, err, errors.New("X-Panel did not confirm client enable"))
			}
		}
		if quotaExpired(quota, now()) {
			return expireQuotaClients(ctx, quota, clients)
		}
		if client.Blocked || client.RuntimeBlocked {
			if err := models.DB.Model(&client).Update("restart_pending", true).Error; err != nil {
				return err
			}
			pending = true
		}
	}
	if quotaExpired(quota, now()) {
		return expireQuotaClients(ctx, quota, clients)
	}
	if pending {
		return nil
	}
	return models.DB.Model(&quota).Updates(map[string]any{"exhausted": false, "traffic_unavailable": false, "recovering": false}).Error
}

func SubscriptionQuotaRefresh(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.Status(http.StatusBadRequest)
		return
	}
	defer lockSubscriptionQuota(id)()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if err := refreshQuotaUsage(ctx, id, true); err != nil {
		log.Printf("manual subscription quota refresh %d: %v", id, err)
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}

var errQuotaDisablePending = errors.New("client disable is continuing in the background")

const quotaDisableBatchSize = 2
const quotaDisableClientTimeout = 10 * time.Second

func disableQuotaClients(ctx context.Context, clients []models.SubscriptionClientBinding) error {
	if len(clients) == 0 {
		return nil
	}
	id := clients[0].SubscriptionID
	var quota models.SubscriptionQuota
	if err := models.DB.First(&quota, "subscription_id = ?", id).Error; err != nil {
		return err
	}
	// Stable ordering and a persisted cursor prevent an unavailable panel
	// near the start of the list from starving the remaining clients.
	ordered := append([]models.SubscriptionClientBinding(nil), clients...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].UUID < ordered[j].UUID })
	start := sort.Search(len(ordered), func(i int) bool { return ordered[i].UUID > quota.DisableCursor })
	if start == len(ordered) {
		start = 0
		quota.DisablePassFailed = false
	}
	var result error
	end := min(start+quotaDisableBatchSize, len(ordered))
	for _, client := range ordered[start:end] {
		// A cancelled refresh must not cancel a confirmed disable.
		disableCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDisableClientTimeout)
		err := disableQuotaClientBatch(disableCtx, []models.SubscriptionClientBinding{client})
		cancel()
		result = errors.Join(result, err)
		quota.DisablePassFailed = quota.DisablePassFailed || err != nil
		quota.DisableCursor = client.UUID
		if err := models.DB.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", id).
			Updates(map[string]any{"disable_cursor": quota.DisableCursor, "disable_pass_failed": quota.DisablePassFailed}).Error; err != nil {
			return errors.Join(result, err)
		}
	}
	if end < len(ordered) {
		return errors.Join(result, errQuotaDisablePending)
	}
	failed := quota.DisablePassFailed
	if err := models.DB.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", id).
		Updates(map[string]any{"disable_cursor": "", "disable_pass_failed": false}).Error; err != nil {
		return errors.Join(result, err)
	}
	if failed {
		return errors.Join(result, errQuotaDisablePending)
	}
	return result
}

func disableQuotaClientBatch(ctx context.Context, clients []models.SubscriptionClientBinding) error {
	var result error
	for _, client := range clients {
		if client.InboundID == 0 {
			disabled, err := threeXUIClientDisabled(ctx, client)
			if err == nil && !disabled {
				writeErr := panelRequest(ctx, client, http.MethodPost, "update", map[string]bool{"enable": false}, nil)
				disabled, err = threeXUIClientDisabled(ctx, client)
				if !disabled {
					err = errors.Join(writeErr, err, errors.New("3X-UI did not confirm client disable"))
				}
			}
			if err == nil && client.Blocked != disabled {
				err = models.DB.Model(&client).Update("blocked", disabled).Error
			}
			result = errors.Join(result, err)
			continue
		}
		if err := resolveXPanelProvisionWrite(ctx, &client); err != nil {
			result = errors.Join(result, err)
			continue
		}
		if err := resolveXPanelEnableWrite(ctx, &client); err != nil {
			result = errors.Join(result, err)
			continue
		}
		// A late remote write can re-enable a client even while a restart is
		// queued. Check the panel again instead of trusting the pending flag.
		disabled, err := xPanelClientDisabled(ctx, client)
		if client.ProvisionPending && errors.Is(err, errXPanelClientMissing) {
			continue
		}
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if disabled && (client.RuntimeBlocked || client.RestartPending || client.RestartBatchID != 0) {
			continue
		}
		// Clear stale confirmation before reapplying the change.
		if client.Blocked || client.RuntimeBlocked {
			if err := models.DB.Model(&client).Updates(map[string]any{"blocked": false, "runtime_blocked": false}).Error; err != nil {
				result = errors.Join(result, err)
				continue
			}
		}
		if !disabled {
			writeErr := setXPanelClientEnabled(ctx, client, false, nil)
			disabled, err = xPanelClientDisabled(ctx, client)
			if !disabled {
				err = errors.Join(writeErr, err, errors.New("X-Panel did not confirm client disable"))
			}
		}
		if err != nil || !disabled {
			result = errors.Join(result, err)
			continue
		}
		if client.RestartBatchID == 0 {
			err = models.DB.Model(&client).Where("restart_batch_id = 0 OR restart_batch_id IS NULL").Update("restart_pending", true).Error
			result = errors.Join(result, err)
		}
	}
	return result
}

func threeXUIClientDisabled(ctx context.Context, binding models.SubscriptionClientBinding) (bool, error) {
	type clientState struct {
		ID      string `json:"id"`
		Enabled *bool  `json:"enable"`
	}
	var response struct {
		clientState
		Client *clientState `json:"client"`
	}
	if err := panelRequest(ctx, binding, http.MethodGet, "get", nil, &response); err != nil {
		return false, err
	}
	state := &response.clientState
	if response.Client != nil {
		state = response.Client
	}
	if !strings.EqualFold(state.ID, binding.UUID) || state.Enabled == nil {
		return false, errors.New("3X-UI client identity or enable flag could not be verified")
	}
	return !*state.Enabled, nil
}

func StartSubscriptionQuotaMonitor() {
	go monitorXPanelRestarts()
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var active sync.Map
		lastDispatch := make(map[int]time.Time)
		workers := make(chan struct{}, 8)
		for {
			var ids []int
			err := models.DB.Model(&models.SubscriptionQuota{}).Order("exhausted DESC, provisioning ASC, subscription_id ASC").Pluck("subscription_id", &ids).Error
			if err != nil {
				log.Printf("load subscription quota tasks: %v", err)
			}
			// A newly expired subscription must not wait behind ordinary traffic
			// polls when all workers are busy. Already blocked subscriptions retain
			// their normal retry order so a failing panel cannot starve other work.
			var newlyExpired []int
			if err := models.DB.Model(&models.SubscriptionQuota{}).
				Where("expiry_date <> '' AND expiry_date < ? AND COALESCE(expiry_blocked, 0) = 0", time.Now().In(time.Local).Format(time.DateOnly)).
				Pluck("subscription_id", &newlyExpired).Error; err != nil {
				log.Printf("load expired subscription quota tasks: %v", err)
			}
			expiredPriority := make(map[int]bool, len(newlyExpired))
			for _, id := range newlyExpired {
				expiredPriority[id] = true
			}
			// Oldest dispatch first within each priority group.
			sort.SliceStable(ids, func(i, j int) bool {
				if expiredPriority[ids[i]] != expiredPriority[ids[j]] {
					return expiredPriority[ids[i]]
				}
				return lastDispatch[ids[i]].Before(lastDispatch[ids[j]])
			})
			for _, id := range ids {
				if _, busy := active.LoadOrStore(id, true); busy {
					continue
				}
				select {
				case workers <- struct{}{}:
					lastDispatch[id] = time.Now()
					go func(id int) {
						defer func() { active.Delete(id); <-workers }()
						unlock := lockSubscriptionQuota(id)
						defer unlock()
						if err := refreshSubscriptionQuota(context.Background(), id); err != nil {
							log.Printf("refresh subscription quota %d: %v", id, err)
						}
					}(id)
				default:
					active.Delete(id)
				}
			}
			<-ticker.C
		}
	}()
}

type quotaClientView struct {
	CycleUsageBytes *int64 `json:"cycle_usage_bytes"`
	models.SubscriptionClientBinding
	NodeName  string `json:"node_name"`
	RouteName string `json:"route_name"`
}

func describeQuotaClients(subscriptionID int, clients []models.SubscriptionClientBinding) ([]quotaClientView, error) {
	views := make([]quotaClientView, 0, len(clients))
	var routeIDs []uint
	hasManaged := false
	for _, client := range clients {
		if client.RelayRouteID != 0 {
			routeIDs = append(routeIDs, client.RelayRouteID)
		}
		hasManaged = hasManaged || client.SourceUUID != ""
	}
	nodesByID := make(map[int]string)
	type sourceKey struct{ panel, uuid string }
	nodesBySource := make(map[sourceKey]string)
	if hasManaged {
		var selectedIDs []int
		if err := models.DB.Table("subcription_nodes").Where("subcription_id = ?", subscriptionID).Pluck("node_id", &selectedIDs).Error; err != nil {
			return nil, err
		}
		selected := make(map[int]bool, len(selectedIDs))
		for _, id := range selectedIDs {
			selected[id] = true
		}
		preferred := make(map[sourceKey]bool)
		var nodes []models.Node
		if err := models.DB.Select("id", "name", "link", "panel_url").Order("id").Find(&nodes).Error; err != nil {
			return nil, err
		}
		for _, node := range nodes {
			nodesByID[node.ID] = node.Name
			for _, link := range strings.Split(node.Link, ",") {
				uuid := subscriptionNodeUUID(strings.TrimSpace(link))
				if uuid != "" {
					key := sourceKey{strings.TrimRight(node.PanelURL, "/"), uuid}
					if nodesBySource[key] == "" || (selected[node.ID] && !preferred[key]) {
						nodesBySource[key] = node.Name
						preferred[key] = selected[node.ID]
					}
				}
			}
		}
	}
	routesByID := make(map[uint]models.RelayRoute)
	if len(routeIDs) != 0 {
		var routes []models.RelayRoute
		if err := models.DB.Unscoped().Select("id", "name", "landing_node_id").Find(&routes, routeIDs).Error; err != nil {
			return nil, err
		}
		for _, route := range routes {
			routesByID[route.ID] = route
		}
	}
	for _, client := range clients {
		view := quotaClientView{SubscriptionClientBinding: client, NodeName: nodesBySource[sourceKey{strings.TrimRight(client.PanelURL, "/"), client.SourceUUID}]}
		if route, ok := routesByID[client.RelayRouteID]; ok {
			view.RouteName = route.Name
			if landing := nodesByID[route.LandingNodeID]; landing != "" {
				view.NodeName = landing
			}
		}
		views = append(views, view)
	}
	return views, nil
}

func SubscriptionQuotaGet(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	quota := models.SubscriptionQuota{SubscriptionID: id}
	var clients []models.SubscriptionClientBinding
	var totalUsage, up, down int64
	err = models.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&quota, "subscription_id = ?", id).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		resetAt, resetDate, err := quotaResetBoundary(quota)
		if err != nil {
			return err
		}
		quota.NextResetAt, quota.NextResetDate = resetAt, resetDate
		if err := tx.Where("subscription_id = ?", id).Order("uuid").Find(&clients).Error; err != nil {
			return err
		}
		var usageErr error
		totalUsage, up, down, usageErr = quotaUsage(tx, quota, clients)
		return usageErr
	})
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	var batches []models.XPanelRestartBatch
	if err := models.DB.Where("id IN (?)", models.DB.Model(&models.SubscriptionClientBinding{}).
		Select("restart_batch_id").Where("subscription_id = ?", id)).Find(&batches).Error; err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	restarts := make([]gin.H, 0, len(batches))
	recoverBefore := time.Now().Add(-restartRecoveryDelay).Unix()
	for _, batch := range batches {
		restarts = append(restarts, gin.H{"id": batch.ID, "panel_url": batch.PanelURL, "state": batch.State, "attempt": batch.Attempt,
			"recoverable": batch.State == restartSending && batch.SentAt <= recoverBefore})
	}
	views, err := describeQuotaClients(id, clients)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	for i := range views {
		client := &views[i]
		// Older resets kept only subscription totals, so the individual
		// baselines become available at the next reset.
		if client.ClientCycleKnown || (quota.CycleUpload == 0 && quota.CycleDownload == 0) {
			usage := saturatedAdd(max(0, client.Upload-client.ClientCycleUpload), max(0, client.Download-client.ClientCycleDownload))
			client.CycleUsageBytes = &usage
		}
	}
	cycleUsage := saturatedAdd(up, down)
	nextResetLocal := ""
	if quota.NextResetAt > 0 {
		reset := time.Unix(quota.NextResetAt, 0).In(time.Local)
		nextResetLocal = reset.Format("2006-01-02 15:04 (UTC-07:00)")
		if zone := time.Local.String(); zone != "Local" {
			nextResetLocal += " " + zone
		}
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"quota": quota, "clients": views, "restart_batches": restarts, "usage_pending": quota.Provisioning || quota.ActivationConfig != "", "next_reset_local": nextResetLocal, "total_usage_bytes": totalUsage, "cycle_usage_bytes": cycleUsage}})
}

func SubscriptionQuotaSet(c *gin.Context) {
	var req struct {
		Total    int64                 `json:"total_bytes"`
		Schedule *models.QuotaSchedule `json:"schedule"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || c.ShouldBindJSON(&req) != nil || req.Total < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid subscription quota"})
		return
	}
	if req.Schedule != nil {
		if err := validateQuotaSchedule(req.Schedule); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"msg": err.Error()})
			return
		}
	}
	defer lockSubscriptionQuota(id)()
	if err := models.DB.First(&models.Subcription{}, id).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if req.Total == 0 {
		var managed int64
		if err := models.DB.Model(&models.SubscriptionClientBinding{}).Where("subscription_id = ? AND inbound_id > 0", id).Count(&managed).Error; err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		if managed != 0 {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Managed X-Panel subscriptions require a positive quota"})
			return
		}
	}
	quota := models.SubscriptionQuota{SubscriptionID: id}
	err = models.DB.FirstOrCreate(&quota, "subscription_id = ?", id).Error
	if err == nil {
		updates := map[string]any{"total_bytes": req.Total}
		if req.Schedule != nil {
			if quota.ExpiryDate != req.Schedule.ExpiryDate {
				var uncertain int64
				if err := models.DB.Model(&models.SubscriptionClientBinding{}).
					Where("subscription_id = ? AND (rename_state = ? OR expiry_write_pending = ? OR enable_write_pending = ? OR provision_write_pending = ?)", id, renameSent, true, true, true).Count(&uncertain).Error; err != nil {
					c.Status(http.StatusInternalServerError)
					return
				}
				if uncertain > 0 {
					c.JSON(http.StatusConflict, gin.H{"msg": "Confirm pending X-Panel changes before changing the expiry date"})
					return
				}
			}
			updates["panel_expiry_managed"] = quota.PanelExpiryManaged || quota.ExpiryDate != "" || req.Schedule.ExpiryDate != ""
			updates["expiry_date"] = req.Schedule.ExpiryDate
			updates["reset_cycle"] = req.Schedule.ResetCycle
			updates["reset_days"] = req.Schedule.ResetDays
			if quota.ResetCycle != req.Schedule.ResetCycle || quota.ResetDays != req.Schedule.ResetDays {
				next, date := nextQuotaReset(*req.Schedule, time.Now())
				updates["next_reset_at"] = next
				updates["next_reset_date"] = date
			}
		}
		if quota.ActivationConfig != "" {
			c.JSON(http.StatusConflict, gin.H{"msg": models.ErrSubscriptionActivationPending.Error()})
			return
		}
		err = models.DB.Model(&quota).Updates(updates).Error
		if err == nil {
			err = models.DB.First(&quota, id).Error
		}
	}
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": quota})
}

func SubscriptionClientBind(c *gin.Context) {
	var req struct {
		UUID     string `json:"uuid"`
		PanelURL string `json:"panel_url"`
		Email    string `json:"email"`
		Token    string `json:"token"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || c.ShouldBindJSON(&req) != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	req.UUID = strings.ToLower(strings.TrimSpace(req.UUID))
	u, err := url.Parse(req.PanelURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || utils.ValidatePublicHTTPURL(req.PanelURL) != nil ||
		!clientUUID.MatchString(req.UUID) || strings.TrimSpace(req.Email) == "" || req.Email == "." || req.Email == ".." || strings.ContainsAny(req.Email, "/\\") || strings.TrimSpace(req.Token) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid 3X-UI binding"})
		return
	}
	ciphertext, err := encryptSubscriptionToken(req.Token)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	var sub models.Subcription
	if err := models.DB.Preload("Nodes").Preload("RelayRoutes").First(&sub, id).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	if !subscriptionContainsUUID(sub, req.UUID) {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Select a VMess or VLESS node with this UUID in the subscription first"})
		return
	}
	binding := models.SubscriptionClientBinding{UUID: req.UUID, SubscriptionID: id, PanelURL: req.PanelURL, Email: req.Email, Token: ciphertext}
	traffic, err := readPanelTraffic(c.Request.Context(), binding)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	applyPanelTraffic(&binding, traffic)
	defer lockSubscriptionQuota(id)()
	err = models.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&models.Subcription{}, id).Error; err != nil {
			return err
		}
		quota := models.SubscriptionQuota{SubscriptionID: id}
		if err := tx.FirstOrCreate(&quota, "subscription_id = ?", id).Error; err != nil {
			return err
		}
		return tx.Create(&binding).Error
	})
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"msg": "UUID already bound or subscription unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": binding})
}

func SubscriptionClientSetLimit(c *gin.Context) {
	var req struct {
		Total int64 `json:"total_bytes"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Total < 0 {
		c.Status(http.StatusBadRequest)
		return
	}
	id, parseErr := strconv.Atoi(c.Param("id"))
	if parseErr != nil || id <= 0 {
		c.Status(http.StatusBadRequest)
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	if err := models.DB.First(&binding, "subscription_id = ? AND uuid = ?", c.Param("id"), c.Param("uuid")).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	var quota models.SubscriptionQuota
	if err := models.DB.First(&quota, "subscription_id = ?", binding.SubscriptionID).Error; err != nil || quota.Exhausted {
		c.JSON(http.StatusConflict, gin.H{"msg": "Subscription quota is exhausted or unavailable"})
		return
	}
	if binding.InboundID > 0 {
		c.JSON(http.StatusConflict, gin.H{"msg": "Manage X-Panel usage through the subscription quota"})
		return
	}
	if _, err := readPanelTraffic(c.Request.Context(), binding); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	if err := panelRequest(c.Request.Context(), binding, http.MethodPost, "update", map[string]int64{"totalGB": req.Total}, nil); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	if err := models.DB.Model(&binding).Update("total", req.Total).Error; err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}

func subscriptionQuotaInfo(id int) string {
	return subscriptionQuotaInfoFrom(models.DB, id)
}

func subscriptionQuotaInfoFrom(db *gorm.DB, id int) string {
	var quota models.SubscriptionQuota
	if err := db.First(&quota, "subscription_id = ?", id).Error; err != nil {
		return ""
	}
	var clients []models.SubscriptionClientBinding
	if err := db.Where("subscription_id = ? AND provision_pending = ?", id, false).Find(&clients).Error; err != nil {
		return ""
	}
	type traffic struct{ up, down, total, expiry int64 }
	var best traffic
	remaining := func(value traffic) int64 {
		if value.total <= 0 {
			return math.MaxInt64
		}
		return max(0, value.total-saturatedAdd(value.up, value.down))
	}
	var earliestExpiry int64
	if expiry := quotaExpiryAt(quota.ExpiryDate); !expiry.IsZero() {
		earliestExpiry = expiry.Unix()
	}
	aggregate := traffic{total: quota.TotalBytes}
	for _, client := range clients {
		candidate := traffic{up: client.Upload, down: client.Download, total: client.Total, expiry: client.Expiry / 1000}
		if client.PanelSampleInitialized {
			candidate.up, candidate.down = client.LastPanelUpload, client.LastPanelDownload
		}
		if candidate.expiry > 0 && (earliestExpiry == 0 || candidate.expiry < earliestExpiry) {
			earliestExpiry = candidate.expiry
		}
		if remaining(candidate) < remaining(best) {
			best = candidate
		}
	}
	_, up, down, err := quotaUsage(db, quota, clients)
	if err != nil {
		return ""
	}
	aggregate.up, aggregate.down = up, down
	if quota.Exhausted && !quota.TrafficUnavailable && aggregate.total <= 0 {
		aggregate.total = max(1, saturatedAdd(aggregate.up, aggregate.down))
	}
	if quota.Exhausted && !quota.TrafficUnavailable && saturatedAdd(aggregate.up, aggregate.down) < aggregate.total {
		aggregate.down = aggregate.total - aggregate.up
	}
	if quota.Exhausted || remaining(aggregate) < remaining(best) {
		best = aggregate
	}
	if best.total == 0 && len(clients) == 0 && earliestExpiry == 0 {
		return ""
	}
	return fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", best.up, best.down, best.total, earliestExpiry)
}

func subscriptionNodeUUID(link string) string {
	if strings.HasPrefix(link, "vmess://") {
		value, err := node.DecodeVMESSURL(link)
		if err == nil {
			return strings.ToLower(value.Id)
		}
	}
	if strings.HasPrefix(link, "vless://") {
		value, err := node.DecodeVLESSURL(link)
		if err == nil {
			return strings.ToLower(value.Uuid)
		}
	}
	return ""
}

type subscriptionBindingKey struct {
	source  string
	routeID uint
}

func filterSubscriptionBindings(db *gorm.DB, id int, links, names []string, routeIDs []uint) ([]string, []string, error) {
	var quota models.SubscriptionQuota
	err := db.First(&quota, "subscription_id = ?", id).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	if quotaExpired(quota, time.Now()) {
		return nil, nil, nil
	}
	if quota.Provisioning {
		return nil, nil, errors.New("X-Panel clients are still being provisioned")
	}
	var managedClients []models.SubscriptionClientBinding
	if err := db.Select("uuid", "source_uuid", "relay_route_id").Where("subscription_id = ? AND source_uuid <> '' AND provision_pending = false", id).Find(&managedClients).Error; err != nil {
		return nil, nil, err
	}
	replacements := make(map[subscriptionBindingKey]string, len(managedClients))
	for _, binding := range managedClients {
		replacements[subscriptionBindingKey{binding.SourceUUID, binding.RelayRouteID}] = binding.UUID
	}
	var ids []string
	for i, link := range links {
		if replacement := replacements[subscriptionBindingKey{subscriptionNodeUUID(strings.TrimSpace(link)), routeIDs[i]}]; replacement != "" {
			updated, err := replaceSubscriptionUUID(strings.TrimSpace(link), replacement)
			if err != nil {
				return nil, nil, err
			}
			links[i] = updated
		}
	}
	for _, link := range links {
		if uuid := subscriptionNodeUUID(link); uuid != "" {
			ids = append(ids, uuid)
		}
	}
	var bindings []models.SubscriptionClientBinding
	if len(ids) > 0 {
		if err := db.Select("uuid", "subscription_id").Where("uuid IN ?", ids).Find(&bindings).Error; err != nil {
			return nil, nil, err
		}
	}
	owners := make(map[string]int, len(bindings))
	for _, binding := range bindings {
		owners[binding.UUID] = binding.SubscriptionID
	}
	var filteredLinks, filteredNames []string
	for i, link := range links {
		owner := owners[subscriptionNodeUUID(link)]
		if owner != 0 && owner != id {
			continue
		}
		if quota.Exhausted || (quota.TotalBytes > 0 && owner != id) {
			continue
		}
		filteredLinks = append(filteredLinks, link)
		filteredNames = append(filteredNames, names[i])
	}
	return filteredLinks, filteredNames, nil
}

func subscriptionContainsUUID(sub models.Subcription, uuid string) bool {
	nodes := sub.Nodes
	var landingIDs []int
	for _, route := range sub.RelayRoutes {
		landingIDs = append(landingIDs, route.LandingNodeID)
	}
	if len(landingIDs) > 0 {
		var landingNodes []models.Node
		if err := models.DB.Find(&landingNodes, "id IN ?", landingIDs).Error; err != nil {
			return false
		}
		nodes = append(nodes, landingNodes...)
	}
	for _, item := range nodes {
		for _, link := range strings.Split(item.Link, ",") {
			if subscriptionNodeUUID(strings.TrimSpace(link)) == uuid {
				return true
			}
		}
	}
	return false
}

func SubscriptionClientUnbind(c *gin.Context) {
	id, parseErr := strconv.Atoi(c.Param("id"))
	if parseErr != nil || id <= 0 {
		c.Status(http.StatusBadRequest)
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	if err := models.DB.First(&binding, "subscription_id = ? AND uuid = ?", c.Param("id"), c.Param("uuid")).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	var quota models.SubscriptionQuota
	if err := models.DB.First(&quota, "subscription_id = ?", binding.SubscriptionID).Error; err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	if (quota.Exhausted && (!binding.Blocked || (binding.InboundID > 0 && !binding.RuntimeBlocked))) || (!quota.Exhausted && quota.TotalBytes > 0) {
		c.JSON(http.StatusConflict, gin.H{"msg": "Disable the active subscription quota before unbinding, or wait for 3X-UI to confirm the client is disabled"})
		return
	}
	if err := models.DB.Delete(&binding).Error; err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
