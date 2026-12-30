// api/subcription.go

package api

import (
	// 导入 json 包，用于解析 config 字符串

	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"net/http"
	"strconv"
	"strings"
	"sublink/middlewares"
	"sublink/models" // 导入 models 包
	"sublink/utils"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func SubTotal(c *gin.Context) {
	var Sub models.Subcription
	subs, err := Sub.List()
	count := len(subs)
	if err != nil {
		c.JSON(500, gin.H{
			"msg": "取得订阅总数失败",
		})
		return
	}
	c.JSON(200, gin.H{
		"code": "00000",
		"data": count,
		"msg":  "取得订阅总数",
	})
}

// 获取订阅列表
func SubGet(c *gin.Context) {
	var Sub models.Subcription
	Subs, err := Sub.List()
	if err != nil {
		c.JSON(500, gin.H{
			"msg": "node list error",
		})
		return
	}
	var managedIDs []int
	if err := models.DB.Model(&models.SubscriptionClientBinding{}).
		Where("inbound_id > 0 AND source_uuid <> ''").
		Distinct().Pluck("subscription_id", &managedIDs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to load subscription usage settings"})
		return
	}
	managed := make(map[int]bool, len(managedIDs))
	for _, id := range managedIDs {
		managed[id] = true
	}
	var pendingIDs []int
	if err := models.DB.Model(&models.SubscriptionQuota{}).
		Where("provisioning = ? OR COALESCE(activation_config, '') <> ''", true).
		Pluck("subscription_id", &pendingIDs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to load subscription activation status"})
		return
	}
	pending := make(map[int]bool, len(pendingIDs))
	for _, id := range pendingIDs {
		pending[id] = true
	}
	type subscriptionView struct {
		models.Subcription
		ManagedUsage bool `json:"managed_usage"`
		UsagePending bool `json:"usage_pending"`
	}
	result := make([]subscriptionView, 0, len(Subs))
	for _, sub := range Subs {
		result = append(result, subscriptionView{Subcription: sub, ManagedUsage: managed[sub.ID], UsagePending: pending[sub.ID]})
	}
	c.JSON(200, gin.H{
		"code": "00000",
		"data": result,
		"msg":  "node get",
	})
}

// 添加订阅
func selectedSubscriptionNodes(c *gin.Context) ([]models.Node, error) {
	var nodes []models.Node
	if raw, ok := c.GetPostForm("node_ids"); ok {
		var ids []int
		if err := json.Unmarshal([]byte(raw), &ids); err != nil || ids == nil {
			return nil, errors.New("node_ids must be an array of node IDs")
		}
		if len(ids) == 0 {
			return nil, nil
		}
		var found []models.Node
		if err := models.DB.Where("id IN ?", ids).Find(&found).Error; err != nil {
			return nil, err
		}
		byID := make(map[int]models.Node, len(found))
		for _, node := range found {
			byID[node.ID] = node
		}
		seen := make(map[int]bool, len(ids))
		for _, id := range ids {
			node, exists := byID[id]
			if !exists {
				return nil, errors.New("A selected node could not be found")
			}
			if !seen[id] {
				nodes = append(nodes, node)
				seen[id] = true
			}
		}
		return nodes, nil
	}
	for _, name := range strings.Split(c.PostForm("nodes"), ",") {
		if strings.TrimSpace(name) == "" {
			continue
		}
		var node models.Node
		if err := models.DB.Where("name = ?", name).First(&node).Error; err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func SubAdd(c *gin.Context) {
	usageSettings := c.PostForm("xpanel_usage")
	key := strings.ToLower(strings.TrimSpace(c.PostForm("creation_key")))
	var creationDigest string
	if key != "" || usageSettings != "" {
		if _, err := hex.DecodeString(key); err != nil || len(key) != 32 {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "A valid subscription creation key is required"})
			return
		}
		secret := middlewares.SecretBytes()
		if len(secret) == 0 {
			c.JSON(http.StatusInternalServerError, gin.H{"msg": "Subscription creation signing key is unavailable"})
			return
		}
		// Keep the legacy upstream field in the digest for in-flight creation retries.
		fields := []string{
			key, c.PostForm("name"), c.PostForm("config"), c.PostForm("nodes"),
			c.PostForm("relay_routes"), strings.TrimSpace(c.PostForm("upstream_subscription_url")), usageSettings,
		}
		if ids, ok := c.GetPostForm("node_ids"); ok {
			fields[3] = ""
			fields = append(fields, ids)
		}
		payload, _ := json.Marshal(fields)
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte("sublinkx:subscription-create:v1\x00"))
		_, _ = mac.Write(payload)
		creationDigest = hex.EncodeToString(mac.Sum(nil))
		if replaySubscriptionCreation(c, key, creationDigest) {
			return
		}
		sameRequest, err := reserveSubscriptionCreation(c.Request.Context(), key, creationDigest)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "Unable to reserve subscription creation key"})
			return
		}
		if !sameRequest {
			c.JSON(http.StatusConflict, gin.H{"msg": "This creation key was cancelled or was already used for different subscription settings"})
			return
		}
		if replaySubscriptionCreation(c, key, creationDigest) {
			return
		}
	}
	name := c.PostForm("name")
	configs := c.PostForm("config") // 这里的 configString 是前端传来的 JSON 字符串
	relayRoutes, routeErr := selectedRelayRoutes(c.PostForm("relay_routes"))
	if routeErr != nil {
		c.JSON(400, gin.H{"msg": routeErr.Error()})
		return
	}

	if usageSettings != "" {
		managedNodeCredentialsMu.RLock()
		defer managedNodeCredentialsMu.RUnlock()
	}
	nodes, err := selectedSubscriptionNodes(c)
	if err != nil {
		c.JSON(400, gin.H{"msg": err.Error()})
		return
	}
	if name == "" || (len(nodes) == 0 && len(relayRoutes) == 0) {
		c.JSON(400, gin.H{"msg": "订阅名称或节点不能为空"})
		return
	}

	sub := models.Subcription{
		Name:        name,
		Config:      configs,
		Nodes:       nodes,
		RelayRoutes: relayRoutes,
	}
	initialToken, err := utils.RandString(subscriptionTokenLength)
	if err != nil {
		c.JSON(500, gin.H{"msg": "生成订阅令牌失败"})
		return
	}
	initialToken = strings.ToLower(initialToken)
	sub.AccessTokenHash = hashSubscriptionToken(initialToken)
	sub.AccessTokenCiphertext, err = encryptSubscriptionToken(initialToken)
	if err != nil {
		c.JSON(500, gin.H{"msg": "生成订阅令牌失败"})
		return
	}
	quota, clients, err := prepareXPanelProvision(c.Request.Context(), sub, usageSettings)
	if err != nil {
		c.JSON(400, gin.H{"msg": err.Error()})
		return
	}
	if key != "" {
		sub.CreationKey = &key
		sub.CreationDigest = creationDigest
	}
	err = sub.AddWithQuota(quota, clients)
	if err != nil {
		if key != "" && replaySubscriptionCreation(c, key, creationDigest) {
			return
		}
		if errors.Is(err, models.ErrSubscriptionCreationUnavailable) {
			c.JSON(http.StatusConflict, gin.H{"msg": "This subscription creation is no longer pending"})
			return
		}
		c.JSON(400, gin.H{
			"msg": "添加订阅失败: " + err.Error(),
		})
		return
	}

	c.JSON(200, gin.H{
		"code": "00000",
		"msg":  "添加订阅成功",
		"data": gin.H{"id": sub.ID},
	})
}

