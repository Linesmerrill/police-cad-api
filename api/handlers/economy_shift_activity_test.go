package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/api/shiftpush"
	"github.com/linesmerrill/police-cad-api/models"
)

type fakeShiftActivities struct {
	mine    []models.ShiftActivity
	filter  bson.M
	update  bson.M
	queried chan string
}

func (f *fakeShiftActivities) Find(_ context.Context, filter interface{}, _ ...*options.FindOptions) ([]models.ShiftActivity, error) {
	if id, ok := filter.(bson.M)["sessionId"].(string); ok && f.queried != nil {
		f.queried <- id
	}
	return f.mine, nil
}
func (f *fakeShiftActivities) UpdateOne(_ context.Context, filter interface{}, update interface{}, _ ...*options.UpdateOptions) error {
	f.filter, f.update = filter.(bson.M), update.(bson.M)
	return nil
}
func (f *fakeShiftActivities) DeleteOne(context.Context, interface{}, ...*options.DeleteOptions) error {
	return nil
}

const androidToken = "ExponentPushToken[abc-DEF_123]"

func registerShift(t *testing.T, status, caller string, acts *fakeShiftActivities, edit func(map[string]string)) (*httptest.ResponseRecorder, *models.ClockSession) {
	t.Helper()
	t.Setenv("APNS_KEY_ID", "")
	t.Setenv("APNS_TEAM_ID", "")
	t.Setenv("APNS_PRIVATE_KEY", "")
	sess := &models.ClockSession{ID: primitive.NewObjectID(), UserID: clockTestUser, Status: status}
	e := Economy{SDB: &fakeClockSessions{stored: sess}, ShiftDB: acts, Shift: shiftpush.New(acts, nil, nil, nil)}
	body := map[string]string{
		"sessionId": sess.ID.Hex(), "platform": "android", "token": androidToken,
		"departmentName": "LSPD", "communityName": strings.Repeat("é", 300), "statusLabel": "On duty", "rateText": "$25.00/hr",
	}
	if edit != nil {
		edit(body)
	}
	b, _ := json.Marshal(body)
	// A forged ?userId= must not stand in for being signed in.
	r := httptest.NewRequest(http.MethodPost, "/api/v2/economy/session/live-activity?userId="+clockTestUser, bytes.NewReader(b))
	if caller != "" {
		r = r.WithContext(api.WithAuthenticatedUserID(r.Context(), caller))
	}
	w := httptest.NewRecorder()
	e.RegisterShiftActivityHandler(w, r)
	return w, sess
}

func TestRegisterShiftActivity_StoresTheDevice(t *testing.T) {
	acts := &fakeShiftActivities{}
	w, sess := registerShift(t, "active", clockTestUser, acts, nil)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"updates":true}`, w.Body.String())
	set := acts.update["$set"].(bson.M)
	assert.Equal(t, androidToken, set["token"])
	assert.Equal(t, sess.ID.Hex(), set["sessionId"])
	assert.Equal(t, clockTestUser, set["userId"])
	assert.Equal(t, strings.Repeat("é", shiftActivityTextLimit), set["communityName"], "clipped on a character boundary")
}

func TestRegisterShiftActivity_SamePhoneMovesToTheNewShift(t *testing.T) {
	phone := models.ShiftActivity{ID: primitive.NewObjectID(), SessionID: "last shift", Token: androidToken}
	// At the device limit, a phone already registered still gets through.
	acts := &fakeShiftActivities{mine: append(make([]models.ShiftActivity, shiftActivitiesPerUser-1), phone)}
	w, sess := registerShift(t, "active", clockTestUser, acts, nil)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, phone.ID, acts.filter["_id"])
	assert.Equal(t, sess.ID.Hex(), acts.update["$set"].(bson.M)["sessionId"])
}

func TestRegisterShiftActivity_IOSWithoutAKeySaysNoUpdates(t *testing.T) {
	acts := &fakeShiftActivities{}
	w, _ := registerShift(t, "active", clockTestUser, acts, func(b map[string]string) {
		b["platform"], b["token"] = "ios", strings.Repeat("AB", 32)
	})
	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"updates":false}`, w.Body.String())
	assert.Nil(t, acts.update)
}

func TestRegisterShiftActivity_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		status, caller string
		count          int
		edit           func(map[string]string)
		want           int
	}{
		"not signed in":    {"active", "", 0, nil, http.StatusUnauthorized},
		"someone else's":   {"active", "507f1f77bcf86cd799439012", 0, nil, http.StatusNotFound},
		"already ended":    {"ended", clockTestUser, 0, nil, http.StatusGone},
		"too many devices": {"active", clockTestUser, 10, nil, http.StatusTooManyRequests},
		"unknown platform": {"active", clockTestUser, 0, func(b map[string]string) { b["platform"] = "web" }, http.StatusBadRequest},
		"path in an iOS token": {"active", clockTestUser, 0, func(b map[string]string) {
			b["platform"], b["token"] = "ios", "../../3/device/"+strings.Repeat("ab", 32)
		}, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			acts := &fakeShiftActivities{mine: make([]models.ShiftActivity, tc.count)}
			w, _ := registerShift(t, tc.status, tc.caller, acts, tc.edit)
			assert.Equal(t, tc.want, w.Code)
			assert.Nil(t, acts.update)
		})
	}
}

// Website, bot and app all clock out through this handler.
func TestClockOutEndsTheLockScreenDisplay(t *testing.T) {
	now := primitive.NewDateTimeFromTime(time.Now())
	sess := &models.ClockSession{ID: primitive.NewObjectID(), UserID: clockTestUser, Status: "active", StartedAt: now, LastPayoutAt: now, MaxSessionMinutes: 60}
	acts := &fakeShiftActivities{queried: make(chan string, 1)}
	e := Economy{SDB: &fakeClockSessions{stored: sess}, ShiftDB: acts, Shift: shiftpush.New(acts, nil, nil, nil)}
	r := httptest.NewRequest(http.MethodPost, "/?userId="+clockTestUser, strings.NewReader(`{"sessionId":"`+sess.ID.Hex()+`"}`))
	w := httptest.NewRecorder()
	e.ClockOutHandler(w, r)
	assert.Equal(t, http.StatusOK, w.Code)
	select {
	case id := <-acts.queried:
		assert.Equal(t, sess.ID.Hex(), id)
	case <-time.After(2 * time.Second):
		t.Fatal("clock-out did not end the lock-screen display")
	}
}
