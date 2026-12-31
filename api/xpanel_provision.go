package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"sublink/models"
	"sublink/node"
	"sublink/utils"

	"gorm.io/gorm"
)

var managedNodeCredentialsMu sync.RWMutex

type xPanelProvisionRequest struct {
	xPanelCredentials
	PanelURL string `json:"panel_url"`
}

func configureManagedNode(ctx context.Context, n *models.Node, raw string) error {
	_, err := verifyManagedNodeCredentials(ctx, n, raw, "", false)
	return err
}

func verifyManagedNodeCredentials(ctx context.Context, n *models.Node, raw, existingPanel string, freshLogin bool) (int, error) {
	var req xPanelProvisionRequest
	if json.Unmarshal([]byte(raw), &req) != nil {
		return 0, errors.New("invalid X-Panel settings")
	}
	if existingPanel != "" {
		if req.PanelURL != "" && strings.TrimRight(req.PanelURL, "/") != strings.TrimRight(existingPanel, "/") {
			return 0, errors.New("Managed node credentials must use the existing X-Panel address")
		}
		req.PanelURL = existingPanel
	}
	u, err := url.Parse(req.PanelURL)
	if err != nil || u.Scheme != "https" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || utils.ValidatePublicHTTPURL(req.PanelURL) != nil || req.Username == "" || req.Password == "" {
		return 0, errors.New("X-Panel HTTPS address and credentials are required")
	}
	if _, err := xPanelTOTP(req.Seed, time.Now()); err != nil {
		return 0, err
	}
	if !clientUUID.MatchString(subscriptionNodeUUID(n.Link)) {
		return 0, errors.New("managed nodes require a VMess or VLESS link")
	}
	plaintext, err := json.Marshal(req.xPanelCredentials)
	if err != nil {
		return 0, err
	}
	token, err := encryptSubscriptionToken(string(plaintext))
	if err != nil {
		return 0, err
	}
	var inbounds []xPanelInbound
	binding := models.SubscriptionClientBinding{PanelURL: req.PanelURL, Token: token}
	if !freshLogin {
		err = xPanelRequest(ctx, binding, http.MethodGet, xPanelInbounds+"/list", nil, &inbounds)
	} else {
		// A cached cookie must not validate a password or TOTP seed edit.
		jar, _ := cookiejar.New(nil)
		session := xPanelSession{jar: jar}
		if err := session.login(ctx, binding.PanelURL, req.xPanelCredentials); err != nil {
			return 0, err
		}
		err = session.call(ctx, binding.PanelURL, http.MethodGet, xPanelInbounds+"/list", nil, &inbounds)
	}
	if err != nil {
		return 0, err
	}
	inboundID, err := managedInboundID(n.Link, inbounds)
	if err != nil {
		return 0, err
	}
	n.Managed, n.PanelURL, n.PanelToken = true, req.PanelURL, token
	return inboundID, nil
}

func managedInboundID(link string, inbounds []xPanelInbound) (int, error) {
	protocol, _, _ := strings.Cut(link, "://")
	source := subscriptionNodeUUID(link)
	var id int
	for _, inbound := range inbounds {
		if inbound.Protocol != protocol {
			continue
		}
		if _, ok := inbound.client(source); !ok {
			continue
		}
		if id != 0 {
			return 0, errors.New("source UUID matches multiple X-Panel inbounds")
		}
		id = inbound.ID
	}
	if id == 0 {
		return 0, errors.New("selected node UUID was not found on this X-Panel")
	}
	return id, nil
}