func retrySubscriptionCreationLock(ctx context.Context, operation func(*gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db := models.DB.WithContext(ctx)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := operation(db)
		if !isSubscriptionCreationLock(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func isSubscriptionCreationLock(err error) bool {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return false
	}
	// Extended SQLite result codes retain the primary code in the low byte.
	switch sqliteErr.Code() & 0xff {
	case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
		return true
	default:
		return false
	}
}

func reserveSubscriptionCreation(ctx context.Context, key, digest string) (bool, error) {
	var stored models.SubscriptionCreation
	err := retrySubscriptionCreationLock(ctx, func(db *gorm.DB) error {
		reservation := models.SubscriptionCreation{Key: key, Digest: digest}
		if err := db.Session(&gorm.Session{SkipDefaultTransaction: true}).Clauses(clause.OnConflict{DoNothing: true}).Create(&reservation).Error; err != nil {
			return err
		}
		stored = models.SubscriptionCreation{}
		return db.First(&stored, "creation_key = ?", key).Error
	})
	if err != nil {
		return false, err
	}
	return !stored.Cancelled && hmac.Equal([]byte(stored.Digest), []byte(digest)), nil
}

func findSubscriptionCreation(ctx context.Context, key string) (models.Subcription, error) {
	var existing models.Subcription
	err := retrySubscriptionCreationLock(ctx, func(db *gorm.DB) error {
		existing = models.Subcription{}
		return db.Unscoped().Where("creation_key = ?", key).First(&existing).Error
	})
	return existing, err
}

func subscriptionCreationLookupStatus(err error) int {
	if errors.Is(err, context.DeadlineExceeded) || isSubscriptionCreationLock(err) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func SubCreationStatus(c *gin.Context) {
	key := strings.ToLower(strings.TrimSpace(c.Query("key")))
	if _, err := hex.DecodeString(key); err != nil || len(key) != 32 {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid subscription creation key"})
		return
	}
	existing, err := findSubscriptionCreation(c.Request.Context(), key)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(subscriptionCreationLookupStatus(err), gin.H{"msg": "Unable to check subscription creation status"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"created": err == nil, "id": existing.ID}})
}

func replaySubscriptionCreation(c *gin.Context, key, digest string) bool {
	existing, err := findSubscriptionCreation(c.Request.Context(), key)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return false
	case err != nil:
		c.JSON(subscriptionCreationLookupStatus(err), gin.H{"msg": "Unable to check subscription creation status"})
	case existing.DeletedAt.Valid:
		c.JSON(http.StatusConflict, gin.H{"msg": "The subscription for this creation key was deleted"})
	case existing.CreationDigest == "":
		c.JSON(http.StatusConflict, gin.H{"msg": "This creation key predates request verification. Check creation status to recover the existing subscription."})
	case !hmac.Equal([]byte(existing.CreationDigest), []byte(digest)):
		c.JSON(http.StatusConflict, gin.H{"msg": "This creation key was already used for different subscription settings"})
	default:
		c.JSON(http.StatusOK, gin.H{"code": "00000", "data": gin.H{"id": existing.ID}})
	}
	return true
}

func SubRotateToken(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"msg": "无效的订阅 ID"})
		return
	}
	token, err := utils.RandString(subscriptionTokenLength)
	if err != nil {
		c.JSON(500, gin.H{"msg": "生成订阅令牌失败"})
		return
	}
	token = strings.ToLower(token)
	ciphertext, err := encryptSubscriptionToken(token)
	if err != nil {
		c.JSON(500, gin.H{"msg": "更新订阅令牌失败"})
		return
	}
	result := models.DB.Model(&models.Subcription{}).Where("id = ?", id).Updates(map[string]interface{}{
		"access_token_hash":       hashSubscriptionToken(token),
		"access_token_ciphertext": ciphertext,
	})
	if result.Error != nil {
		c.JSON(500, gin.H{"msg": "更新订阅令牌失败"})
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(404, gin.H{"msg": "订阅不存在"})
		return
	}
	c.JSON(200, gin.H{"code": "00000", "data": gin.H{"token": token}, "msg": "订阅令牌已更新"})
}

