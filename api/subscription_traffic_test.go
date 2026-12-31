package api

import (
	"encoding/json"
	"testing"
	"time"

	"sublink/models"

	"gorm.io/gorm"
)

func TestPanelTrafficSurvivesCounterReset(t *testing.T) {
	var client models.SubscriptionClientBinding
	applyPanelTraffic(&client, panelTraffic{Up: 60, Down: 40, AllTime: 100, AllTimePresent: true})
	// Traffic accrued before the reset and between polls is included in allTime.
	applyPanelTraffic(&client, panelTraffic{Up: 3, Down: 7, AllTime: 125, AllTimePresent: true})
	if client.Upload+client.Download != 125 {
		t.Fatalf("lost traffic across panel reset: %+v", client)
	}
	applyPanelTraffic(&client, panelTraffic{Up: 3, Down: 7, AllTime: 125, AllTimePresent: true})
	if client.Upload+client.Download != 125 {
		t.Fatalf("repeated sample counted twice: %+v", client)
	}
	// A busy client can exceed both previous counters between polls.
	applyPanelTraffic(&client, panelTraffic{Up: 8, Down: 12, AllTime: 140, AllTimePresent: true})
	if client.Upload+client.Download != 140 {
		t.Fatalf("incorrect lifetime delta: %+v", client)
	}
	client.TrafficMultiplier = 2
	up, down := quotaTraffic([]models.SubscriptionClientBinding{client})
	if up+down != 280 {
		t.Fatalf("incorrect weighted usage: %d", up+down)
	}
}

func TestPanelTrafficLegacyAndMissingLifetime(t *testing.T) {
	client := models.SubscriptionClientBinding{Upload: 80, Download: 20}
	applyPanelTraffic(&client, panelTraffic{Up: 2, Down: 3})
	if client.Upload != 82 || client.Download != 23 {
		t.Fatalf("legacy counters lost: %+v", client)
	}
	applyPanelTraffic(&client, panelTraffic{Up: 4, Down: 6})
	if client.Upload != 84 || client.Download != 26 {
		t.Fatalf("counter delta counted incorrectly: %+v", client)
	}
}

func TestPanelAllTimePresenceAndGaps(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		present bool
	}{
		{`{}`, false}, {`{"allTime":null}`, false}, {`{"allTime":0}`, true}, {`{"allTime":100}`, true},
	} {
		if got := hasPanelAllTime(json.RawMessage(tc.raw)); got != tc.present {
			t.Fatalf("presence for %s = %v", tc.raw, got)
		}
	}
	var client models.SubscriptionClientBinding
	for _, tc := range []struct {
		sample panelTraffic
		want   int64
	}{
		{panelTraffic{Up: 60, Down: 40, AllTime: 100, AllTimePresent: true}, 100},
		{panelTraffic{Up: 65, Down: 45}, 110},
		{panelTraffic{Up: 70, Down: 50, AllTime: 120, AllTimePresent: true}, 120},
		{panelTraffic{Up: 73, Down: 52, AllTime: 125, AllTimePresent: true}, 125},
		{panelTraffic{Up: 73, Down: 52, AllTime: 0, AllTimePresent: true}, 125},
		{panelTraffic{Up: 74, Down: 53, AllTime: 2, AllTimePresent: true}, 127},
	} {
		applyPanelTraffic(&client, tc.sample)
		if got := client.Upload + client.Download; got != tc.want {
			t.Fatalf("sample %+v: got %d, want %d", tc.sample, got, tc.want)
		}
	}
}

