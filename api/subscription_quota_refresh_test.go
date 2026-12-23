package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sublink/models"

	"github.com/gin-gonic/gin"
)

func TestManualQuotaRefreshRestoresProtectedClient(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	if err := db.AutoMigrate(&models.XPanelRestartBatch{}); err != nil {
		t.Fatal(err)
	}
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	quota := models.SubscriptionQuota{SubscriptionID: 7, TotalBytes: 100, Exhausted: true, TrafficUnavailable: true}
	client := models.SubscriptionClientBinding{SubscriptionID: 7, UUID: "8ade5e1c-f0ed-4fa3-a5f5-19ee483bcef2",
		PanelURL: "https://quota-test.example", Token: token, InboundID: 1, Email: "managed-client",
		Blocked: true, RuntimeBlocked: true, TrafficFailures: 3, TrafficMultiplier: 2}
	for _, row := range []any{&quota, &client} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	enabled, failRead := false, true
	used, readCalls, writes, restarts := 10, 0, 0, 0
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch req.URL.Path {
		case xPanelInbounds + "/get/1":
			payload, _ := json.Marshal(map[string]any{"clients": []map[string]any{
				{"id": client.UUID, "email": client.Email, "enable": enabled},
			}})
			obj = xPanelInbound{ID: 1, Settings: string(payload)}
		case xPanelInbounds + "/getClientTraffics/" + client.Email:
			readCalls++
			if failRead {
				return nil, &net.DNSError{Err: "no such host", Name: req.URL.Hostname()}
			}
			obj = map[string]any{"email": client.Email, "inboundId": 1, "down": used}
		case xPanelInbounds + "/updateClient/" + client.UUID:
			var payload struct{ Settings string }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			var settings struct{ Clients []struct{ Enable bool } }
			if err := json.Unmarshal([]byte(payload.Settings), &settings); err != nil {
				return nil, err
			}
			enabled = settings.Clients[0].Enable
			writes++
		case "/panel/api/server/restartXrayService":
			restarts++
		case "/panel/api/server/status":
			obj = map[string]any{"xray": map[string]string{"state": "running"}}
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	router := gin.New()
	router.POST("/:id/quota/refresh", SubscriptionQuotaRefresh)
	refresh := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/7/quota/refresh", nil))
		return rec
	}
	if rec := refresh(); rec.Code != 502 || !strings.Contains(rec.Body.String(), "DNS lookup failed") || enabled || readCalls != 1 {
		t.Fatalf("failed read did not preserve protective disable or report DNS failure: %d %s", rec.Code, rec.Body)
	}
	failRead = false
	if rec := refresh(); rec.Code != 200 || !enabled || writes != 1 {
		t.Fatalf("successful refresh did not enable client: %d %s", rec.Code, rec.Body)
	}
	if rec := refresh(); rec.Code != 200 || writes != 1 {
		t.Fatalf("refresh repeated an enable operation: %d %s", rec.Code, rec.Body)
	}
	if err := db.First(&quota).Error; err != nil || !quota.Exhausted || !quota.Recovering {
		t.Fatalf("protection cleared before restart confirmation: %+v %v", quota, err)
	}
	if err := queueXPanelRestarts(); err != nil {
		t.Fatal(err)
	}
	var batch models.XPanelRestartBatch
	if err := db.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if err := processXPanelRestart(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if err := refreshSubscriptionQuota(context.Background(), quota.SubscriptionID); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&quota).Error; err != nil || quota.Exhausted || quota.Recovering || quota.TrafficUnavailable || restarts != 1 {
		t.Fatalf("protection did not clear after one restart: %+v restarts=%d %v", quota, restarts, err)
	}
	if err := db.Model(&quota).Updates(map[string]any{"exhausted": true, "traffic_unavailable": true}).Error; err != nil {
		t.Fatal(err)
	}
	enabled, used = false, 50
	if rec := refresh(); rec.Code != 200 || enabled || writes != 1 {
		t.Fatalf("client was re-enabled at its weighted quota: %d %s", rec.Code, rec.Body)
	}
	if err := db.First(&quota).Error; err != nil || !quota.Exhausted || quota.TrafficUnavailable || quota.Recovering {
		t.Fatalf("expected actual quota exhaustion: %+v %v", quota, err)
	}
	if err := db.Model(&quota).Update("exhausted", false).Error; err != nil {
		t.Fatal(err)
	}
	enabled, failRead = true, true
	before := readCalls
	for i := 0; i < 4; i++ {
		if err := refreshSubscriptionQuota(context.Background(), quota.SubscriptionID); err == nil {
			t.Fatal("expected a retryable read failure")
		}
	}
	if err := db.First(&quota).Error; err != nil || quota.Exhausted || !enabled || writes != 1 || readCalls != before+4 {
		t.Fatalf("read failures must keep retrying without disabling clients: quota=%+v enabled=%v writes=%d reads=%d err=%v", quota, enabled, writes, readCalls-before, err)
	}
}

