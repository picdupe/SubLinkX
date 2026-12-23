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

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"sublink/models"
)

const (
	renameReady    = "ready"
	renameSent     = "sent"
	renameRejected = "rejected"
)

func renameLegacyXPanelClients(ctx context.Context, id int, clients []models.SubscriptionClientBinding) error {
	var legacy []models.SubscriptionClientBinding
	for _, client := range clients {
		if client.InboundID > 0 && !client.ProvisionPending && !client.Blocked &&
			!client.RestartPending && client.RestartBatchID == 0 && client.PendingEmail == "" &&
			client.Email == "sublinkx-"+client.UUID {
			legacy = append(legacy, client)
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	views, err := describeQuotaClients(id, legacy)
	if err != nil {
		return err
	}
	var result error
	for _, view := range views {
		if view.NodeName == "" || (view.RelayRouteID != 0 && view.RouteName == "") {
			continue
		}
		client := view.SubscriptionClientBinding
		state, err := xPanelGetClient(ctx, client)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		var enabled bool
		if json.Unmarshal(state["enable"], &enabled) != nil || !enabled {
			continue
		}
		record, err := xPanelTrafficRecordByEmail(ctx, client, client.Email)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if record.ID <= 0 {
			result = errors.Join(result, errors.New("X-Panel did not provide a stable traffic record ID"))
			continue
		}
		target := xPanelClientIdentifier(models.Node{Name: view.NodeName}, view.RelayRouteID, view.RouteName, client.UUID)
		update := models.DB.Model(&client).Where("email = ? AND COALESCE(pending_email, '') = ''", client.Email).
			Updates(map[string]any{"pending_email": target, "rename_state": renameReady, "rename_error": "", "rename_traffic_id": record.ID, "rename_all_time": record.AllTime, "rename_upload": record.Up, "rename_download": record.Down,
				"upload": record.Up, "download": record.Down})
		if update.Error != nil {
			result = errors.Join(result, update.Error)
			continue
		}
		if update.RowsAffected != 1 {
			continue
		}
		client.PendingEmail, client.RenameTrafficID, client.RenameAllTime = target, record.ID, record.AllTime
		client.RenameState = renameReady
		client.Upload, client.Download = record.Up, record.Down
		client.RenameUpload, client.RenameDownload = record.Up, record.Down
		result = errors.Join(result, completeXPanelClientRename(ctx, &client))
	}
	return result
}

func completeXPanelClientRename(ctx context.Context, binding *models.SubscriptionClientBinding) (resultErr error) {
	defer func() {
		if resultErr != nil && binding.RenameError != resultErr.Error() {
			update := models.DB.Model(binding).Where("pending_email = ? AND COALESCE(rename_state, '') = ? AND rename_attempt = ?", binding.PendingEmail, binding.RenameState, binding.RenameAttempt).
				Update("rename_error", resultErr.Error())
			resultErr = errors.Join(resultErr, update.Error)
		}
	}()
	state, err := xPanelFindClient(ctx, *binding)
	if err != nil {
		return err
	}
	var email string
	_ = json.Unmarshal(state["email"], &email)
	var writeErr error
	switch email {
	case binding.Email:
		if binding.RenameState == renameRejected {
			if binding.RenameError != "" {
				return errors.New(binding.RenameError)
			}
			return errors.New("X-Panel rejected the rename; review the target identifier and retry explicitly")
		}
		if binding.RenameState != renameReady {
			return errors.New("X-Panel still reports the old identifier; the previous rename result is uncertain")
		}
		attempt := binding.RenameAttempt + 1
		claim := models.DB.Model(binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameReady, binding.RenameAttempt).
			Updates(map[string]any{"rename_state": renameSent, "rename_attempt": attempt})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return errors.New("X-Panel rename attempt was already claimed")
		}
		binding.RenameState, binding.RenameAttempt = renameSent, attempt
		// Keep the UUID, enable flag, limits and every other setting intact.
		state["email"], _ = json.Marshal(binding.PendingEmail)
		writeErr = xPanelSaveClientWithSession(ctx, *binding, "/updateClient/"+url.PathEscape(binding.UUID), state, false)
		if errors.Is(writeErr, errXPanelRejected) {
			rejected := models.DB.Model(binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameSent, binding.RenameAttempt).Update("rename_state", renameRejected)
			if rejected.Error == nil && rejected.RowsAffected == 1 {
				binding.RenameState = renameRejected
			}
			return errors.Join(fmt.Errorf("X-Panel rejected the target identifier %q: %w", binding.PendingEmail, writeErr), rejected.Error)
		}
	case binding.PendingEmail:
		// The panel may already have committed the previous request.
	default:
		return errors.New("X-Panel client identity changed while renaming")
	}
	record, err := xPanelTrafficRecordByEmail(ctx, *binding, binding.PendingEmail)
	if err != nil {
		return errors.Join(writeErr, err)
	}
	minUpload := max(binding.RenameUpload, binding.Upload)
	minDownload := max(binding.RenameDownload, binding.Download)
	if record.ID != binding.RenameTrafficID || record.AllTime < binding.RenameAllTime ||
		record.Up < minUpload || record.Down < minDownload {
		return fmt.Errorf("X-Panel traffic verification failed: record ID %d (expected %d), upload %d (minimum %d), download %d (minimum %d), lifetime %d (minimum %d)",
			record.ID, binding.RenameTrafficID, record.Up, minUpload, record.Down, minDownload, record.AllTime, binding.RenameAllTime)
	}
	verified := *binding
	verified.Email = binding.PendingEmail
	if _, err := xPanelGetClient(ctx, verified); err != nil {
		return err
	}
	result := models.DB.Model(binding).Where("email = ? AND pending_email = ? AND rename_attempt = ?", binding.Email, binding.PendingEmail, binding.RenameAttempt).
		Updates(map[string]any{"email": verified.Email, "pending_email": "", "rename_state": "", "rename_error": "", "rename_traffic_id": 0, "rename_all_time": 0, "rename_upload": 0, "rename_download": 0,
			"upload": record.Up, "download": record.Down})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("X-Panel rename state changed for client %s", binding.UUID)
	}
	binding.Email, binding.PendingEmail = verified.Email, ""
	binding.RenameState, binding.RenameError = "", ""
	binding.Upload, binding.Download = record.Up, record.Down
	return nil
}