func prepareXPanelProvision(ctx context.Context, sub models.Subcription, raw string) (*models.SubscriptionQuota, []models.SubscriptionClientBinding, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil, nil
	}
	var req struct {
		TotalBytes int64                 `json:"total_bytes"`
		Schedule   *models.QuotaSchedule `json:"schedule"`
	}
	if json.Unmarshal([]byte(raw), &req) != nil || req.TotalBytes <= 0 {
		return nil, nil, errors.New("a positive total quota is required")
	}
	quota := &models.SubscriptionQuota{TotalBytes: req.TotalBytes, Provisioning: true}
	if req.Schedule != nil {
		if err := validateQuotaSchedule(req.Schedule); err != nil {
			return nil, nil, err
		}
		quota.QuotaSchedule = *req.Schedule
		quota.PanelExpiryManaged = req.Schedule.ExpiryDate != ""
		quota.NextResetAt, quota.NextResetDate = nextQuotaReset(*req.Schedule, time.Now())
	}
	clients, err := prepareMissingXPanelBindings(ctx, sub, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(clients) == 0 {
		return nil, nil, errors.New("usage management requires at least one client")
	}
	return quota, clients, nil
}

func prepareMissingXPanelBindings(ctx context.Context, sub models.Subcription, existing []models.SubscriptionClientBinding) ([]models.SubscriptionClientBinding, error) {
	type target struct {
		node       models.Node
		routeID    uint
		multiplier int
		routeName  string
	}
	var targets []target
	for _, node := range sub.Nodes {
		targets = append(targets, target{node: node, multiplier: 1})
	}
	for _, route := range sub.RelayRoutes {
		var landing models.Node
		if err := models.DB.First(&landing, route.LandingNodeID).Error; err != nil {
			return nil, err
		}
		targets = append(targets, target{landing, route.ID, max(1, route.TrafficMultiplier), route.Name})
	}
	seen := make(map[subscriptionBindingKey]models.SubscriptionClientBinding)
	for _, binding := range existing {
		seen[subscriptionBindingKey{binding.SourceUUID, binding.RelayRouteID}] = binding
	}
	var clients []models.SubscriptionClientBinding
	for _, entry := range targets {
		if !entry.node.Managed || entry.node.PanelURL == "" || entry.node.PanelToken == "" {
			return nil, fmt.Errorf("node %q is not managed", entry.node.Name)
		}
		base := models.SubscriptionClientBinding{PanelURL: entry.node.PanelURL, Token: entry.node.PanelToken}
		var inbounds []xPanelInbound
		for _, rawLink := range strings.Split(entry.node.Link, ",") {
			link := strings.TrimSpace(rawLink)
			source := subscriptionNodeUUID(link)
			if !clientUUID.MatchString(source) {
				return nil, errors.New("usage management requires individual VMess or VLESS node links")
			}
			key := subscriptionBindingKey{source, entry.routeID}
			if saved, ok := seen[key]; ok {
				if saved.PanelURL != base.PanelURL {
					return nil, errors.New("source UUID refers to different X-Panel instances")
				}
				continue
			}
			if inbounds == nil {
				if err := xPanelRequest(ctx, base, http.MethodGet, xPanelInbounds+"/list", nil, &inbounds); err != nil {
					return nil, err
				}
			}
			inboundID, err := managedInboundID(link, inbounds)
			if err != nil {
				return nil, err
			}
			base.InboundID = inboundID
			seen[key] = base
			var randomID [16]byte
			if _, err := rand.Read(randomID[:]); err != nil {
				return nil, err
			}
			binding := base
			randomID[6] = (randomID[6] & 0x0f) | 0x40
			randomID[8] = (randomID[8] & 0x3f) | 0x80
			binding.UUID = fmt.Sprintf("%x-%x-%x-%x-%x", randomID[:4], randomID[4:6], randomID[6:8], randomID[8:10], randomID[10:])
			binding.Email = xPanelClientIdentifier(entry.node, entry.routeID, entry.routeName, binding.UUID)
			binding.SourceUUID = source
			binding.RelayRouteID = entry.routeID
			binding.TrafficMultiplier = entry.multiplier
			// A dedicated UUID starts with zero usage, even mid-cycle.
			binding.ClientCycleKnown = true
			clients = append(clients, binding)
		}
	}
	return clients, nil
}

var xPanelIdentifierSeparator = regexp.MustCompile("[^a-z0-9]+")

