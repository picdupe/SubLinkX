package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"sublink/models"
)

func TestConfirmedQuotaExhaustionWithPartialReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		expiry     bool
		cancelRead bool
	}{
		{name: "partial traffic failure"},
		{name: "expiry sync failure", expiry: true},
		{name: "refresh deadline", cancelRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConfirmedQuotaExhaustion(t, tc.expiry, tc.cancelRead)
		})
	}
}

func testConfirmedQuotaExhaustion(t *testing.T, expiry, cancelRead bool) {
	t.Helper()
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	quota := models.SubscriptionQuota{SubscriptionID: 81, TotalBytes: 100}
	if expiry {
		quota.ExpiryDate = "2099-01-01"
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	clients := []models.SubscriptionClientBinding{
		{SubscriptionID: 81, UUID: "11111111-1111-1111-1111-111111111111", Email: "first", InboundID: 1},
		{SubscriptionID: 81, UUID: "22222222-2222-2222-2222-222222222222", Email: "second", InboundID: 1},
	}
	for i := range clients {
		clients[i].PanelURL, clients[i].Token, clients[i].TrafficMultiplier = "https://partial-quota.example", token, 1
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	enabled := map[string]bool{"first": true, "second": true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		var obj any
		switch req.URL.Path {
		case "/login":
		case xPanelInbounds + "/get/1":
			var entries []map[string]any
			for _, client := range clients {
				entries = append(entries, map[string]any{"id": client.UUID, "email": client.Email, "enable": enabled[client.Email], "expiryTime": panelExpiryMillis(quota.ExpiryDate)})
			}
			settings, _ := json.Marshal(map[string]any{"clients": entries})
			obj = xPanelInbound{ID: 1, Settings: string(settings)}
		case xPanelInbounds + "/getClientTraffics/first":
			obj = map[string]any{"email": "first", "inboundId": 1, "down": 100, "expiryTime": panelExpiryMillis(quota.ExpiryDate)}
		case xPanelInbounds + "/getClientTraffics/second":
			if cancelRead {
				cancel()
			}
			return nil, fmt.Errorf("traffic endpoint unavailable")
		case xPanelInbounds + "/updateClient/" + clients[0].UUID, xPanelInbounds + "/updateClient/" + clients[1].UUID:
			var payload struct{ Settings string }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			var settings struct {
				Clients []struct {
					Email  string
					Enable bool
				}
			}
			if err := json.Unmarshal([]byte(payload.Settings), &settings); err != nil || len(settings.Clients) != 1 {
				return nil, fmt.Errorf("invalid update: %v", err)
			}
			enabled[settings.Clients[0].Email] = settings.Clients[0].Enable
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	if err := refreshSubscriptionQuota(ctx, quota.SubscriptionID); err == nil {
		t.Fatal("expected the failed read to remain visible")
	}
	if err := db.First(&quota).Error; err != nil || !quota.Exhausted {
		t.Fatalf("confirmed usage did not exhaust quota: %+v, %v", quota, err)
	}
	// The second traffic endpoint is unavailable, but its client must still
	// be disabled along with the client whose usage reached the limit.
	if enabled["first"] || enabled["second"] {
		t.Fatalf("clients still enabled: %v", enabled)
	}
}
