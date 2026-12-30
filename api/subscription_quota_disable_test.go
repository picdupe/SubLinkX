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

	"sublink/models"
)

func TestPanelLockWaitHonorsCancellation(t *testing.T) {
	var lock panelContextMutex
	unlock, err := lock.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lock.lock(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled lock wait, got %v", err)
	}
}

func TestQuotaDisablePassResumesAfterFailure(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	token, err := encryptSubscriptionToken(`{"username":"test","password":"test","totp_seed":"JBSWY3DPEHPK3PXP"}`)
	if err != nil {
		t.Fatal(err)
	}
	quota := models.SubscriptionQuota{SubscriptionID: 82, TotalBytes: 100, Exhausted: true}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	var clients []models.SubscriptionClientBinding
	for i := 1; i <= 5; i++ {
		client := models.SubscriptionClientBinding{SubscriptionID: 82, UUID: fmt.Sprintf("%08d-1111-1111-1111-111111111111", i),
			PanelURL: "https://disable-pass.example", Token: token, InboundID: i, Email: fmt.Sprint(i)}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		clients = append(clients, client)
	}
	var visited []int
	failFirst := true
	original := doXPanelRequest
	t.Cleanup(func() { doXPanelRequest = original })
	doXPanelRequest = func(req *http.Request) (*http.Response, error) {
		var obj any
		if req.URL.Path != "/login" {
			prefix := xPanelInbounds + "/get/"
			if !strings.HasPrefix(req.URL.Path, prefix) {
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
			id, err := strconv.Atoi(strings.TrimPrefix(req.URL.Path, prefix))
			if err != nil || id < 1 || id > len(clients) {
				return nil, fmt.Errorf("invalid inbound")
			}
			visited = append(visited, id)
			if id == 1 && failFirst {
				return nil, fmt.Errorf("panel unavailable")
			}
			settings, _ := json.Marshal(map[string]any{"clients": []map[string]any{
				{"id": clients[id-1].UUID, "email": clients[id-1].Email, "enable": false},
			}})
			obj = xPanelInbound{ID: id, Settings: string(settings)}
		}
		body, _ := json.Marshal(map[string]any{"success": true, "obj": obj})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}
	for _, want := range []string{clients[1].UUID, clients[3].UUID, ""} {
		if err := disableQuotaClients(context.Background(), clients); !errors.Is(err, errQuotaDisablePending) {
			t.Fatalf("expected pending pass: %v", err)
		}
		var saved models.SubscriptionQuota
		if err := db.First(&saved, quota.SubscriptionID).Error; err != nil || saved.DisableCursor != want {
			t.Fatalf("cursor = %q, want %q: %v", saved.DisableCursor, want, err)
		}
	}
	failFirst = false
	for i := 0; i < 3; i++ {
		err := disableQuotaClients(context.Background(), clients)
		if i < 2 && !errors.Is(err, errQuotaDisablePending) || i == 2 && err != nil {
			t.Fatalf("retry pass %d: %v", i, err)
		}
	}
	if fmt.Sprint(visited) != "[1 2 3 4 5 1 2 3 4 5]" {
		t.Fatalf("unexpected visits: %v", visited)
	}
}
