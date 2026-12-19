package billing

import (
	"testing"
	"time"
)

func TestUpgradeCreditFor(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC) // 31 days
	day := 24 * time.Hour
	for _, tc := range []struct {
		name       string
		paid       int
		at         time.Time
		cents      int
		unusedDays int
	}{
		{"whole period left", 2500, start, 2500, 31},
		{"before the period", 2500, start.Add(-day), 2500, 31},
		// 2500 × 20 / 31 = 1612 → €16.
		{"20 days left", 2500, end.Add(-20 * day), 1600, 20},
		// A started day counts as used: 20.5 days left → 20.
		{"20.5 days left", 2500, end.Add(-20*day - 12*time.Hour), 1600, 20},
		// 2500 × 1 / 31 = 80 cents → €0.
		{"one day left", 2500, end.Add(-day), 0, 1},
		{"less than a day left", 2500, end.Add(-time.Hour), 0, 0},
		{"after the period", 2500, end.Add(day), 0, 0},
		{"nothing paid", 0, start, 0, 0},
		// Old price kept: €19 paid, 15 of 31 days → 919 → €9.
		{"older price", 1900, end.Add(-15 * day), 900, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := UpgradeCreditFor(tc.paid, start, end, tc.at)
			if got.Cents != tc.cents || got.UnusedDays != tc.unusedDays {
				t.Errorf("got %+v, want %d cents, %d unused days", got, tc.cents, tc.unusedDays)
			}
			if got.Cents%100 != 0 {
				t.Errorf("credit %d is not whole euros", got.Cents)
			}
			if tc.paid > 0 && got.PeriodDays != 31 {
				t.Errorf("period days %d, want 31", got.PeriodDays)
			}
		})
	}
	// Never more than what was paid, whatever the inputs.
	if got := UpgradeCreditFor(2500, start, start.Add(30*24*time.Hour+time.Hour), start); got.Cents > 2500 {
		t.Errorf("credit %d above the amount paid", got.Cents)
	}
	if got := UpgradeCreditFor(2500, end, start, start); got.Cents != 0 {
		t.Errorf("reversed period: %+v, want no credit", got)
	}
}
