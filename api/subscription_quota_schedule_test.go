package api

import (
	"testing"
	"time"

	"sublink/models"
)

func TestQuotaScheduleBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 59, 59, 0, time.Local)
	quota := models.SubscriptionQuota{QuotaSchedule: models.QuotaSchedule{
		ExpiryDate: "2027-01-01", ResetCycle: "monthly",
	}}
	cutoff := now.Add(time.Second)
	if quotaExpired(quota, now) || !quotaExpired(quota, cutoff) {
		t.Fatal("expiry must occur at the start of the selected local date")
	}
	if got, _ := nextQuotaReset(quota.QuotaSchedule, now); got != cutoff.Unix() {
		t.Fatalf("monthly reset did not advance to the next year: %d", got)
	}
	quota.ResetCycle, quota.ResetDays = "days", 7
	quota.NextResetAt = cutoff.Unix()
	if got, _ := quotaResetAfter(quota, cutoff.AddDate(0, 0, 15)); got != cutoff.AddDate(0, 0, 21).Unix() {
		t.Fatalf("missed resets shifted the recurring interval: %d", got)
	}
	quota.ExpiryDate = "2026-02-30"
	if validateQuotaSchedule(&quota.QuotaSchedule) == nil {
		t.Fatal("accepted an invalid calendar date")
	}
}

func TestQuotaScheduleWhenLocalMidnightIsSkipped(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	original := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = original })

	// On this date the local clock jumped from 23:59:59 to 01:00.
	const date = "2024-09-08"
	first := time.Date(2024, 9, 8, 4, 0, 0, 0, time.UTC)
	if local := first.In(loc); local.Format(time.DateTime) != "2024-09-08 01:00:00" {
		t.Fatalf("unexpected test transition: %v", local)
	}
	schedule := models.QuotaSchedule{ExpiryDate: date, ResetCycle: "days", ResetDays: 1}
	quota := models.SubscriptionQuota{SubscriptionID: 1, QuotaSchedule: schedule}
	if quotaExpired(quota, first.Add(-time.Second)) || !quotaExpired(quota, first) {
		t.Fatal("expiry did not occur at the first valid instant of the selected day")
	}
	if got := panelExpiryMillis(date); got != first.UnixMilli() {
		t.Fatalf("panel expiry = %d, want %d", got, first.UnixMilli())
	}
	at, planned := nextQuotaReset(schedule, first.Add(-time.Second))
	if at != first.Unix() || planned != date {
		t.Fatalf("initial reset = %d on %s", at, planned)
	}

	db, _ := quotaTestDB(t)
	quota.NextResetAt = time.Date(2024, 9, 8, 0, 0, 0, 0, time.FixedZone("UTC+08:00", 8*60*60)).Unix()
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := normalizeQuotaReset(db, &quota); err != nil {
		t.Fatal(err)
	}
	if quota.NextResetAt != first.Unix() || quota.NextResetDate != date {
		t.Fatalf("migrated reset = %d on %s", quota.NextResetAt, quota.NextResetDate)
	}
	if err := resetQuotaCycle(db, &quota, nil, first); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2024, 9, 9, 0, 0, 0, 0, loc)
	if quota.NextResetAt != want.Unix() || quota.NextResetDate != "2024-09-09" {
		t.Fatalf("following reset = %d on %s, want %v", quota.NextResetAt, quota.NextResetDate, want)
	}
}

func TestQuotaScheduleAtExtrapolatedLeapYearEnd(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	original := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = original })

	const date = "2040-12-31"
	want := time.Date(2040, 12, 31, 5, 0, 0, 0, time.UTC)
	if expiry := quotaExpiryAt(date); !expiry.Equal(want) {
		t.Fatalf("expiry = %v, want %v", expiry, want)
	}
	schedule := models.QuotaSchedule{ResetCycle: "days", ResetDays: 1}
	at, planned := nextQuotaReset(schedule, want.Add(-time.Second))
	if at != want.Unix() || planned != date {
		t.Fatalf("reset = %d on %s, want %d on %s", at, planned, want.Unix(), date)
	}
	next, planned := quotaResetAfter(models.SubscriptionQuota{
		QuotaSchedule: schedule, NextResetAt: at, NextResetDate: planned,
	}, want)
	if next != want.AddDate(0, 0, 1).Unix() || planned != "2041-01-01" {
		t.Fatalf("following reset = %d on %s", next, planned)
	}
}
