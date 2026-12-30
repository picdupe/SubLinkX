package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"sublink/models"
)

func TestXPanelLockTimeoutBeforeDispatchCanRetry(t *testing.T) {
	for _, action := range []string{"rename", "restart"} {
		t.Run(action, func(t *testing.T) {
			db, dir := quotaTestDB(t)
			useQuotaTestConfig(t, dir)
			if err := db.AutoMigrate(&models.XPanelRestartBatch{}); err != nil {
				t.Fatal(err)
			}
			token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
			if err != nil {
				t.Fatal(err)
			}
			client := models.SubscriptionClientBinding{SubscriptionID: 93, UUID: "11111111-1111-1111-1111-111111111111",
				PanelURL: "https://dispatch-timeout.example", Token: token, InboundID: 1, Email: "old"}
			if action == "rename" {
				client.PendingEmail, client.RenameState = "new", renameReady
			}
			if err := db.Create(&client).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.SubscriptionQuota{SubscriptionID: 93}).Error; err != nil {
				t.Fatal(err)
			}
			batch := models.XPanelRestartBatch{PanelURL: client.PanelURL, State: restartQueued}
			if action == "restart" {
				if err := db.Create(&batch).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&client).Updates(map[string]any{"restart_pending": true, "restart_batch_id": batch.ID}).Error; err != nil {
					t.Fatal(err)
				}
			}
			writes := 0
			original := doXPanelRequest
			t.Cleanup(func() { doXPanelRequest = original })
			doXPanelRequest = func(req *http.Request) (*http.Response, error) {
				var obj any
				switch req.URL.Path {
				case xPanelInbounds + "/get/1":
					settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{{"id": client.UUID, "email": "old", "enable": false}}})
					obj = xPanelInbound{ID: 1, Settings: string(settings)}
				case "/panel/api/server/status":
					obj = map[string]any{"xray": map[string]string{"state": "running"}}
				case xPanelInbounds + "/updateClient/" + client.UUID, "/panel/api/server/restartXrayService":
					writes++
					return nil, context.DeadlineExceeded
				default:
					return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
				}
				body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			}
			unlock, err := lockXPanelMutation(context.Background(), client.PanelURL)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			if action == "rename" {
				err = completeXPanelClientRename(ctx, &client)
			} else {
				err = processXPanelRestart(ctx, batch)
			}
			cancel()
			unlock()
			if !errors.Is(err, context.DeadlineExceeded) || writes != 0 {
				t.Fatalf("unexpected pre-dispatch result: %v writes=%d", err, writes)
			}
			if action == "rename" {
				if err := db.First(&client, "uuid = ?", client.UUID).Error; err != nil || client.RenameState != renameReady {
					t.Fatalf("rename stuck: %+v %v", client, err)
				}
				_ = completeXPanelClientRename(context.Background(), &client)
				if client.RenameState != renameSent || writes != 1 {
					t.Fatalf("uncertain write was replayed or lost: %+v writes=%d", client, writes)
				}
				_ = completeXPanelClientRename(context.Background(), &client)
			} else {
				if err := db.First(&batch, batch.ID).Error; err != nil || batch.State != restartQueued {
					t.Fatalf("restart stuck: %+v %v", batch, err)
				}
				_ = processXPanelRestart(context.Background(), batch)
				if err := db.First(&batch, batch.ID).Error; err != nil || batch.State != restartSending || writes != 1 {
					t.Fatalf("uncertain restart not retained: %+v writes=%d err=%v", batch, writes, err)
				}
				_ = processXPanelRestart(context.Background(), batch)
			}
			if writes != 1 {
				t.Fatalf("uncertain mutation was resent: %d", writes)
			}
		})
	}
}