func TestRenameNormalizesMonthlyBoundaryBeforeRollover(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = old })
	db, _ := quotaTestDB(t)
	quota := models.SubscriptionQuota{SubscriptionID: 1, NextResetAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix(),
		QuotaSchedule: models.QuotaSchedule{ResetCycle: "monthly"}}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	client := models.SubscriptionClientBinding{UUID: "test", SubscriptionID: 1, Upload: 100, TrafficMultiplier: 1}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 1, 1, 0, 0, 1, 0, time.Local)
	for i := 0; i < 2; i++ {
		updated, err := saveRenameTraffic(1, func() time.Time { return at }, func(tx *gorm.DB) *gorm.DB {
			return tx.Model(&models.SubscriptionClientBinding{}).Where("uuid = ?", "test").Update("upload", 110)
		})
		if err != nil || !updated {
			t.Fatalf("save rename: %v, %v", updated, err)
		}
	}
	if err := db.First(&quota, 1).Error; err != nil {
		t.Fatal(err)
	}
	if quota.NextResetAt != time.Date(2027, 2, 1, 0, 0, 0, 0, time.Local).Unix() {
		t.Fatalf("wrong next reset: %+v", quota)
	}
	if err := db.First(&client, "uuid = ?", "test").Error; err != nil {
		t.Fatal(err)
	}
	if quota.CycleUpload != 100 || client.Upload != 110 {
		t.Fatalf("wrong cycle baseline: %+v", client)
	}
}

func TestQuotaExpiryUsesServerLocalDate(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = old })
	cutoff := time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local)
	if got := quotaExpiryAt("2027-01-01"); !got.Equal(cutoff) {
		t.Fatalf("expiry = %v, want %v", got, cutoff)
	}
	quota := models.SubscriptionQuota{QuotaSchedule: models.QuotaSchedule{ExpiryDate: "2027-01-01", ResetCycle: "monthly"}}
	if quotaExpired(quota, cutoff.Add(-time.Second)) || !quotaExpired(quota, cutoff) {
		t.Fatal("incorrect local expiry boundary")
	}
	if got, _ := nextQuotaReset(quota.QuotaSchedule, cutoff.Add(-time.Second)); got != cutoff.Unix() {
		t.Fatalf("monthly reset = %d, want %d", got, cutoff.Unix())
	}
}

func TestLegacyMonthlyResetUsesLocalMidnight(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("UTC+8", 8*60*60)
	t.Cleanup(func() { time.Local = old })
	db, _ := quotaTestDB(t)
	quota := models.SubscriptionQuota{SubscriptionID: 1, NextResetAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix(),
		QuotaSchedule: models.QuotaSchedule{ResetCycle: "monthly"}}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local).Unix()
	for i := 0; i < 2; i++ {
		if err := normalizeQuotaReset(db, &quota); err != nil || quota.NextResetAt != want {
			t.Fatalf("monthly boundary = %d, want %d: %v", quota.NextResetAt, want, err)
		}
	}
}

func TestLegacyDailyResetPreservesBeijingDateAcrossTimeZoneChanges(t *testing.T) {
	originalLocation := time.Local
	t.Cleanup(func() { time.Local = originalLocation })
	beijing := time.FixedZone("UTC+08:00", 8*60*60)
	db, _ := quotaTestDB(t)
	quota := models.SubscriptionQuota{
		SubscriptionID: 1,
		NextResetAt:    time.Date(2027, 5, 1, 0, 0, 0, 0, beijing).Unix(),
		QuotaSchedule:  models.QuotaSchedule{ResetCycle: "days", ResetDays: 7},
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, loc := range []*time.Location{time.UTC, time.FixedZone("UTC-07:00", -7*60*60), beijing} {
		time.Local = loc
		if err := normalizeQuotaReset(db, &quota); err != nil {
			t.Fatal(err)
		}
		want := time.Date(2027, 5, 1, 0, 0, 0, 0, loc).Unix()
		if quota.NextResetAt != want || quota.NextResetDate != "2027-05-01" {
			t.Fatalf("%s: reset = %d on %s, want %d on 2027-05-01", loc, quota.NextResetAt, quota.NextResetDate, want)
		}
		if err := db.First(&quota, quota.SubscriptionID).Error; err != nil {
			t.Fatal(err)
		}
	}
}
