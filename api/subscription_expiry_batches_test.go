package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"sublink/models"
)

func TestExpirySyncPassAndDeadline(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	quota := models.SubscriptionQuota{SubscriptionID: 91, QuotaSchedule: models.QuotaSchedule{ExpiryDate: "2030-01-01"}}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	var clients []models.SubscriptionClientBinding
	for i := 1; i <= 5; i++ {
		clients = append(clients, models.SubscriptionClientBinding{SubscriptionID: 91,
			UUID: fmt.Sprintf("%08d-1111-1111-1111-111111111111", i), Email: strconv.Itoa(i),
			PanelURL: "https://expiry-batches.example", Token: token, InboundID: i})
		if err := db.Create(&clients[i-1]).Error; err != nil {
			t.Fatal(err)
		}
	}
	var visits []int
	failFirst, crossDeadline := true, false
	cutoff := quotaExpiryAt(quota.ExpiryDate)
	current := cutoff.Add(-time.Hour)
	now := func() time.Time { return current }
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch {
		case req.URL.Path == "/login":
		case strings.HasPrefix(req.URL.Path, xPanelInbounds+"/get/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(req.URL.Path, xPanelInbounds+"/get/"))
			if id < 1 || id > len(clients) {
				return nil, fmt.Errorf("bad inbound")
			}
			visits = append(visits, id)
			if crossDeadline {
				current = cutoff
			}
			if id == 1 && failFirst {
				return nil, fmt.Errorf("panel unavailable")
			}
			settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{{"id": clients[id-1].UUID,
				"email": strconv.Itoa(id), "enable": true, "expiryTime": panelExpiryMillis(quota.ExpiryDate)}}})
			obj = xPanelInbound{ID: id, Settings: string(settings)}
		case strings.HasPrefix(req.URL.Path, xPanelInbounds+"/getClientTraffics/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(req.URL.Path, xPanelInbounds+"/getClientTraffics/"))
			obj = map[string]any{"email": strconv.Itoa(id), "inboundId": id, "expiryTime": panelExpiryMillis(quota.ExpiryDate)}
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	for i := 0; i < 3; i++ {
		err := syncQuotaClientExpiries(context.Background(), &quota, clients, now)
		if err == nil {
			t.Fatalf("pass with failed client unexpectedly succeeded at batch %d", i)
		}
		// Reload to simulate a process restart between batches.
		quota = models.SubscriptionQuota{}
		if err := db.First(&quota, 91).Error; err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(visits) != "[1 2 3 4 5]" {
		t.Fatalf("starved clients: %v", visits)
	}
	failFirst = false
	for i := 0; i < 3; i++ {
		err := syncQuotaClientExpiries(context.Background(), &quota, clients, now)
		if i < 2 && !errors.Is(err, errExpirySyncPending) || i == 2 && err != nil {
			t.Fatalf("retry batch %d: %v", i, err)
		}
	}
	crossDeadline = true
	before := len(visits)
	if err := syncQuotaClientExpiries(context.Background(), &quota, clients, now); !errors.Is(err, errExpirySyncPending) {
		t.Fatalf("expected deadline interruption: %v", err)
	}
	if len(visits) != before+1 {
		t.Fatalf("continued syncing after expiry: %v", visits[before:])
	}
}

func TestExpiredMaintenanceContinuesAfterDisableFailure(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	quota := models.SubscriptionQuota{SubscriptionID: 92, TotalBytes: 100, QuotaSchedule: models.QuotaSchedule{ExpiryDate: "2020-01-01"}}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	clients := []models.SubscriptionClientBinding{
		{UUID: "11111111-1111-1111-1111-111111111111", Email: "first", InboundID: 1},
		{UUID: "22222222-2222-2222-2222-222222222222", Email: "second", InboundID: 2},
	}
	for i := range clients {
		clients[i].SubscriptionID, clients[i].PanelURL, clients[i].Token = 92, "https://expired-maintenance.example", token
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		switch req.URL.Path {
		case "/login":
		case xPanelInbounds + "/get/1", xPanelInbounds + "/getClientTraffics/first":
			return nil, fmt.Errorf("first panel unavailable")
		case xPanelInbounds + "/get/2":
			settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{{"id": clients[1].UUID,
				"email": "second", "enable": false, "expiryTime": panelExpiryMillis(quota.ExpiryDate)}}})
			obj = xPanelInbound{ID: 2, Settings: string(settings)}
		case xPanelInbounds + "/getClientTraffics/second":
			obj = map[string]any{"email": "second", "inboundId": 2, "down": 17, "expiryTime": panelExpiryMillis(quota.ExpiryDate)}
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	if err := refreshSubscriptionQuota(context.Background(), 92); err == nil {
		t.Fatal("expected first panel failure")
	}
	var saved models.SubscriptionClientBinding
	if err := db.First(&saved, "uuid = ?", clients[1].UUID).Error; err != nil || saved.Download != 17 {
		t.Fatalf("healthy client maintenance blocked: %+v %v", saved, err)
	}
}