func SubGetToken(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"msg": "无效的订阅 ID"})
		return
	}

	var token string
	err = models.DB.Transaction(func(tx *gorm.DB) error {
		var sub models.Subcription
		if err := tx.First(&sub, id).Error; err != nil {
			return err
		}
		if sub.AccessTokenCiphertext != "" {
			token, err = decryptSubscriptionToken(sub.AccessTokenCiphertext)
			return err
		}

		generatedToken, err := utils.RandString(subscriptionTokenLength)
		if err != nil {
			return err
		}
		generatedToken = strings.ToLower(generatedToken)
		ciphertext, err := encryptSubscriptionToken(generatedToken)
		if err != nil {
			return err
		}
		result := tx.Model(&models.Subcription{}).
			Where("id = ? AND access_token_ciphertext = ?", id, "").
			Updates(map[string]interface{}{
				"access_token_hash":       hashSubscriptionToken(generatedToken),
				"access_token_ciphertext": ciphertext,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			token = generatedToken
			return nil
		}

		if err := tx.First(&sub, id).Error; err != nil {
			return err
		}
		token, err = decryptSubscriptionToken(sub.AccessTokenCiphertext)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(404, gin.H{"msg": "订阅不存在"})
		return
	}
	if err != nil {
		c.JSON(500, gin.H{"msg": "读取订阅令牌失败"})
		return
	}
	c.JSON(200, gin.H{"code": "00000", "data": gin.H{"token": token}, "msg": "订阅令牌已读取"})
}

// 更新订阅
func SubUpdate(c *gin.Context) {
	NewName := c.PostForm("name")
	OldName := c.PostForm("oldname")
	configs := c.PostForm("config") // 这里的 configString 是前端传来的 JSON 字符串
	relayRoutes, routeErr := selectedRelayRoutes(c.PostForm("relay_routes"))
	if routeErr != nil {
		c.JSON(400, gin.H{"msg": routeErr.Error()})
		return
	}

	nodes, err := selectedSubscriptionNodes(c)
	if err != nil {
		c.JSON(400, gin.H{"msg": err.Error()})
		return
	}
	if NewName == "" || (len(nodes) == 0 && len(relayRoutes) == 0) {
		c.JSON(400, gin.H{"msg": "订阅名称或节点不能为空"})
		return
	}

	OldSub := models.Subcription{
		Name: OldName,
	}
	NewSub := models.Subcription{
		Name:        NewName,
		Config:      configs,
		Nodes:       nodes,
		RelayRoutes: relayRoutes,
	}

	if err := models.DB.Where("name = ?", OldName).First(&OldSub).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Subscription could not be found"})
		return
	}
	defer lockSubscriptionQuota(OldSub.ID)()
	managedNodeCredentialsMu.RLock()
	defer managedNodeCredentialsMu.RUnlock()
	for i := range NewSub.Nodes {
		if err := models.DB.First(&NewSub.Nodes[i], NewSub.Nodes[i].ID).Error; err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Could not reload the selected node"})
			return
		}
	}
	var activeQuota models.SubscriptionQuota
	err = models.DB.First(&activeQuota, "subscription_id = ?", OldSub.ID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to load subscription quota"})
		return
	}
	if activeQuota.ActivationConfig != "" {
		var staged quotaActivation
		if err := json.Unmarshal([]byte(activeQuota.ActivationConfig), &staged); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to load pending X-Panel activation"})
			return
		}
		var requested struct {
			TotalBytes int64                 `json:"total_bytes"`
			Schedule   *models.QuotaSchedule `json:"schedule"`
		}
		raw := c.PostForm("xpanel_usage")
		if raw != "" && (json.Unmarshal([]byte(raw), &requested) != nil || requested.TotalBytes != staged.TotalBytes) {
			c.JSON(http.StatusConflict, gin.H{"msg": models.ErrSubscriptionActivationPending.Error()})
			return
		}
		if requested.Schedule != nil {
			if validateQuotaSchedule(requested.Schedule) != nil || *requested.Schedule != staged.Schedule {
				c.JSON(http.StatusConflict, gin.H{"msg": models.ErrSubscriptionActivationPending.Error()})
				return
			}
		}
		retry, err := encodeQuotaActivation(NewSub, staged.TotalBytes, staged.Schedule)
		original, marshalErr := json.Marshal(staged)
		if err != nil || marshalErr != nil || retry != string(original) {
			c.JSON(http.StatusConflict, gin.H{"msg": models.ErrSubscriptionActivationPending.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"code": "00000", "msg": "X-Panel usage activation is already pending"})
		return
	}
	existing, managed, err := loadManagedBindings(OldSub.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to load subscription clients"})
		return
	}
	var missing []models.SubscriptionClientBinding
	var enableQuota *models.SubscriptionQuota
	if managed {
		missing, err = prepareMissingXPanelBindings(c.Request.Context(), NewSub, existing)
	} else if usageSettings := strings.TrimSpace(c.PostForm("xpanel_usage")); usageSettings != "" {
		enableQuota, missing, err = prepareXPanelProvision(c.Request.Context(), NewSub, usageSettings)
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"msg": err.Error()})
		return
	}
	var activationConfig string
	if enableQuota != nil {
		activationConfig, err = encodeQuotaActivation(NewSub, enableQuota.TotalBytes, enableQuota.QuotaSchedule)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"msg": "Unable to stage subscription usage settings"})
			return
		}
	}
	err = OldSub.Update(&NewSub, missing, activationConfig)
	if errors.Is(err, models.ErrSubscriptionActivationPending) {
		c.JSON(http.StatusConflict, gin.H{"msg": err.Error()})
		return
	}
	if err != nil {
		c.JSON(400, gin.H{
			"msg": "更新订阅失败: " + err.Error(),
		})
		return
	}

	c.JSON(200, gin.H{
		"code": "00000",
		"msg":  "更新订阅成功",
	})
}