func TestXPanelClientRenamePreservesTrafficOnRetry(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	const source = "eb4f5c7e-4a5c-4070-8260-6e38ec52d830"
	panel := "https://rename-test.example"
	node := models.Node{Name: "San Jose", Link: "vless://" + source + "@node.example:443", PanelURL: panel}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	client := models.SubscriptionClientBinding{SubscriptionID: 7, UUID: "8ade5e1c-f0ed-4fa3-a5f5-19ee483bcef2",
		PanelURL: panel, Token: token, InboundID: 1, SourceUUID: source}
	client.Email = "sublinkx-" + client.UUID
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}

	email := client.Email
	newEmail := "sublinkx-san-jose-direct-" + client.UUID
	const recordID, upload, download, allTime = 45, 17, 45, 99
	writes := 0
	failVerification := true
	reportedUpload := upload
	writeStatus := http.StatusFound
	previous := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = previous })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch req.URL.Path {
		case xPanelInbounds + "/get/1":
			settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{
				{"id": client.UUID, "email": email, "enable": true, "totalGB": 100},
			}})
			obj = xPanelInbound{ID: 1, Settings: string(settings)}
		case xPanelInbounds + "/updateClient/" + client.UUID:
			var reqBody struct{ Settings string }
			if err := json.NewDecoder(req.Body).Decode(&reqBody); err != nil {
				return nil, err
			}
			var config struct {
				Clients []struct {
					ID, Email string
					Enable    bool
					TotalGB   int
				}
			}
			if err := json.Unmarshal([]byte(reqBody.Settings), &config); err != nil {
				return nil, err
			}
			got := config.Clients[0]
			if got.ID != client.UUID || !got.Enable || got.TotalGB != 100 || got.Email != newEmail {
				t.Fatalf("rename changed client configuration: %+v", got)
			}
			writes++
			return &http.Response{StatusCode: writeStatus, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"success":false}`))}, nil
		case xPanelInbounds + "/getClientTraffics/" + email:
			if email == newEmail && failVerification {
				return nil, io.ErrUnexpectedEOF
			}
			obj = map[string]any{"id": recordID, "email": email, "inboundId": 1, "up": reportedUpload, "down": download, "allTime": allTime}
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	ctx := context.Background()
	if err := renameLegacyXPanelClients(ctx, client.SubscriptionID, []models.SubscriptionClientBinding{client}); err == nil {
		t.Fatal("expected failed confirmation")
	}
	if err := db.First(&client, "uuid = ?", client.UUID).Error; err != nil || client.PendingEmail != newEmail ||
		client.Email == newEmail || client.Upload != upload || client.Download != download {
		t.Fatalf("rename intent or previous accounting was lost: %v", err)
	}
	router := gin.New()
	router.POST("/:id/clients/:uuid/rename/recover", RecoverXPanelClientRename)
	recoverRename := func(action string, attempt uint64) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/7/clients/"+client.UUID+"/rename/recover", strings.NewReader(fmt.Sprintf(`{"action":%q,"attempt":%d}`, action, attempt)))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}
	if client.RenameState != renameSent || writes != 1 {
		t.Fatalf("uncertain attempt was not persisted: %s, writes=%d", client.RenameState, writes)
	}
	if rec := recoverRename("retry", 1); rec.Code != http.StatusConflict {
		t.Fatalf("uncertain rename accepted a resend: %d %s", rec.Code, rec.Body)
	}
	if rec := recoverRename("confirm", 1); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "still reports the old identifier") || writes != 1 {
		t.Fatalf("confirmation did not report uncertainty: %d %s writes=%d", rec.Code, rec.Body, writes)
	}
	// A later, explicitly rejected attempt can be resubmitted once. Both
	// requests below originate from the same UI snapshot.
	if err := db.Model(&client).Update("rename_state", renameRejected).Error; err != nil {
		t.Fatal(err)
	}
	writeStatus = http.StatusOK
	responses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { responses <- recoverRename("retry", 1).Code }()
	}
	first, second := <-responses, <-responses
	if first+second != http.StatusConflict+http.StatusBadGateway || writes != 2 {
		t.Fatalf("concurrent retry reused a stale attempt: HTTP %d, %d, writes=%d", first, second, writes)
	}
	if rec := recoverRename("confirm", 1); rec.Code != http.StatusConflict {
		t.Fatalf("stale confirmation was accepted: %d %s", rec.Code, rec.Body)
	}
	writeStatus = http.StatusUnauthorized
	if rec := recoverRename("retry", 2); rec.Code != http.StatusBadGateway || writes != 3 {
		t.Fatalf("401 triggered a duplicate write or failed to record uncertainty: %d %s writes=%d", rec.Code, rec.Body, writes)
	}
	email = newEmail
	failVerification = false
	reportedUpload = 1
	if rec := recoverRename("confirm", 3); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upload 1 (minimum 17)") {
		t.Fatalf("verification accepted decreased traffic: %d %s", rec.Code, rec.Body)
	}
	if err := db.First(&client, "uuid = ?", client.UUID).Error; err != nil || client.RenameError == "" ||
		client.Email == newEmail || client.Upload != upload || writes != 3 {
		t.Fatalf("confirmation failure lost stored usage or status: %v", err)
	}
	reportedUpload = upload
	failVerification = false
	traffic, err := refreshBoundClientTraffic(ctx, &client)
	if err != nil || client.Email != newEmail || traffic.UUID != client.UUID || traffic.Up != upload ||
		traffic.Down != download || writes != 3 {
		t.Fatalf("rename retry did not preserve identity and counters: writes=%d traffic=%+v err=%v", writes, traffic, err)
	}
}
