package models

import (
	"fmt"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// ShiftActivity is one device showing a running shift on its lock screen: an
// iOS Live Activity or an Android ongoing notification. It holds the address
// updates are pushed to and the text the device drew at clock-in, which every
// iOS update has to repeat in full.
//
// Kept apart from ClockSession on purpose: sessions are returned to clients,
// and a push token must not be.
type ShiftActivity struct {
	ID        primitive.ObjectID `json:"_id" bson:"_id,omitempty"`
	SessionID string             `json:"sessionId" bson:"sessionId"`
	UserID    string             `json:"userId" bson:"userId"`
	Platform  string             `json:"platform" bson:"platform"` // "ios" | "android"
	// Token is the Live Activity's own APNs token on iOS, the device's Expo
	// push token on Android.
	Token          string             `json:"-" bson:"token"`
	DepartmentName string             `json:"departmentName" bson:"departmentName"`
	CommunityName  string             `json:"communityName" bson:"communityName"`
	StatusLabel    string             `json:"statusLabel" bson:"statusLabel"`
	RateText       string             `json:"rateText" bson:"rateText"`
	CreatedAt      primitive.DateTime `json:"createdAt" bson:"createdAt"`
	UpdatedAt      primitive.DateTime `json:"updatedAt" bson:"updatedAt"`
}

// EarnedAt is the shift's total pay in cents as of now: what has been credited
// plus what the next payout would credit. Same window and rounding as the
// payout itself, so the figure never runs ahead of what the member is paid.
func (s *ClockSession) EarnedAt(now time.Time) int64 {
	start := s.LastPayoutAt
	if start == 0 {
		start = s.StartedAt
	}
	total := s.Earnings
	if end := s.PayableUntil(now); end.After(start.Time()) {
		if unpaid := s.PayRateSnapshot * int64(end.Sub(start.Time()).Seconds()) / 3600; unpaid > 0 {
			total += unpaid
		}
	}
	return total
}

// FormatCents renders cents as "$1,234.56", the format the app uses.
func FormatCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	dollars := strconv.FormatInt(cents/100, 10)
	for i := len(dollars) - 3; i > 0; i -= 3 {
		dollars = dollars[:i] + "," + dollars[i:]
	}
	return fmt.Sprintf("%s$%s.%02d", sign, dollars, cents%100)
}
