package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sublink/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func TestXPanelUncertainMutationsDoNotReplay(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusFound, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			db, dir := quotaTestDB(t)
			useQuotaTestConfig(t, dir)
			if err := db.AutoMigrate(&models.XPanelRestartBatch{}); err != nil {
				t.Fatal(err)
			}
			token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
			if err != nil {
				t.Fatal(err)
			}
			client := models.SubscriptionClientBinding{
				SubscriptionID: 7, UUID: "8ade5e1c-f0ed-4fa3-a5f5-19ee483bcef2",
				PanelURL: "https://mutation-test.example", Token: token, InboundID: 1, Email: "client",
			}
			if err := db.Create(&client).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.SubscriptionQuota{SubscriptionID: client.SubscriptionID}).Error; err != nil {
				t.Fatal(err)
			}
			enabled, enableWrites, restartWrites := false, 0, 0
			delayEnable := true
			expireOnWrite := false
			restartSucceeds, changeDuringRestart := false, false
			previous := doXPanelRequest
			t.Cleanup(func() { doXPanelRequest = previous })
			response := func(code int, body string) (*http.Response, error) {
				return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			doXPanelRequest = func(req *http.Request) (*http.Response, error) {
				var obj any
				switch req.URL.Path {
				case xPanelInbounds + "/get/1":
					settings, _ := json.Marshal(map[string]any{"clients": []any{map[string]any{
						"id": client.UUID, "email": client.Email, "enable": enabled, "expiryTime": 123,
					}}})
					obj = xPanelInbound{ID: 1, Settings: string(settings)}
				case xPanelInbounds + "/updateClient/" + client.UUID:
					enableWrites++
					if expireOnWrite {
						if err := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", client.SubscriptionID).
							Update("expiry_date", "2000-01-01").Error; err != nil {
							return nil, err
						}
						enabled = false
						break
					}
					if delayEnable {
						return nil, context.DeadlineExceeded
					}
					var payload struct{ Settings string }
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
						return nil, err
					}
					var settings struct{ Clients []struct{ Enable bool } }
					if err := json.Unmarshal([]byte(payload.Settings), &settings); err != nil {
						return nil, err
					}
					enabled = settings.Clients[0].Enable
				case "/panel/api/server/status":
					obj = map[string]any{"xray": map[string]string{"state": "running"}}
				case "/panel/api/server/restartXrayService":
					restartWrites++
					if restartSucceeds {
						if changeDuringRestart {
							changeDuringRestart = false
							if err := db.Model(&models.SubscriptionClientBinding{}).Where("uuid = ?", client.UUID).
								Updates(map[string]any{"config_revision": gorm.Expr("config_revision + 1"), "restart_pending": true}).Error; err != nil {
								t.Fatal(err)
							}
						}
						break
					}
					if status == 0 {
						return nil, context.DeadlineExceeded
					}
					return response(status, "")
				default:
					return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
				}
				body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
				return response(http.StatusOK, string(body))
			}
			ctx := context.Background()
			// Even a caller holding an older enabled client snapshot must not
			// dispatch it after a deadline change or without the native expiry.
			if err := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", client.SubscriptionID).
				Updates(map[string]any{"expiry_date": "2099-01-01", "panel_expiry_managed": true}).Error; err != nil {
				t.Fatal(err)
			}
			payload := map[string]json.RawMessage{"enable": json.RawMessage("true"), "expiryTime": json.RawMessage("0")}
			if err := xPanelSaveClientChecked(ctx, client, "/updateClient/"+client.UUID, payload, false, nil); err == nil || enableWrites != 0 {
				t.Fatal("stale expiry payload was dispatched")
			}
			if err := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", client.SubscriptionID).
				Update("expiry_date", "2000-01-01").Error; err != nil {
				t.Fatal(err)
			}
			payload["expiryTime"], _ = json.Marshal(panelExpiryMillis("2000-01-01"))
			if err := xPanelSaveClientChecked(ctx, client, "/updateClient/"+client.UUID, payload, false, nil); err == nil || enableWrites != 0 {
				t.Fatal("expired enabled payload was dispatched")
			}
			if err := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", client.SubscriptionID).
				Updates(map[string]any{"expiry_date": "", "panel_expiry_managed": false}).Error; err != nil {
				t.Fatal(err)
			}
			expireOnWrite = true
			if err := setXPanelClientEnabled(ctx, client, true, nil); err == nil || enableWrites != 1 {
				t.Fatal("expected the panel to reject an expired enable")
			}
			var resolved models.SubscriptionClientBinding
			if err := db.Where("uuid = ?", client.UUID).First(&resolved).Error; err != nil || resolved.EnableWritePending || !resolved.RestartPending {
				t.Fatalf("acknowledged expired enable was not resolved: %+v %v", resolved, err)
			}
			if err := db.Model(&models.SubscriptionQuota{}).Where("subscription_id = ?", client.SubscriptionID).Update("expiry_date", "").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&resolved).Updates(map[string]any{"restart_pending": false, "config_revision": 0}).Error; err != nil {
				t.Fatal(err)
			}
			expireOnWrite, enableWrites = false, 0
			if err := setXPanelClientEnabled(ctx, client, true, nil); err == nil {
				t.Fatal("expected timeout")
			}
			if err := setXPanelClientEnabled(ctx, client, true, nil); err == nil || enableWrites != 1 {
				t.Fatalf("uncertain enable was replayed: writes=%d err=%v", enableWrites, err)
			}
			if err := setXPanelClientEnabled(ctx, client, false, nil); err == nil || enableWrites != 1 {
				t.Fatalf("opposite write raced a delayed enable: writes=%d err=%v", enableWrites, err)
			}
			batch := models.XPanelRestartBatch{PanelURL: client.PanelURL, State: restartQueued}
			if err := db.Create(&batch).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&client).Updates(map[string]any{"restart_pending": true, "restart_batch_id": batch.ID}).Error; err != nil {
				t.Fatal(err)
			}
			if err := processXPanelRestart(ctx, batch); err == nil || restartWrites != 0 {
				t.Fatalf("restart passed uncertain write: restarts=%d err=%v", restartWrites, err)
			}
			// The delayed enable arrives. Confirm it, then disable it once.
			enabled, delayEnable = true, false
			if err := setXPanelClientEnabled(ctx, client, false, nil); err != nil || enabled || enableWrites != 2 {
				t.Fatalf("late enable not resolved: writes=%d enabled=%t err=%v", enableWrites, enabled, err)
			}
			if err := db.First(&batch, batch.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := processXPanelRestart(ctx, batch); err == nil || restartWrites != 1 {
				t.Fatalf("expected uncertain restart: writes=%d err=%v", restartWrites, err)
			}
			if err := db.First(&batch, batch.ID).Error; err != nil || batch.State != restartSending {
				t.Fatalf("uncertain restart not persisted: %+v %v", batch, err)
			}
			if err := processXPanelRestart(ctx, batch); err != nil || restartWrites != 1 {
				t.Fatalf("uncertain restart was replayed: writes=%d err=%v", restartWrites, err)
			}
			// Running status must not be accepted as proof of an unknown restart.
			if err := db.Model(&batch).Update("state", restartConfirm).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&batch, batch.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := processXPanelRestart(ctx, batch); err != nil {
				t.Fatal(err)
			}
			if err := db.First(&batch, batch.ID).Error; err != nil || batch.State != restartSending {
				t.Fatalf("unverified restart was accepted: %+v %v", batch, err)
			}
			if err := db.Model(&batch).Update("sent_at", time.Now().Add(-2*time.Minute).Unix()).Error; err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.POST("/:id/restart/:batch/recover", RecoverXPanelRestart)
			recoverBatch := func(attempt uint64) int {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/7/restart/%d/recover", batch.ID),
					strings.NewReader(fmt.Sprintf(`{"action":"confirm","attempt":%d}`, attempt))))
				return rec.Code
			}
			if recoverBatch(batch.Attempt-1) != http.StatusConflict || recoverBatch(batch.Attempt) != http.StatusOK ||
				recoverBatch(batch.Attempt) != http.StatusConflict {
				t.Fatal("restart recovery did not enforce the current attempt")
			}
			if err := db.First(&batch, batch.ID).Error; err != nil || batch.ConfirmationSource != "operator" {
				t.Fatalf("operator confirmation was not persisted: %+v %v", batch, err)
			}
			if err := processXPanelRestart(ctx, batch); err != nil || restartWrites != 1 {
				t.Fatalf("confirmation resent restart: writes=%d err=%v", restartWrites, err)
			}
			if err := db.Model(&client).Update("restart_pending", true).Error; err != nil {
				t.Fatal(err)
			}
			if err := queueXPanelRestarts(); err != nil {
				t.Fatal(err)
			}
			batch = models.XPanelRestartBatch{}
			if err := db.First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			restartSucceeds, changeDuringRestart = true, true
			if err := processXPanelRestart(ctx, batch); err != nil {
				t.Fatal(err)
			}
			var saved models.SubscriptionClientBinding
			if err := db.First(&saved, "uuid = ?", client.UUID).Error; err != nil || !saved.RestartPending || saved.RestartBatchID != 0 {
				t.Fatalf("change during restart was lost: %+v %v", saved, err)
			}
			if err := queueXPanelRestarts(); err != nil {
				t.Fatal(err)
			}
			batch = models.XPanelRestartBatch{}
			if err := db.First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			if err := processXPanelRestart(ctx, batch); err != nil || restartWrites != 3 {
				t.Fatalf("follow-up restart failed: writes=%d err=%v", restartWrites, err)
			}
		})
	}
}
