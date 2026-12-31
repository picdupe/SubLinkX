package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sublink/models"
	"sublink/node"

	"github.com/gin-gonic/gin"
)

func TestXPanelCreationCancellationEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		pausePath                  string
		cancelStatus, createStatus int
		wantClients                int64
	}{
		{"cancel before commit", "/list", 200, 409, 0},
		{"cancel during remote creation", "/addClient", 409, 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, dir := quotaTestDB(t)
			useQuotaTestConfig(t, dir)
			const source = "eb4f5c7e-4a5c-4070-8260-6e38ec52d830"
			landing := models.Node{ID: 2, Name: "test-node", Link: "vless://" + source + "@node.example:443"}
			if err := db.Create(&landing).Error; err != nil {
				t.Fatal(err)
			}

			if err := db.AutoMigrate(&models.RelayServer{}, &models.SubLogs{}); err != nil {
				t.Fatal(err)
			}
			server := models.RelayServer{Name: "relay", PublicHost: "relay.example", Enabled: true}
			if err := db.Create(&server).Error; err != nil {
				t.Fatal(err)
			}
			route := models.RelayRoute{Name: "relay", RelayServerID: server.ID, LandingNodeID: landing.ID, ListenPort: 8443, Enabled: true, PublishEnabled: true, TrafficMultiplier: 2}
			if err := db.Create(&route).Error; err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce, pauseOnce sync.Once
			resume := func() { releaseOnce.Do(func() { close(release) }) }
			var remoteMu sync.Mutex
			clients := map[string]string{source: "source-client"}
			disabledClients := make(map[string]bool)
			clientExpiry := make(map[string]int64)
			var enableWrites int
			var sampleUp int64
			var failTraffic bool
			var trafficSamples int
			var advanceAfterSamples func()
			var addCalls []string
			var failAddUUID string
			var pauseEnabled atomic.Bool
			panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				send := func(obj any) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
				}
				requestPath := strings.TrimPrefix(r.URL.Path, tc.pausePath)
				if requestPath == "/login" {
					var data map[string]string
					if json.NewDecoder(r.Body).Decode(&data) != nil || data["username"] != "mock-admin" ||
						(data["password"] != "mock-password" && data["password"] != "rotated-password") || len(data["twoFactorCode"]) != 6 {
						http.Error(w, "invalid login", 400)
						return
					}
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "mock", Path: "/"})
					send(nil)
					return
				}
				if _, err := r.Cookie("session"); err != nil {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				path := strings.TrimPrefix(requestPath, xPanelInbounds)
				if path == tc.pausePath && pauseEnabled.Load() {
					pauseOnce.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
						}
					})
				}
				remoteMu.Lock()
				defer remoteMu.Unlock()
				if strings.HasPrefix(path, "/updateClient/") {
					var body struct{ Settings string }
					var settings struct {
						Clients []struct {
							ID     string
							Enable bool
							Expiry int64 `json:"expiryTime"`
						}
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || json.Unmarshal([]byte(body.Settings), &settings) != nil || len(settings.Clients) != 1 {
						http.Error(w, "invalid updateClient request", 400)
						return
					}
					client := settings.Clients[0]
					disabledClients[client.ID] = !client.Enable
					clientExpiry[client.ID] = client.Expiry
					if client.Enable {
						enableWrites++
					}
					send(nil)
					return
				}
				if email, ok := strings.CutPrefix(path, "/getClientTraffics/"); ok {
					if failTraffic {
						http.Error(w, "traffic unavailable", http.StatusServiceUnavailable)
						return
					}
					trafficSamples++
					var expiry int64
					for id, name := range clients {
						if name == email {
							expiry = clientExpiry[id]
						}
					}
					send(map[string]any{"email": email, "inboundId": 1, "up": sampleUp, "down": 0, "expiryTime": expiry})
					if trafficSamples >= 4 && advanceAfterSamples != nil {
						advanceAfterSamples()
						advanceAfterSamples = nil
					}
					return
				}
				switch path {
				case "/list", "/get/1":
					var entries []map[string]any
					for id, email := range clients {
						entries = append(entries, map[string]any{"id": id, "email": email, "enable": !disabledClients[id], "expiryTime": clientExpiry[id]})
					}
					settings, _ := json.Marshal(map[string]any{"clients": entries})
					inbound := xPanelInbound{ID: 1, Protocol: "vless", Settings: string(settings)}
					if path == "/list" {
						send([]xPanelInbound{inbound})
					} else {
						send(inbound)
					}
				case "/addClient":
					var body struct {
						ID       int
						Settings string
					}
					var settings struct {
						Clients []struct {
							ID, Email string
							Expiry    int64 `json:"expiryTime"`
						}
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.ID != 1 ||
						json.Unmarshal([]byte(body.Settings), &settings) != nil || len(settings.Clients) != 1 {
						http.Error(w, "invalid addClient request", 400)
						return
					}
					client := settings.Clients[0]
					addCalls = append(addCalls, client.ID)
					if client.ID == failAddUUID {
						http.Error(w, "client creation unavailable", 503)
						return
					}
					clients[client.ID] = client.Email
					clientExpiry[client.ID] = client.Expiry
					// The write succeeds, but the caller sees a failed response.
					http.Error(w, "upstream response lost", 502)
				default:
					http.NotFound(w, r)
				}
			}))
			defer panel.Close()
			defer resume()
			destination, err := url.Parse(panel.URL)
			if err != nil {
				t.Fatal(err)
			}
			previousRequest := doXPanelRequest
			doXPanelRequest = func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "panel.example" {
					return nil, fmt.Errorf("unexpected test panel: %s", req.URL.Host)
				}
				req = req.Clone(req.Context())
				req.URL.Host = destination.Host
				return panel.Client().Do(req)
			}
			t.Cleanup(func() { doXPanelRequest = previousRequest })

			router := gin.New()
			router.POST("/create", SubAdd)
			router.POST("/update", SubUpdate)
			router.PUT("/quota/:id", SubscriptionQuotaSet)
			router.POST("/node", NodeAdd)
			router.POST("/node/update", NodeUpdadte)
			router.POST("/cancel", SubCreationCancel)
			router.POST("/quota/:id/clients/:uuid/provision/recover", RecoverPanelProvisionWrite)
			key := strings.Repeat("c", 32)
			form := url.Values{
				"relay_routes": {fmt.Sprint(route.ID)}, "creation_key": {key}, "name": {"managed"}, "nodes": {"test-node"}, "config": {"{}"},
				"xpanel_usage": {`{"total_bytes":100}`},
			}
			send := func(path, contentType, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", contentType)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}
			create := func() *httptest.ResponseRecorder {
				return send("/create", "application/x-www-form-urlencoded", form.Encode())
			}
			expect := func(rec *httptest.ResponseRecorder, status int) {
				t.Helper()
				if rec.Code != status {
					t.Fatalf("HTTP %d, want %d: %s", rec.Code, status, rec.Body)
				}
			}
			nodeForm := url.Values{
				"name": {landing.Name}, "link": {landing.Link},
				"xpanel": {fmt.Sprintf(`{"panel_url":%q,"username":"mock-admin","password":"mock-password","totp_seed":"JBSWY3DPEHPK3PXP"}`, "https://panel.example"+tc.pausePath)},
			}
			expect(send("/node", "application/x-www-form-urlencoded", nodeForm.Encode()), 200)
			if err := db.First(&landing, landing.ID).Error; err != nil || !landing.Managed || landing.PanelToken == "" {
				t.Fatalf("node was not enrolled for management: %v", err)
			}
			pauseEnabled.Store(true)
			waitForPanel := func() {
				t.Helper()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("creation did not reach mock panel gate")
				}
			}
			startRefresh := func(id int) <-chan error {
				done := make(chan error, 1)
				go func() {
					unlock := lockSubscriptionQuota(id)
					defer unlock()
					done <- refreshSubscriptionQuota(context.Background(), id)
				}()
				return done
			}
			var creation <-chan *httptest.ResponseRecorder
			var provision <-chan error
			var sub models.Subcription
			if tc.wantClients == 0 {
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- create() }()
				creation = done
			} else {
				expect(create(), 200)
				if err := db.First(&sub).Error; err != nil {
					t.Fatal(err)
				}
				provision = startRefresh(sub.ID)
			}
			waitForPanel()
			expect(send("/cancel", "application/json", fmt.Sprintf(`{"key":%q}`, key)), tc.cancelStatus)
			expect(create(), tc.createStatus)
			resume()
			if creation != nil {
				expect(<-creation, tc.createStatus)
			}
			if provision != nil {
				if err := <-provision; err != nil {
					t.Fatal(err)
				}
			}
			expect(create(), tc.createStatus)
			var wantSubscriptions int64
			if tc.wantClients > 0 {
				wantSubscriptions = 1
			}
			assertQuotaRows(t, db, wantSubscriptions, tc.wantClients)
			if int64(len(addCalls)) != tc.wantClients || int64(len(clients)) != tc.wantClients+1 {
				t.Fatalf("remote addClient calls=%d, new UUIDs=%d, want %d", len(addCalls), len(clients)-1, tc.wantClients)
			}
			if tc.wantClients == 0 {
				return
			}
			var bindings []models.SubscriptionClientBinding
			if err := db.Order("relay_route_id").Find(&bindings).Error; err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 2 || bindings[0].RelayRouteID != 0 || bindings[0].TrafficMultiplier != 1 ||
				bindings[1].RelayRouteID != route.ID || bindings[1].TrafficMultiplier != 2 {
				t.Fatal("unexpected direct and relay bindings")
			}
			if bindings[0].Email != "sublinkx-test-node-direct-"+bindings[0].UUID ||
				bindings[1].Email != "sublinkx-test-node-relay-relay-"+bindings[1].UUID {
				t.Fatal("remote client identifiers do not distinguish direct and relay")
			}
			duplicate := models.Node{ID: 1, Name: "other-node", Link: landing.Link, Managed: true, PanelURL: landing.PanelURL + "/", PanelToken: landing.PanelToken}
			if err := db.Create(&duplicate).Error; err != nil {
				t.Fatal(err)
			}
			views, err := describeQuotaClients(sub.ID, bindings)
			if err != nil || len(views) != 2 || views[0].NodeName != landing.Name ||
				views[1].NodeName != landing.Name || views[1].RouteName != route.Name {
				t.Fatalf("missing quota client display names: %v", err)
			}
			for _, binding := range bindings {
				if clients[binding.UUID] != binding.Email {
					t.Fatal("remote UUID differs from the committed binding")
				}
			}
			sub.Nodes = []models.Node{landing}
			sub.RelayRoutes = []models.RelayRoute{route}
			links, _, err := subscriptionLinksWithNames(sub)
			if err != nil || len(links) != 2 || subscriptionNodeUUID(links[0]) != bindings[0].UUID ||
				subscriptionNodeUUID(links[1]) != bindings[1].UUID {
				t.Fatalf("export did not use separate direct and relay UUIDs: %v", err)
			}
			if err := db.Model(&models.SubscriptionClientBinding{}).Where("subscription_id = ?", sub.ID).Update("download", 10).Error; err != nil {
				t.Fatal(err)
			}
			if got := subscriptionQuotaInfo(sub.ID); got != "upload=0; download=30; total=100; expire=0" {
				t.Fatalf("wrong weighted subscription usage: %q", got)
			}

			addRoute := func(name string, port uint16) models.RelayRoute {
				added := models.RelayRoute{Name: name, RelayServerID: route.RelayServerID, LandingNodeID: landing.ID,
					ListenPort: port, Enabled: true, PublishEnabled: true, TrafficMultiplier: 2}
				if err := db.Create(&added).Error; err != nil {
					t.Fatal(err)
				}
				return added
			}
			edited := addRoute("edited", 8444)
			updateForm := url.Values{
				"name": {sub.Name}, "oldname": {sub.Name}, "nodes": {landing.Name}, "config": {"{}"},
				"relay_routes": {fmt.Sprintf("%d,%d", route.ID, edited.ID)},
			}
			for i := 0; i < 2; i++ {
				expect(send("/update", "application/x-www-form-urlencoded", updateForm.Encode()), 200)
			}
			var pending models.SubscriptionClientBinding
			if err := db.First(&pending, "subscription_id = ? AND relay_route_id = ?", sub.ID, edited.ID).Error; err != nil || !pending.ProvisionPending {
				t.Fatalf("edited route did not persist a pending UUID: %v", err)
			}
			assertQuotaRows(t, db, 1, 3)
			legacy := addRoute("legacy", 8445)
			if err := db.Model(&sub).Association("RelayRoutes").Append(&legacy); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := reconcileSubscriptionRelayBindings(context.Background(), sub.ID); err != nil {
					t.Fatal(err)
				}
			}
			assertQuotaRows(t, db, 1, 4)
			if len(addCalls) != 4 || len(clients) != 5 || clients[pending.UUID] != pending.Email {
				t.Fatalf("edited/backfilled lines did not reuse their UUIDs: calls=%d clients=%d", len(addCalls), len(clients))
			}
			if err := sub.Find(); err != nil {
				t.Fatal(err)
			}
			links, _, err = subscriptionLinksWithNames(sub)
			if err != nil || len(links) != 4 {
				t.Fatalf("edited subscription export: links=%d, error=%v", len(links), err)
			}
			if err := db.AutoMigrate(&models.GroupNode{}); err != nil {
				t.Fatal(err)
			}
			duplicateForm := url.Values{
				"name": {landing.Name}, "link": {landing.Link},
				"xpanel": {fmt.Sprintf(`{"panel_url":%q,"username":"mock-admin","password":"rotated-password","totp_seed":"JBSWY3DPEHPK3PXP"}`, landing.PanelURL)},
			}
			expect(send("/node", "application/x-www-form-urlencoded", duplicateForm.Encode()), http.StatusConflict)
			var original models.Node
			if err := db.First(&original, landing.ID).Error; err != nil || original.PanelToken != landing.PanelToken || original.PanelURL != landing.PanelURL {
				t.Fatalf("duplicate add overwrote management configuration: %v", err)
			}
			unrelated := models.Node{Name: "other panel", Link: landing.Link, Managed: true, PanelURL: "https://different-panel.example", PanelToken: landing.PanelToken}
			if err := db.Create(&unrelated).Error; err != nil {
				t.Fatal(err)
			}
			otherInbound := models.SubscriptionClientBinding{UUID: "e867ba07-cbcd-4c1a-8cb1-890c3a50bb76", SubscriptionID: sub.ID,
				PanelURL: landing.PanelURL, SourceUUID: source, InboundID: 2, Token: landing.PanelToken, Upload: 1}
			if err := db.Create(&otherInbound).Error; err != nil {
				t.Fatal(err)
			}
			var before []models.SubscriptionClientBinding
			if err := db.Order("uuid").Find(&before).Error; err != nil {
				t.Fatal(err)
			}
			rotate := func(password string) *httptest.ResponseRecorder {
				form := url.Values{
					"id": {fmt.Sprint(landing.ID)}, "name": {landing.Name}, "link": {landing.Link},
					"xpanel": {fmt.Sprintf(`{"username":"mock-admin","password":%q,"totp_seed":"JBSWY3DPEHPK3PXP"}`, password)},
				}
				return send("/node/update", "application/x-www-form-urlencoded", form.Encode())
			}
			expect(rotate("rejected-password"), 400)
			var unchanged models.Node
			if err := db.First(&unchanged, landing.ID).Error; err != nil || unchanged.PanelToken != landing.PanelToken {
				t.Fatalf("failed verification changed the node credentials: %v", err)
			}
			expect(rotate("rotated-password"), 200)
			var updated models.Node
			if err := db.First(&updated, landing.ID).Error; err != nil {
				t.Fatal(err)
			}
			plaintext, err := decryptSubscriptionToken(updated.PanelToken)
			if err != nil || !strings.Contains(plaintext, "rotated-password") || updated.PanelURL != landing.PanelURL {
				t.Fatalf("verified credentials were not saved for the same panel: %v", err)
			}
			if err := db.First(&duplicate, duplicate.ID).Error; err != nil || duplicate.PanelToken != updated.PanelToken {
				t.Fatalf("credentials were not synchronized to the alias: %v", err)
			}
			if err := db.First(&unrelated, unrelated.ID).Error; err != nil || unrelated.PanelToken != landing.PanelToken {
				t.Fatalf("unrelated panel was changed: %v", err)
			}
			var after []models.SubscriptionClientBinding
			if err := db.Order("uuid").Find(&after).Error; err != nil || len(after) != len(before) {
				t.Fatalf("updated bindings: %v", err)
			}
			for i, binding := range after {
				expectedToken := updated.PanelToken
				if binding.UUID == otherInbound.UUID {
					expectedToken = otherInbound.Token
				}
				if binding.Token != expectedToken || binding.UUID != before[i].UUID || binding.Email != before[i].Email ||
					binding.Upload != before[i].Upload || binding.Download != before[i].Download {
					t.Fatalf("credential rotation modified client identity or usage for binding %d", i)
				}
			}
			if len(addCalls) != 4 {
				t.Fatal("credential rotation created new X-Panel clients")
			}
			legacyNode := models.Node{Name: "previously unmanaged", Link: landing.Link}
			if err := db.Create(&legacyNode).Error; err != nil {
				t.Fatal(err)
			}
			enroll := func(password string) *httptest.ResponseRecorder {
				form := url.Values{
					"id": {fmt.Sprint(legacyNode.ID)}, "name": {legacyNode.Name}, "link": {legacyNode.Link},
					"xpanel": {fmt.Sprintf(`{"panel_url":%q,"username":"mock-admin","password":%q,"totp_seed":"JBSWY3DPEHPK3PXP"}`, landing.PanelURL, password)},
				}
				return send("/node/update", "application/x-www-form-urlencoded", form.Encode())
			}
			expect(enroll("rejected-password"), 400)
			if err := db.First(&legacyNode, legacyNode.ID).Error; err != nil || legacyNode.Managed || legacyNode.PanelToken != "" {
				t.Fatalf("failed onboarding changed the old node: %v", err)
			}
			expect(enroll("rotated-password"), 200)
			if err := db.First(&legacyNode, legacyNode.ID).Error; err != nil || !legacyNode.Managed ||
				legacyNode.PanelURL != landing.PanelURL || legacyNode.PanelToken == "" {
				t.Fatalf("existing node could not enable management: %v", err)
			}
			if len(addCalls) != 4 {
				t.Fatal("onboarding created a remote client unexpectedly")
			}

			originalToken := strings.Repeat("f", subscriptionTokenLength)
			oldSubscription := models.Subcription{Name: "existing ordinary subscription", AccessTokenHash: hashSubscriptionToken(originalToken), Nodes: []models.Node{landing}}
			if err := oldSubscription.Add(); err != nil {
				t.Fatal(err)
			}
			export := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				ginCtx, _ := gin.CreateTestContext(rec)
				ginCtx.Request = httptest.NewRequest(http.MethodGet, "/c/?client=v2ray&token="+originalToken, nil)
				GetClient(ginCtx)
				return rec
			}
			expectUsageState := func(managed, pending bool) {
				t.Helper()
				rec := httptest.NewRecorder()
				ginCtx, _ := gin.CreateTestContext(rec)
				ginCtx.Request = httptest.NewRequest(http.MethodGet, "/subscriptions", nil)
				SubGet(ginCtx)
				expect(rec, http.StatusOK)
				var result struct {
					Data []struct {
						ID      int
						Managed bool `json:"managed_usage"`
						Pending bool `json:"usage_pending"`
					}
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				for _, row := range result.Data {
					if row.ID == oldSubscription.ID {
						if row.Managed != managed || row.Pending != pending {
							t.Fatalf("incorrect usage state: %+v, want managed=%v pending=%v", row, managed, pending)
						}
						return
					}
				}
				t.Fatal("subscription missing from usage status")
			}
			expectUsageState(false, false)
			originalExport := export()
			expect(originalExport, http.StatusOK)
			enableUsage := url.Values{
				"name": {oldSubscription.Name}, "oldname": {oldSubscription.Name}, "node_ids": {fmt.Sprintf("[%d]", landing.ID)},
				"config": {"{}"}, "relay_routes": {fmt.Sprint(route.ID)}, "xpanel_usage": {`{"total_bytes":1000}`},
			}
			for i := 0; i < 2; i++ {
				expect(send("/update", "application/x-www-form-urlencoded", enableUsage.Encode()), http.StatusOK)
			}
			expectUsageState(true, true)
			var migrated models.Subcription
			if err := db.First(&migrated, oldSubscription.ID).Error; err != nil || migrated.AccessTokenHash != oldSubscription.AccessTokenHash {
				t.Fatalf("existing subscription identity changed: %v", err)
			}
			var quota models.SubscriptionQuota
			if err := db.First(&quota, "subscription_id = ?", oldSubscription.ID).Error; err != nil || quota.TotalBytes != 0 || quota.ActivationConfig == "" {
				t.Fatalf("existing subscription quota was not installed: %v", err)
			}
			var migratedBindings []models.SubscriptionClientBinding
			if err := db.Where("subscription_id = ?", oldSubscription.ID).Find(&migratedBindings).Error; err != nil || len(migratedBindings) != 2 {
				t.Fatalf("enabling usage must reserve one direct and one relay UUID: %v", err)
			}
			for _, binding := range migratedBindings {
				if binding.RelayRouteID != 0 {
					failAddUUID = binding.UUID
				}
			}
			if rec := export(); rec.Code != 200 || rec.Body.String() != originalExport.Body.String() {
				t.Fatalf("staging replaced the original subscription: %d %s", rec.Code, rec.Body)
			}
			if err := reconcileSubscriptionRelayBindings(context.Background(), oldSubscription.ID); err == nil {
				t.Fatal("expected one staged X-Panel client to fail")
			}
			if rec := export(); rec.Code != 200 || rec.Body.String() != originalExport.Body.String() {
				t.Fatalf("partial provisioning replaced the original subscription: %d %s", rec.Code, rec.Body)
			}
			failAddUUID = ""
			beforeRetry := len(addCalls)
			if err := reconcileSubscriptionRelayBindings(context.Background(), oldSubscription.ID); err == nil || len(addCalls) != beforeRetry {
				t.Fatalf("uncertain creation was resent: calls=%d err=%v", len(addCalls), err)
			}
			var failed models.SubscriptionClientBinding
			if err := db.Where("subscription_id = ? AND provision_write_pending = ?", oldSubscription.ID, true).First(&failed).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&failed).Update("provision_write_sent_at", time.Now().Add(-2*time.Minute).Unix()).Error; err != nil {
				t.Fatal(err)
			}
			recovery := send(fmt.Sprintf("/quota/%d/clients/%s/provision/recover", oldSubscription.ID, failed.UUID), "application/json",
				fmt.Sprintf(`{"attempt":%d}`, failed.ProvisionWriteAttempt))
			expect(recovery, http.StatusOK)
			for i := 0; i < 2; i++ {
				if err := reconcileSubscriptionRelayBindings(context.Background(), oldSubscription.ID); err != nil {
					t.Fatal(err)
				}
			}
			rec := export()
			expect(rec, http.StatusOK)
			if rec.Body.String() == originalExport.Body.String() {
				t.Fatal("original link did not switch to the managed configuration")
			}
			if err := db.First(&quota, "subscription_id = ?", oldSubscription.ID).Error; err != nil || quota.TotalBytes != 1000 || quota.ActivationConfig != "" {
				t.Fatalf("quota did not switch together with the subscription: %v", err)
			}
			expectUsageState(true, false)
			if len(addCalls) != 7 {
				t.Fatalf("repeated activation issued unexpected X-Panel client writes: %d", len(addCalls))
			}
			if err := migrated.Find(); err != nil {
				t.Fatal(err)
			}
			finalLinks, _, err := subscriptionLinksWithNames(migrated)
			if err != nil || len(finalLinks) != 2 {
				t.Fatalf("activation did not publish all staged clients: %v", err)
			}
			for _, binding := range migratedBindings {
				if clients[binding.UUID] != binding.Email {
					t.Fatal("backfill did not use the persisted UUID")
				}
			}
			if err := db.Model(&migrated).Update("node_order", landing.Name).Error; err != nil {
				t.Fatal(err)
			}
			renameNode := url.Values{"id": {fmt.Sprint(landing.ID)}, "name": {"renamed node"}, "link": {landing.Link}}
			expect(send("/node/update", "application/x-www-form-urlencoded", renameNode.Encode()), http.StatusOK)
			if err := migrated.Find(); err != nil || migrated.NodeOrder != fmt.Sprintf("ids:[%d]", landing.ID) || len(migrated.Nodes) != 1 {
				t.Fatalf("renaming node broke the subscription node order: %v, order=%s", err, migrated.NodeOrder)
			}
			renamedLinks, renamedNames, err := subscriptionLinksWithNames(migrated)
			if err != nil || len(renamedLinks) != 2 || renamedNames[0] != "renamed node" || renamedNames[1] != "renamed node | relay" {
				t.Fatalf("subscription did not pick up the renamed node: %v %v", renamedNames, err)
			}
			renamedExport := export()
			expect(renamedExport, http.StatusOK)
			payload := node.Base64Decode(renamedExport.Body.String())
			if !strings.Contains(payload, "#renamed%20node") || !strings.Contains(payload, "#renamed%20node%20%7C%20relay") || len(addCalls) != 7 {
				t.Fatal("renaming the node did not propagate to exported links or caused new clients")
			}
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/quota/%d", migrated.ID),
				strings.NewReader(`{"total_bytes":1000000,"schedule":{"expiry_date":"2000-01-01","reset_cycle":"days","reset_days":30}}`))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			expect(recorder, http.StatusOK)
			if err := refreshSubscriptionQuota(context.Background(), migrated.ID); err != nil {
				t.Fatal(err)
			}
			remoteMu.Lock()
			for _, binding := range migratedBindings {
				if !disabledClients[binding.UUID] || clientExpiry[binding.UUID] != panelExpiryMillis("2000-01-01") {
					remoteMu.Unlock()
					t.Fatal("expired subscription left a bound client enabled")
				}
			}
			remoteMu.Unlock()
			var expired models.SubscriptionQuota
			if err := db.First(&expired, migrated.ID).Error; err != nil || !expired.ExpiryBlocked ||
				expired.ResetDays != 30 || expired.TotalBytes != 1000000 || expired.NextResetAt <= 0 {
				t.Fatalf("expired quota or schedule not persisted: %+v (%v)", expired, err)
			}
			cutoff := quotaExpiryAt(expired.ExpiryDate)
			start := cutoff.Add(-time.Second)
			var clockSecond atomic.Int64
			clockSecond.Store(start.Unix())
			now := func() time.Time { return time.Unix(clockSecond.Load(), 0) }
			if err := db.Model(&expired).Updates(map[string]any{
				"expiry_blocked": false, "exhausted": true, "recovering": true,
				"next_reset_at":   start.Add(-time.Hour).Unix(),
				"next_reset_date": start.In(time.Local).Format(time.DateOnly),
			}).Error; err != nil {
				t.Fatal(err)
			}
			for _, binding := range migratedBindings {
				if err := db.Model(&binding).Updates(map[string]any{
					"upload": 100, "panel_sample_initialized": true, "last_panel_upload": 100,
					"restart_pending": false, "runtime_blocked": true,
				}).Error; err != nil {
					t.Fatal(err)
				}
			}
			remoteMu.Lock()
			failTraffic = true
			remoteMu.Unlock()
			if err := refreshQuotaUsageWithClock(context.Background(), migrated.ID, false, now); err == nil {
				t.Fatal("failed traffic sample unexpectedly succeeded")
			}
			remoteMu.Lock()
			failTraffic = false
			sampleUp = 130
			trafficSamples = 0
			advanceAfterSamples = func() { clockSecond.Store(cutoff.Unix()) }
			remoteMu.Unlock()
			if err := refreshQuotaUsageWithClock(context.Background(), migrated.ID, false, now); err != nil {
				t.Fatal(err)
			}
			remoteMu.Lock()
			writes := enableWrites
			remoteMu.Unlock()
			if writes != 0 {
				t.Fatalf("recovery enabled %d expired clients", writes)
			}
			var resetQuota models.SubscriptionQuota
			if err := db.First(&resetQuota, migrated.ID).Error; err != nil || !resetQuota.ExpiryBlocked || resetQuota.CycleUpload != 300 {
				t.Fatalf("late reset lost its pre-reset baseline: %+v (%v)", resetQuota, err)
			}
			for _, binding := range migratedBindings {
				var saved models.SubscriptionClientBinding
				if err := db.Where("uuid = ?", binding.UUID).First(&saved).Error; err != nil || saved.Upload != 130 || saved.SubscriptionID != migrated.ID {
					t.Fatalf("reset changed UUID or cumulative usage: %+v (%v)", saved, err)
				}
			}
			// Renew after the boundary. The panel must receive the new deadline
			// without replacing identities or moving the already saved baseline.
			renew := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/quota/%d", migrated.ID),
				strings.NewReader(`{"total_bytes":1000000,"schedule":{"expiry_date":"2099-01-01","reset_cycle":"days","reset_days":30}}`))
			renew.Header.Set("Content-Type", "application/json")
			renewed := httptest.NewRecorder()
			router.ServeHTTP(renewed, renew)
			expect(renewed, http.StatusOK)
			if err := refreshQuotaUsageWithClock(context.Background(), migrated.ID, true, now); err != nil {
				t.Fatal(err)
			}
			var renewedQuota models.SubscriptionQuota
			if err := db.First(&renewedQuota, migrated.ID).Error; err != nil || renewedQuota.CycleUpload != resetQuota.CycleUpload || renewedQuota.ExpiryBlocked {
				t.Fatalf("renewal changed the cycle baseline: %+v (%v)", renewedQuota, err)
			}
			remoteMu.Lock()
			for _, binding := range migratedBindings {
				if disabledClients[binding.UUID] || clientExpiry[binding.UUID] != panelExpiryMillis("2099-01-01") {
					remoteMu.Unlock()
					t.Fatal("renewal did not restore the original client with the new expiry")
				}
			}
			remoteMu.Unlock()
			for _, binding := range migratedBindings {
				var saved models.SubscriptionClientBinding
				if err := db.Where("uuid = ?", binding.UUID).First(&saved).Error; err != nil || saved.Upload != 130 || saved.ExpiryWritePending || saved.SubscriptionID != migrated.ID {
					t.Fatalf("renewal changed UUID or cumulative usage: %+v (%v)", saved, err)
				}
			}
		})
	}
}
