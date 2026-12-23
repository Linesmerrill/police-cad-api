package handlers

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/api/shiftpush"
	"github.com/linesmerrill/police-cad-api/config"
)

const (
	shiftActivityTextLimit = 120
	// A member has a phone or two, and iOS may rotate a token mid-shift.
	shiftActivitiesPerUser = 10
)

var (
	apnsTokenPattern = regexp.MustCompile(`^[0-9a-f]{32,512}$`)
	expoTokenPattern = regexp.MustCompile(`^Expo(nent)?PushToken\[[A-Za-z0-9_-]{1,200}\]$`)
)

type shiftActivityRequest struct {
	SessionID      string `json:"sessionId"`
	Platform       string `json:"platform"`
	Token          string `json:"token"`
	DepartmentName string `json:"departmentName"`
	CommunityName  string `json:"communityName"`
	StatusLabel    string `json:"statusLabel"`
	RateText       string `json:"rateText"`
}

// validShiftActivityToken checks the token's shape for its platform. The iOS
// one becomes part of the APNs URL, so nothing but hex may pass.
func validShiftActivityToken(platform, token string) bool {
	switch platform {
	case shiftpush.PlatformIOS:
		return apnsTokenPattern.MatchString(token)
	case shiftpush.PlatformAndroid:
		return expoTokenPattern.MatchString(token)
	}
	return false
}

// clipText keeps display text within the push size limit.
func clipText(s string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	if utf8.RuneCountInString(s) <= shiftActivityTextLimit {
		return s
	}
	return string([]rune(s)[:shiftActivityTextLimit])
}

// RegisterShiftActivityHandler records the device showing the caller's running
// shift on its lock screen, so the server can keep Earned current and take the
// display down when the shift ends somewhere else.
//
//	POST /api/v2/economy/session/live-activity
//
// Signed-in app only: unlike the rest of the economy routes there is no
// ?userId= fallback, because a registration directs pushes at a device.
//
// Response: {"updates": bool}. False means this platform's pushes are not
// configured, and the app leaves Earned off rather than show a frozen figure.
func (e Economy) RegisterShiftActivityHandler(w http.ResponseWriter, r *http.Request) {
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		config.InfoStatus("sign in required", http.StatusUnauthorized, w, nil)
		return
	}
	var req shiftActivityRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		config.InfoStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	if req.Platform == shiftpush.PlatformIOS {
		req.Token = strings.ToLower(req.Token)
	}
	if !validShiftActivityToken(req.Platform, req.Token) {
		config.InfoStatus("valid platform and token required", http.StatusBadRequest, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	sess, err := e.loadActiveSession(ctx, req.SessionID, userID)
	if err != nil {
		config.InfoStatus("session not found", http.StatusNotFound, w, err)
		return
	}
	if sess.Status != "active" {
		config.InfoStatus("session has ended", http.StatusGone, w, nil)
		return
	}

	updates := e.ShiftDB != nil && e.Shift.CanUpdate(req.Platform)
	if updates {
		// The caller's own registrations, matched here rather than by a query
		// on the token, so nothing from the request body reaches a filter.
		mine, err := e.ShiftDB.Find(ctx, bson.M{"userId": sess.UserID})
		if err != nil {
			config.ErrorStatus("failed to register shift activity", http.StatusInternalServerError, w, err)
			return
		}
		id := primitive.NewObjectID()
		known := false
		for _, a := range mine {
			if a.Token == req.Token {
				id, known = a.ID, true
				break
			}
		}
		if !known && len(mine) >= shiftActivitiesPerUser {
			config.InfoStatus("too many devices for this shift", http.StatusTooManyRequests, w, nil)
			return
		}
		now := primitive.NewDateTimeFromTime(time.Now())
		err = e.ShiftDB.UpdateOne(ctx, bson.M{"_id": id}, bson.M{
			"$set": bson.M{
				"token":          req.Token,
				"sessionId":      sess.ID.Hex(),
				"userId":         sess.UserID,
				"platform":       req.Platform,
				"departmentName": clipText(req.DepartmentName),
				"communityName":  clipText(req.CommunityName),
				"statusLabel":    clipText(req.StatusLabel),
				"rateText":       clipText(req.RateText),
				"updatedAt":      now,
			},
			"$setOnInsert": bson.M{"createdAt": now},
		}, options.Update().SetUpsert(true))
		if err != nil {
			config.ErrorStatus("failed to register shift activity", http.StatusInternalServerError, w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"updates": updates})
}