func refreshBoundClientTraffic(ctx context.Context, binding *models.SubscriptionClientBinding) (panelTraffic, error) {
	if binding.PendingEmail != "" {
		if err := completeXPanelClientRename(ctx, binding); err != nil {
			// A rejected rename leaves the old identity usable for accounting.
			traffic, readErr := readPanelTraffic(ctx, *binding)
			if readErr != nil {
				return panelTraffic{}, errors.Join(err, readErr)
			}
			return traffic, nil
		}
	}
	return readPanelTraffic(ctx, *binding)
}

func RecoverXPanelClientRename(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	uuid := c.Param("uuid")
	var input struct {
		Action  string  `json:"action"`
		Attempt *uint64 `json:"attempt"`
	}
	if err != nil || id <= 0 || !clientUUID.MatchString(uuid) || c.ShouldBindJSON(&input) != nil || input.Attempt == nil ||
		(input.Action != "confirm" && input.Action != "retry") {
		c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid rename recovery request"})
		return
	}
	defer lockSubscriptionQuota(id)()
	var binding models.SubscriptionClientBinding
	err = models.DB.Where("subscription_id = ? AND uuid = ?", id, uuid).First(&binding).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && binding.PendingEmail == "") {
		c.JSON(http.StatusConflict, gin.H{"msg": "This client has no pending rename"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"msg": "Could not load rename state"})
		return
	}
	if binding.RenameAttempt != *input.Attempt {
		c.JSON(http.StatusConflict, gin.H{"msg": "Rename attempt changed; reload before recovering"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if input.Action == "retry" {
		if binding.RenameState != renameRejected {
			c.JSON(http.StatusConflict, gin.H{"msg": "Only a confirmed rejection can be retried; check the remote result instead"})
			return
		}
		update := models.DB.Model(&binding).Where("pending_email = ? AND rename_state = ? AND rename_attempt = ?", binding.PendingEmail, renameRejected, *input.Attempt).Update("rename_state", renameReady)
		if update.Error != nil || update.RowsAffected != 1 {
			c.JSON(http.StatusConflict, gin.H{"msg": "Rename state changed; reload before retrying"})
			return
		}
		binding.RenameState = renameReady
	} else if binding.RenameState == renameReady {
		c.JSON(http.StatusConflict, gin.H{"msg": "The rename has not been submitted yet"})
		return
	}
	if err := completeXPanelClientRename(ctx, &binding); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": "00000"})
}
