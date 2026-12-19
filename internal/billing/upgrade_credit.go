package billing

import (
	"math"
	"time"
)

// UpgradeCredit is what a Pro project's unused days are worth when it
// moves to Pro+ (#685): taken off the first Pro+ payment and shown as its
// own invoice line.
type UpgradeCredit struct {
	// Cents is the credit, rounded down to whole euros (a multiple of 100).
	Cents int
	// UnusedDays: whole days left in the current Pro period at the moment
	// of the checkout (a started day counts as used).
	UnusedDays int
	// PeriodDays: the period's length in days.
	PeriodDays int
}

// UpgradeCreditFor computes the credit for the Pro period
// [periodStart, periodEnd) the customer paid paidCents for, as of at:
// paidCents × unused whole days / period days, rounded down to whole
// euros. Pure; no I/O.
//
// Rounding down on both the days and the euros favours the merchant by
// at most a day and under a euro, and keeps the invoice line readable
// ("Credit: 12 unused Pro days, -9.00 EUR"; invoice text must stay in
// the PDF font's cp1252, so ASCII "-"). Zero when the period hasn't a
// whole day left, the amount is not positive, or the period is empty.
func UpgradeCreditFor(paidCents int, periodStart, periodEnd, at time.Time) UpgradeCredit {
	periodDays := int(math.Round(periodEnd.Sub(periodStart).Hours() / 24))
	if paidCents <= 0 || periodDays <= 0 {
		return UpgradeCredit{PeriodDays: max(periodDays, 0)}
	}
	if at.Before(periodStart) {
		at = periodStart
	}
	unused := int(periodEnd.Sub(at).Hours() / 24) // whole days, rounded down
	if unused <= 0 {
		return UpgradeCredit{PeriodDays: periodDays}
	}
	if unused > periodDays {
		unused = periodDays
	}
	cents := paidCents * unused / periodDays
	cents -= cents % 100
	return UpgradeCredit{Cents: cents, UnusedDays: unused, PeriodDays: periodDays}
}