func selectedRelayRoutes(raw string) ([]models.RelayRoute, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var ids []uint
	seen := make(map[uint]struct{})
	for _, value := range strings.Split(raw, ",") {
		parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
		if err != nil || parsed == 0 {
			return nil, errors.New("无效的中转线路 ID")
		}
		id := uint(parsed)
		if _, exists := seen[id]; !exists {
			ids = append(ids, id)
			seen[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var routes []models.RelayRoute
	if err := models.DB.Where("id IN ? AND enabled = ? AND publish_enabled = ?", ids, true, true).Find(&routes).Error; err != nil {
		return nil, err
	}
	if len(routes) != len(ids) {
		return nil, errors.New("所选中转线路不存在、未启用或未允许订阅发布")
	}
	serverIDs := make([]uint, 0, len(routes))
	for _, route := range routes {
		serverIDs = append(serverIDs, route.RelayServerID)
	}
	var servers []models.RelayServer
	if err := models.DB.Where("id IN ? AND enabled = ?", serverIDs, true).Find(&servers).Error; err != nil {
		return nil, err
	}
	enabledServers := make(map[uint]struct{}, len(servers))
	for _, server := range servers {
		enabledServers[server.ID] = struct{}{}
	}
	for _, route := range routes {
		if _, ok := enabledServers[route.RelayServerID]; !ok {
			return nil, errors.New("所选线路的中转服务器未启用")
		}
	}
	byID := make(map[uint]models.RelayRoute, len(routes))
	for _, route := range routes {
		byID[route.ID] = route
	}
	ordered := make([]models.RelayRoute, 0, len(ids))
	for _, id := range ids {
		ordered = append(ordered, byID[id])
	}
	return ordered, nil
}

// 删除订阅 (无需修改)
func SubDel(c *gin.Context) {
	var sub models.Subcription
	id := c.Query("id")
	if id == "" {
		c.JSON(400, gin.H{
			"msg": "id 不能为空",
		})
		return
	}
	x, err := strconv.Atoi(id) // 增加错误检查
	if err != nil {
		c.JSON(400, gin.H{
			"msg": "无效的 ID: " + err.Error(),
		})
		return
	}
	defer lockSubscriptionQuota(x)()
	sub.ID = x
	err = sub.Find()
	if err != nil {
		c.JSON(400, gin.H{
			"msg": "查找订阅失败: " + err.Error(),
		})
		return
	}
	var bindings int64
	if err := models.DB.Model(&models.SubscriptionClientBinding{}).Where("subscription_id = ?", sub.ID).Count(&bindings).Error; err != nil {
		c.Status(500)
		return
	}
	if bindings != 0 {
		c.JSON(409, gin.H{"msg": "Unbind 3X-UI clients before deleting the subscription"})
		return
	}
	err = sub.Del()
	if err != nil {
		c.JSON(400, gin.H{
			"msg": "删除订阅失败: " + err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"code": "00000",
		"msg":  "删除订阅成功",
	})
}

func SubCreationCancel(c *gin.Context) {
	var req struct {
		Key string `json:"key"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	key := strings.ToLower(strings.TrimSpace(req.Key))
	if _, err := hex.DecodeString(key); err != nil || len(key) != 32 {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid subscription creation key"})
		return
	}
	// Inserting a cancelled reservation also stops a request that has not reached the database yet.
	reservation := models.SubscriptionCreation{Key: key, Cancelled: true}
	err := models.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&reservation).Error; err != nil {
			return err
		}
		var existing int64
		if err := tx.Unscoped().Model(&models.Subcription{}).Where("creation_key = ?", key).Count(&existing).Error; err != nil {
			return err
		}
		if existing != 0 {
			return models.ErrSubscriptionCreationUnavailable
		}
		result := tx.Model(&models.SubscriptionCreation{}).Where("creation_key = ? AND finalized = ?", key, false).Update("cancelled", true)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return models.ErrSubscriptionCreationUnavailable
		}
		return nil
	})
	if errors.Is(err, models.ErrSubscriptionCreationUnavailable) {
		c.JSON(http.StatusConflict, gin.H{"msg": "The subscription already exists. Reopen the creation dialog to recover it."})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "Unable to cancel pending subscription creation"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
