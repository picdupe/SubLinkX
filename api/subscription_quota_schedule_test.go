package api

import (
	"testing"
	"time"

	"sublink/models"
)

func TestQuotaScheduleBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 59, 59, 0, time.Local)
	quota := models.SubscriptionQuota{QuotaSchedule: models.QuotaSchedule{
		ExpiryDate: "2026-12-31", ResetCycle: "monthly",
	}}
	cutoff := now.Add(time.Second)
	if quotaExpired(quota, now) || !quotaExpired(quota, cutoff) {
		t.Fatal("expiry must occur at the end of the selected local date")
	}
	if got := nextQuotaReset(quota.QuotaSchedule, now); got != cutoff.Unix() {
		t.Fatalf("monthly reset did not advance to the next year: %d", got)
	}
	quota.ResetCycle, quota.ResetDays = "days", 7
	quota.NextResetAt = cutoff.Unix()
	if got := quotaResetAfter(quota, cutoff.AddDate(0, 0, 15)); got != cutoff.AddDate(0, 0, 21).Unix() {
		t.Fatalf("missed resets shifted the recurring interval: %d", got)
	}
	quota.ExpiryDate = "2026-02-30"
	if validateQuotaSchedule(&quota.QuotaSchedule) == nil {
		t.Fatal("accepted an invalid calendar date")
	}
}