func xPanelClientIdentifier(node models.Node, routeID uint, routeName, uuid string) string {
	label := func(name, fallback string) string {
		slug := strings.Trim(xPanelIdentifierSeparator.ReplaceAllString(strings.ToLower(name), "-"), "-")
		if slug == "" {
			return fallback
		}
		return strings.TrimRight(slug[:min(len(slug), 24)], "-")
	}
	prefix := "sublinkx-" + label(node.Name, fmt.Sprintf("node-%d", node.ID))
	if routeID == 0 {
		return prefix + "-direct-" + uuid
	}
	return prefix + "-relay-" + label(routeName, fmt.Sprint(routeID)) + "-" + uuid
}

func loadManagedBindings(id int) ([]models.SubscriptionClientBinding, bool, error) {
	var clients []models.SubscriptionClientBinding
	err := models.DB.Where("subscription_id = ? AND inbound_id > 0 AND source_uuid <> ''", id).Find(&clients).Error
	return clients, len(clients) > 0, err
}

// reconcileSubscriptionRelayBindings also backfills routes saved before edits
// created managed UUIDs. The caller holds the subscription quota lock.
func reconcileSubscriptionRelayBindings(ctx context.Context, id int) error {
	managedNodeCredentialsMu.RLock()
	defer managedNodeCredentialsMu.RUnlock()
	existing, managed, err := loadManagedBindings(id)
	if err != nil || !managed {
		return err
	}
	var quota models.SubscriptionQuota
	err = models.DB.First(&quota, "subscription_id = ?", id).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if quota.ActivationConfig != "" {
		return advanceQuotaActivation(ctx, quota, existing)
	}
	var sub models.Subcription
	err = models.DB.Preload("Nodes").Preload("RelayRoutes", "enabled = ? AND publish_enabled = ?", true, true).First(&sub, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	missing, err := prepareMissingXPanelBindings(ctx, models.Subcription{RelayRoutes: sub.RelayRoutes}, existing)
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		if err := models.DB.Transaction(func(tx *gorm.DB) error {
			return models.SavePendingSubscriptionBindings(tx, id, missing)
		}); err != nil {
			return err
		}
	}
	var pending []models.SubscriptionClientBinding
	if err := models.DB.Where("subscription_id = ? AND provision_pending = ?", id, true).Find(&pending).Error; err != nil {
		return err
	}
	selectedRoutes := make(map[uint]struct{}, len(sub.RelayRoutes))
	for _, route := range sub.RelayRoutes {
		selectedRoutes[route.ID] = struct{}{}
	}
	selectedDirect := make(map[string]struct{})
	for _, node := range sub.Nodes {
		for _, link := range strings.Split(node.Link, ",") {
			selectedDirect[subscriptionNodeUUID(strings.TrimSpace(link))] = struct{}{}
		}
	}
	for _, client := range pending {
		if client.RelayRouteID == 0 {
			if _, ok := selectedDirect[client.SourceUUID]; !ok {
				continue
			}
		} else if _, ok := selectedRoutes[client.RelayRouteID]; !ok {
			continue
		}
		if err := ensureXPanelClients(ctx, []models.SubscriptionClientBinding{client}, quota.QuotaSchedule); err != nil {
			return err
		}
		if err := models.DB.Model(&client).Update("provision_pending", false).Error; err != nil {
			return err
		}
	}
	return nil
}

