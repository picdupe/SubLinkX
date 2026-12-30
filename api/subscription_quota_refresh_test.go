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
	"time"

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
	cutoff := quotaExpiryAt("2030-01-01")
	currentTime := cutoff.Add(-time.Second)
	now := func() time.Time { return currentTime }
	rejectEnable := false
	loginCalls, enableAttempts := 0, 0
	requireDisabledAtRestart := false
	var remoteExpiry int64
	var trafficExpiry int64
	var delayExpiryWrite bool
	var delayedExpiry int64
	used, readCalls, writes, restarts := 10, 0, 0, 0
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch req.URL.Path {
		case "/login":
			loginCalls++
			currentTime = cutoff
		case xPanelInbounds + "/get/1":
			payload, _ := json.Marshal(map[string]any{"clients": []map[string]any{
				{"id": client.UUID, "email": client.Email, "enable": enabled, "expiryTime": remoteExpiry},
			}})
			obj = xPanelInbound{ID: 1, Settings: string(payload)}
		case xPanelInbounds + "/getClientTraffics/" + client.Email:
			readCalls++
			if failRead {
				return nil, &net.DNSError{Err: "no such host", Name: req.URL.Hostname()}
			}
			obj = map[string]any{"email": client.Email, "inboundId": 1, "down": used, "expiryTime": trafficExpiry}
		case xPanelInbounds + "/updateClient/" + client.UUID:
			var payload struct{ Settings string }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			var settings struct {
				Clients []struct {
					Enable bool
					Expiry int64 `json:"expiryTime"`
				}
			}
			if err := json.Unmarshal([]byte(payload.Settings), &settings); err != nil {
				return nil, err
			}
			if delayExpiryWrite {
				writes++
				delayedExpiry = settings.Clients[0].Expiry
				return nil, context.DeadlineExceeded
			}
			if settings.Clients[0].Enable {
				enableAttempts++
				if rejectEnable {
					rejectEnable = false
					return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
			}
			enabled = settings.Clients[0].Enable
			remoteExpiry = settings.Clients[0].Expiry
			trafficExpiry = remoteExpiry
			writes++
		case "/panel/api/server/restartXrayService":
			if requireDisabledAtRestart && enabled {
				t.Fatal("queued restart would have activated an expired client")
			}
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
	router.POST("/:id/clients/:uuid/expiry/recover", RecoverPanelExpiryWrite)
	router.POST("/:id/clients/:uuid/enable/recover", RecoverPanelEnableWrite)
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
	// Keep the confirmed usage below the limit while testing read failures.
	if err := db.Model(&quota).Updates(map[string]any{"exhausted": false, "total_bytes": 101}).Error; err != nil {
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
	var previousUsage models.SubscriptionClientBinding
	if err := db.First(&previousUsage, "uuid = ?", client.UUID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&quota).Updates(map[string]any{
		"expiry_date": "2030-01-01", "exhausted": true, "recovering": true, "total_bytes": 100,
		"cycle_download": previousUsage.Download,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&client).Updates(map[string]any{
		"restart_pending": false, "restart_batch_id": 0, "runtime_blocked": true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	enabled, failRead, rejectEnable, used = false, false, true, 10
	currentTime = cutoff.Add(-time.Second)
	attempts := enableAttempts
	// Synchronizing the new expiry can queue a restart before recovery.
	// Finish that restart before exercising the enable request.
	if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err == nil {
		if err := queueXPanelRestarts(); err != nil {
			t.Fatal(err)
		}
		var queued models.XPanelRestartBatch
		if err := db.First(&queued).Error; err != nil {
			t.Fatal(err)
		}
		if err := processXPanelRestartWithClock(context.Background(), queued, now); err != nil {
			t.Fatal(err)
		}
		if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err == nil {
			t.Fatal("expected an uncertain enable response")
		}
	}
	restartsBeforeExpiry := restarts
	currentTime = cutoff
	if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err == nil {
		t.Fatal("expected unconfirmed enable to remain pending")
	}
	if loginCalls != 0 || enableAttempts != attempts+1 || enabled {
		t.Fatalf("enable was resent after 401 or expiry: logins=%d attempts=%d enabled=%t", loginCalls, enableAttempts-attempts, enabled)
	}
	var pending models.SubscriptionClientBinding
	if err := db.First(&pending, "uuid = ?", client.UUID).Error; err != nil || !pending.EnableWritePending {
		t.Fatalf("enable intent not persisted: %+v %v", pending, err)
	}
	if err := db.Model(&pending).Update("enable_write_sent_at", time.Now().Add(-2*time.Minute).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	recovery := httptest.NewRecorder()
	router.ServeHTTP(recovery, httptest.NewRequest(http.MethodPost, "/7/clients/"+client.UUID+"/enable/recover",
		strings.NewReader(fmt.Sprintf(`{"attempt":%d}`, pending.EnableWriteAttempt))))
	if recovery.Code != http.StatusOK {
		t.Fatalf("enable recovery failed: %d %s", recovery.Code, recovery.Body)
	}
	// An enable accepted before the cutoff must be reverted before its queued restart.
	enabled, requireDisabledAtRestart = true, true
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
	if err := processXPanelRestartWithClock(context.Background(), batch, now); err != nil {
		t.Fatal(err)
	}
	if enabled || restarts != restartsBeforeExpiry+1 {
		t.Fatalf("expired client survived queued restart: enabled=%t restarts=%d", enabled, restarts)
	}
	// A failing traffic endpoint must not prevent expiry from disabling users.
	remoteExpiry = panelExpiryMillis("2030-01-01")
	trafficExpiry = remoteExpiry
	enabled, failRead = true, true
	if err := db.Model(&client).Updates(map[string]any{"restart_pending": false, "restart_batch_id": 0, "runtime_blocked": false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err == nil || enabled {
		t.Fatalf("expired client was not disabled when traffic reads failed: enabled=%t err=%v", enabled, err)
	}
	// A later successful read while expired must preserve the final counters
	// without moving the already established cycle baseline a second time.
	failRead, used = false, 17
	var beforeQuota models.SubscriptionQuota
	if err := db.First(&beforeQuota, quota.SubscriptionID).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err != nil {
			t.Fatal(err)
		}
	}
	var saved models.SubscriptionClientBinding
	var afterQuota models.SubscriptionQuota
	if err := db.First(&saved, "uuid = ?", client.UUID).Error; err != nil || saved.Download != 67 || enabled {
		t.Fatalf("expired traffic or identity was lost: %+v enabled=%t err=%v", saved, enabled, err)
	}
	if err := db.First(&afterQuota, quota.SubscriptionID).Error; err != nil || afterQuota.CycleDownload != beforeQuota.CycleDownload || afterQuota.NextResetAt != beforeQuota.NextResetAt {
		t.Fatalf("expired polling changed the cycle baseline: %+v err=%v", afterQuota, err)
	}
	// The inbound may already contain the date while the traffic record does not.
	// X-Panel uses the latter when deciding whether to exclude the user.
	remoteExpiry = panelExpiryMillis("2030-02-28")
	trafficExpiry = 0
	failRead = false
	beforeWrites := writes
	if err := syncPanelClientExpiry(context.Background(), client, remoteExpiry); err != nil || trafficExpiry != remoteExpiry || writes != beforeWrites+1 {
		t.Fatalf("traffic expiry was not repaired: inbound=%d traffic=%d writes=%d err=%v", remoteExpiry, trafficExpiry, writes-beforeWrites, err)
	}
	// A timed-out expiry write may still arrive after a process restart.
	remoteExpiry, trafficExpiry, delayExpiryWrite = 0, 0, true
	target := panelExpiryMillis("2030-01-01")
	beforeWrites = writes
	if err := syncPanelClientExpiry(context.Background(), client, target); err == nil || writes != beforeWrites+1 || delayedExpiry != target {
		t.Fatalf("expected an uncertain expiry write: writes=%d err=%v", writes-beforeWrites, err)
	}
	if err := syncPanelClientExpiry(context.Background(), client, target); err == nil || writes != beforeWrites+1 {
		t.Fatalf("unconfirmed expiry write was resent: writes=%d err=%v", writes-beforeWrites, err)
	}
	if err := syncPanelClientExpiry(context.Background(), client, panelExpiryMillis("2030-03-01")); err == nil || writes != beforeWrites+1 {
		t.Fatalf("a different expiry replaced the pending write: %v", err)
	}
	remoteExpiry, trafficExpiry, delayExpiryWrite = delayedExpiry, delayedExpiry, false
	if err := syncPanelClientExpiry(context.Background(), client, target); err != nil || writes != beforeWrites+1 {
		t.Fatalf("late expiry could not be confirmed without resending: %v", err)
	}
	var confirmed models.SubscriptionClientBinding
	if err := db.First(&confirmed, "uuid = ?", client.UUID).Error; err != nil || confirmed.ExpiryWritePending {
		t.Fatalf("expiry confirmation was not persisted: %+v %v", confirmed, err)
	}
	// Simulate a late remote write that restored the enabled flag after expiry.
	// The next poll must disable it again and queue a runtime restart.
	enabled = true
	if err := refreshQuotaUsageWithClock(context.Background(), quota.SubscriptionID, false, now); err != nil || enabled {
		t.Fatalf("late enabled configuration was not disabled: enabled=%t err=%v", enabled, err)
	}
	if err := db.First(&confirmed, "uuid = ?", client.UUID).Error; err != nil || !confirmed.RestartPending {
		t.Fatalf("runtime disable was not queued after late write: %+v %v", confirmed, err)
	}
	// An uncertain write must remain read-only until an operator explicitly
	// retries the current attempt after the previous request has ended.
	enabled, remoteExpiry, trafficExpiry, delayExpiryWrite = false, 0, 0, true
	if err := syncPanelClientExpiry(context.Background(), client, target); err == nil {
		t.Fatal("expected an unconfirmed write")
	}
	if err := db.First(&confirmed, "uuid = ?", client.UUID).Error; err != nil {
		t.Fatal(err)
	}
	attempt := confirmed.ExpiryWriteAttempt
	recoverWrite := func(n uint64) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		body := strings.NewReader(fmt.Sprintf(`{"attempt":%d}`, n))
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/7/clients/"+client.UUID+"/expiry/recover", body))
		return rec
	}
	beforeWrites = writes
	if rec := recoverWrite(attempt); rec.Code != http.StatusConflict || writes != beforeWrites {
		t.Fatalf("premature recovery: %d writes=%d", rec.Code, writes-beforeWrites)
	}
	if err := db.Model(&confirmed).Update("expiry_write_sent_at", time.Now().Add(-2*time.Minute).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if rec := recoverWrite(attempt - 1); rec.Code != http.StatusConflict || writes != beforeWrites {
		t.Fatalf("stale recovery: %d writes=%d", rec.Code, writes-beforeWrites)
	}
	delayExpiryWrite = false
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- recoverWrite(attempt).Code }()
	}
	first, second := <-results, <-results
	if !((first == http.StatusOK && second == http.StatusConflict) || (second == http.StatusOK && first == http.StatusConflict)) ||
		writes != beforeWrites+1 || remoteExpiry != target || trafficExpiry != target {
		t.Fatalf("concurrent recovery failed: %d %d writes=%d", first, second, writes-beforeWrites)
	}
	if rec := recoverWrite(attempt); rec.Code != http.StatusConflict || writes != beforeWrites+1 {
		t.Fatalf("repeated recovery: %d writes=%d", rec.Code, writes-beforeWrites)
	}

}

func TestXPanelClientRenamePreservesTrafficOnRetry(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	if err := db.AutoMigrate(&models.XPanelRestartBatch{}); err != nil {
		t.Fatal(err)
	}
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
	quota := models.SubscriptionQuota{SubscriptionID: client.SubscriptionID, NextResetAt: quotaExpiryAt("2029-12-31").Unix(),
		QuotaSchedule: models.QuotaSchedule{ExpiryDate: "2029-12-31", ResetCycle: "monthly"}}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}

	email := client.Email
	newEmail := "sublinkx-san-jose-direct-" + client.UUID
	const recordID, upload, download, allTime = 45, 17, 45, 99
	writes := 0
	timeoutWrite := false
	remoteEnabled := true
	remoteExpiry := panelExpiryMillis(quota.ExpiryDate)
	delayedRestart := false
	loadedExpiredEnabledConfig := false
	restarts := 0
	failVerification := true
	reportedUpload := upload
	resetBoundary := quotaExpiryAt("2029-12-31")
	renameTime := resetBoundary.Add(-time.Second)
	crossReset := false
	expireOnClientRead := false
	writeStatus := http.StatusFound
	previous := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = previous })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch req.URL.Path {
		case xPanelInbounds + "/get/1":
			settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{
				{"id": client.UUID, "email": email, "enable": remoteEnabled, "expiryTime": remoteExpiry, "totalGB": 100},
			}})
			obj = xPanelInbound{ID: 1, Settings: string(settings)}
			if expireOnClientRead {
				renameTime = resetBoundary
				expireOnClientRead = false
			}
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
					Expiry    int64 `json:"expiryTime"`
				}
			}
			if err := json.Unmarshal([]byte(reqBody.Settings), &config); err != nil {
				return nil, err
			}
			got := config.Clients[0]
			if got.Expiry != remoteExpiry {
				remoteExpiry = got.Expiry
				remoteEnabled = got.Enable
				break
			}
			if !got.Enable && got.ID == client.UUID && got.Email == email && got.TotalGB == 100 {
				remoteEnabled = false
				break
			}
			if got.ID != client.UUID || !got.Enable || got.TotalGB != 100 || got.Email != newEmail {
				t.Fatalf("rename changed client configuration: %+v", got)
			}
			writes++
			if timeoutWrite {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{StatusCode: writeStatus, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"success":false}`))}, nil
		case xPanelInbounds + "/getClientTraffics/" + email:
			if email == newEmail && failVerification {
				return nil, io.ErrUnexpectedEOF
			}
			if crossReset {
				renameTime = resetBoundary
			}
			obj = map[string]any{"id": recordID, "email": email, "inboundId": 1, "up": reportedUpload, "down": download, "allTime": allTime, "expiryTime": remoteExpiry}
		case "/panel/api/server/restartXrayService":
			if delayedRestart {
				// The request was accepted before the cutoff. Xray loads the
				// configuration after the clock crosses the native expiry.
				renameTime = resetBoundary
				// Model a panel that enforces the native expiry when loading.
				// This verifies the transmitted deadline, not the real Xray runtime.
				panelEnabled := remoteEnabled && (remoteExpiry == 0 || renameTime.UnixMilli() < remoteExpiry)
				loadedExpiredEnabledConfig = remoteEnabled && remoteExpiry > 0 && renameTime.UnixMilli() >= remoteExpiry && !panelEnabled
				if !loadedExpiredEnabledConfig {
					t.Fatal("late restart did not load an enabled config with a native expiry")
				}
			} else if remoteEnabled {
				t.Fatal("restart loaded an expired and enabled client configuration")
			}
			restarts++
		case "/panel/api/server/status":
			obj = map[string]any{"xray": map[string]string{"state": "running"}}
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
	// A worker may have read the old date before a renewal acquired the lock.
	stale := panelExpiryCandidate{SubscriptionClientBinding: client, ExpiryDate: "2029-11-30"}
	if err := prepareXPanelClientExpiryForRestart(ctx, stale, false, func() time.Time { return renameTime }); err == nil || writes != 3 {
		t.Fatalf("stale expiry snapshot was allowed to write to the panel: writes=%d err=%v", writes, err)
	}
	originalUUID := client.UUID
	// Simulate a pending rename holding the old enabled client configuration.
	email = client.Email
	if err := db.Model(&client).Update("rename_state", renameReady).Error; err != nil {
		t.Fatal(err)
	}
	expireOnClientRead = true
	if err := completeXPanelClientRenameWithClock(ctx, &client, func() time.Time { return renameTime }); err == nil ||
		!strings.Contains(err.Error(), "subscription expired") || writes != 3 || client.RenameState != renameReady {
		t.Fatalf("expired rename sent an enabled configuration: writes=%d state=%s err=%v", writes, client.RenameState, err)
	}
	// Accept an enable-bearing rename before expiry, but lose its response
	// before the panel applies it.
	renameTime = resetBoundary.Add(-time.Second)
	timeoutWrite = true
	now := func() time.Time { return renameTime }
	if err := completeXPanelClientRenameWithClock(ctx, &client, now); err == nil || client.RenameState != renameSent || writes != 4 {
		t.Fatalf("timed-out rename was not left unconfirmed: writes=%d state=%s err=%v", writes, client.RenameState, err)
	}
	timeoutWrite = false
	if err := db.Model(&client).Update("restart_pending", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := queueXPanelRestarts(); err != nil {
		t.Fatal(err)
	}
	var batch models.XPanelRestartBatch
	if err := db.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	renameTime = resetBoundary
	remoteEnabled = false
	if err := processXPanelRestartWithClock(ctx, batch, now); err == nil ||
		!strings.Contains(err.Error(), "rename result still unconfirmed") || restarts != 0 {
		t.Fatalf("unconfirmed rename did not defer restart: restarts=%d err=%v", restarts, err)
	}
	if err := db.First(&batch, batch.ID).Error; err != nil || batch.State != restartQueued || batch.Attempt != 0 {
		t.Fatalf("waiting changed the queued restart attempt: %+v (%v)", batch, err)
	}
	// The delayed write arrives after expiry and overwrites a disable.
	remoteEnabled = true
	email = newEmail
	reportedUpload = upload + 7
	crossReset = true
	if err := processXPanelRestartWithClock(ctx, batch, now); err != nil || restarts != 1 || writes != 4 || remoteEnabled {
		t.Fatalf("late rename was not confirmed and disabled before restart: restarts=%d writes=%d enabled=%t err=%v", restarts, writes, remoteEnabled, err)
	}
	if err := db.First(&quota, client.SubscriptionID).Error; err != nil || quota.CycleUpload != upload || quota.CycleDownload != download {
		t.Fatalf("rename sample replaced the pre-reset baseline: %+v, %v", quota, err)
	}
	var saved models.SubscriptionClientBinding
	if err := db.First(&saved, "uuid = ?", originalUUID).Error; err != nil || saved.Upload != upload+7 || saved.Download != download {
		t.Fatalf("reset lost persisted original UUID or usage: %+v, %v", saved, err)
	}
	// A restart sent before the deadline may load an enabled inbound after it.
	// The native expiry must already be present when the request is sent.
	crossReset = false
	renameTime = resetBoundary.Add(-time.Second)
	remoteEnabled, delayedRestart = true, true
	if err := db.Model(&saved).Update("restart_pending", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := queueXPanelRestarts(); err != nil {
		t.Fatal(err)
	}
	batch = models.XPanelRestartBatch{}
	if err := db.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if err := processXPanelRestartWithClock(ctx, batch, now); err != nil || !loadedExpiredEnabledConfig || remoteExpiry != resetBoundary.UnixMilli() {
		t.Fatalf("late restart lacked native expiry: loaded=%t expiry=%d err=%v", loadedExpiredEnabledConfig, remoteExpiry, err)
	}
	delayedRestart = false
	if err := db.First(&saved, "uuid = ?", originalUUID).Error; err != nil || !saved.RestartPending || remoteEnabled {
		t.Fatalf("expiry during restart was not disabled and requeued: %+v enabled=%t err=%v", saved, remoteEnabled, err)
	}
	if err := queueXPanelRestarts(); err != nil {
		t.Fatal(err)
	}
	batch = models.XPanelRestartBatch{}
	if err := db.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if err := processXPanelRestartWithClock(ctx, batch, now); err != nil {
		t.Fatalf("post-expiry restart failed: %v", err)
	}
	nextReset := quota.NextResetAt
	if err := db.Model(&quota).Update("expiry_date", "2030-02-28").Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := refreshQuotaUsageWithClock(ctx, client.SubscriptionID, false, func() time.Time { return renameTime }); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.First(&quota, client.SubscriptionID).Error; err != nil || quota.NextResetAt != nextReset || quota.CycleUpload != upload ||
		quota.CycleDownload != download {
		t.Fatalf("renewal or repeated polling changed the cycle baseline: %+v, %v", quota, err)
	}
	if err := db.First(&saved, "uuid = ?", originalUUID).Error; err != nil || saved.Upload != upload+7 || saved.Download != download ||
		saved.Upload-quota.CycleUpload != 7 || remoteExpiry != panelExpiryMillis("2030-02-28") {
		t.Fatalf("renewal lost cycle traffic, cumulative usage, or UUID: %+v, %v", saved, err)
	}

}
