package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestClockSessionEarnedAt(t *testing.T) {
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	at := primitive.NewDateTimeFromTime
	s := ClockSession{Source: ClockSourceMobile, PayRateSnapshot: 7500, StartedAt: at(start), MaxSessionMinutes: 120}

	assert.Equal(t, int64(3750), s.EarnedAt(start.Add(30*time.Minute)), "clock-out payout: rate times elapsed")
	assert.Equal(t, int64(15000), s.EarnedAt(start.Add(5*time.Hour)), "stops at max session")
	assert.Equal(t, int64(0), s.EarnedAt(start.Add(-time.Minute)), "clock skew never goes negative")

	// Per-heartbeat payout: the credited hour is not counted again.
	s.Earnings, s.LastPayoutAt = 7500, at(start.Add(time.Hour))
	assert.Equal(t, int64(11250), s.EarnedAt(start.Add(90*time.Minute)))
}

func TestFormatCents(t *testing.T) {
	for cents, want := range map[int64]string{0: "$0.00", 12: "$0.12", 1999: "$19.99", 123456: "$1,234.56", 99999: "$999.99", -123456789: "-$1,234,567.89", -250: "-$2.50"} {
		assert.Equal(t, want, FormatCents(cents))
	}
}

func TestShiftActivityNeverSerializesItsToken(t *testing.T) {
	b, _ := json.Marshal(ShiftActivity{Token: "secret"})
	assert.NotContains(t, string(b), "secret")
}