func ensureXPanelClients(ctx context.Context, clients []models.SubscriptionClientBinding, schedule models.QuotaSchedule) error {
	expiry := panelExpiryMillis(schedule.ExpiryDate)
	for _, binding := range clients {
		if err := models.DB.Where("uuid = ?", binding.UUID).First(&binding).Error; err != nil {
			return err
		}
		var inbound xPanelInbound
		path := fmt.Sprintf("%s/get/%d", xPanelInbounds, binding.InboundID)
		if err := xPanelRequest(ctx, binding, http.MethodGet, path, nil, &inbound); err != nil {
			return err
		}
		if existing, ok := inbound.client(binding.UUID); ok {
			var email string
			_ = json.Unmarshal(existing["email"], &email)
			if email != binding.Email {
				return errors.New("provisioned UUID is already assigned to another account")
			}
			if err := confirmXPanelProvision(binding); err != nil {
				return err
			}
			if expiry != 0 {
				if err := syncPanelClientExpiry(ctx, binding, expiry); err != nil {
					return err
				}
			}
			continue
		}
		if binding.ProvisionWritePending {
			return errors.New("X-Panel client creation is unconfirmed; waiting for the remote result")
		}
		source, ok := inbound.client(binding.SourceUUID)
		if !ok {
			return errors.New("source X-Panel client is missing")
		}
		client := map[string]json.RawMessage{"enable": json.RawMessage("true"), "totalGB": json.RawMessage("0"), "expiryTime": json.RawMessage("0")}
		client["id"], _ = json.Marshal(binding.UUID)
		client["expiryTime"], _ = json.Marshal(expiry)
		if expiry != 0 && time.Now().UnixMilli() >= expiry {
			client["enable"] = json.RawMessage("false")
		}
		client["email"], _ = json.Marshal(binding.Email)
		// Only copy protocol-specific fields. The new account has its own identity and counters.
		for _, field := range []string{"flow", "alterId", "security"} {
			if value, ok := source[field]; ok {
				client[field] = value
			}
		}
		attempt := binding.ProvisionWriteAttempt + 1
		claim := models.DB.Model(&binding).
			Where("COALESCE(provision_write_pending, 0) = 0 AND COALESCE(provision_write_attempt, 0) = ?", binding.ProvisionWriteAttempt).
			Updates(map[string]any{"provision_write_pending": true, "provision_write_attempt": attempt, "provision_write_sent_at": time.Now().Unix()})
		if claim.Error != nil || claim.RowsAffected != 1 {
			return errors.Join(claim.Error, errors.New("X-Panel client creation was already claimed"))
		}
		binding.ProvisionWriteAttempt = attempt
		binding.ProvisionWritePending = true
		sent := false
		writeErr := xPanelSaveClientChecked(ctx, binding, "/addClient", client, false, func() bool {
			var enabled bool
			_ = json.Unmarshal(client["enable"], &enabled)
			if enabled && expiry != 0 && time.Now().UnixMilli() >= expiry {
				return false
			}
			sent = true
			return true
		})
		if !sent {
			clear := models.DB.Model(&binding).Where("provision_write_pending = ? AND provision_write_attempt = ?", true, binding.ProvisionWriteAttempt).
				Update("provision_write_pending", false)
			return errors.Join(writeErr, clear.Error)
		}
		// A failed HTTP request may still have created the client.
		if _, err := xPanelGetClient(ctx, binding); err != nil {
			if writeErr != nil {
				return writeErr
			}
			return err
		}
		if err := confirmXPanelProvision(binding); err != nil {
			return err
		}
		if expiry != 0 {
			if err := syncPanelClientExpiry(ctx, binding, expiry); err != nil {
				return err
			}
		}
	}
	return nil
}

func provisionXPanelClients(ctx context.Context, quota models.SubscriptionQuota, clients []models.SubscriptionClientBinding) error {
	if err := ensureXPanelClients(ctx, clients, quota.QuotaSchedule); err != nil {
		return err
	}
	return models.DB.Model(&quota).Update("provisioning", false).Error
}

func replaceSubscriptionUUID(link, id string) (string, error) {
	if strings.HasPrefix(link, "vmess://") {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(node.Base64Decode(strings.TrimPrefix(link, "vmess://"))), &fields); err != nil {
			return "", err
		}
		fields["id"], _ = json.Marshal(id)
		encoded, err := json.Marshal(fields)
		if err != nil {
			return "", err
		}
		return "vmess://" + node.Base64Encode(string(encoded)), nil
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "vless" {
		return "", errors.New("unsupported managed node link")
	}
	parsed.User = url.User(id)
	return parsed.String(), nil
}
