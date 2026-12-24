package shiftpush

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/databases/mocks"
	"github.com/linesmerrill/police-cad-api/models"
)

// dutyRig is a running "On duty" shift on an iPhone, in a community where the
// member has `code` set and `calls` are open.
func dutyRig(t *testing.T, code models.TenCodes, calls func(userID, communityID string) []models.Call, callErr error) (*rig, *models.ShiftActivity) {
	t.Helper()
	user, community := primitive.NewObjectID().Hex(), primitive.NewObjectID()
	s := session("active")
	s.UserID, s.CommunityID = user, community.Hex()
	r := newRig(t, []models.ClockSession{s}, device(s, PlatformIOS, "aa"))

	code.ID = primitive.NewObjectID()
	cursor, err := databases.NewMongoCursorFromDocuments([]interface{}{bson.M{"_id": community, "community": bson.M{
		"tenCodes": []models.TenCodes{code},
		"members":  bson.M{user: bson.M{"tenCodeID": code.ID.Hex()}},
	}}})
	require.NoError(t, err)
	cdb, calldb := &mocks.CommunityDatabase{}, &mocks.CallDatabase{}
	cdb.On("Find", mock.Anything, mock.Anything, mock.Anything).Return(cursor, nil).Maybe()
	calldb.On("Find", mock.Anything, bson.M{
		"call.communityID": bson.M{"$in": []string{community.Hex()}},
		"call.status":      true,
		"call.assignedTo":  bson.M{"$in": []string{user}},
	}, mock.Anything).Return(calls(user, community.Hex()), callErr).Maybe()
	r.svc.Communities, r.svc.Calls = cdb, calldb
	return r, &r.activities.rows[0]
}

func noCalls(string, string) []models.Call { return nil }

func call(communityID, callType string, assigned ...string) models.Call {
	return models.Call{Details: models.CallDetails{
		Title: "Secret title", CommunityID: communityID, Type: callType, AssignedTo: assigned, Status: true}}
}

func TestTick_SendsTheUnitsTenCodeAndCall(t *testing.T) {
	inService := models.TenCodes{Code: "10-8", Category: models.TenCodeCategoryAvailable}
	for name, tc := range map[string]struct {
		code           models.TenCodes
		calls          func(user, community string) []models.Call
		has, hasNoneOf []string
	}{
		"status, no call": {inService, noCalls, []string{`"tenCode":"10-8"`}, []string{"callLabel"}},
		"typed call": {inService, func(u, c string) []models.Call { return []models.Call{call(c, " Traffic Stop ", "other", u)} },
			[]string{`"tenCode":"10-8"`, `"callLabel":"Traffic Stop"`}, []string{"Secret"}},
		"call with no type never shows its title": {inService, func(u, c string) []models.Call { return []models.Call{call(c, "", u)} },
			[]string{`"callLabel":"Active Call"`}, []string{"Secret"}},
		"newest of two calls": {inService, func(u, c string) []models.Call {
			return []models.Call{call(c, "Pursuit", u), call(c, "Traffic Stop", u)}
		}, []string{`"callLabel":"Pursuit"`}, nil},
		"same member's call in another community": {inService, func(u, _ string) []models.Call {
			return []models.Call{call(primitive.NewObjectID().Hex(), "Pursuit", u)}
		}, []string{`"tenCode":"10-8"`}, []string{"callLabel"}},
		"off-duty code left from before the shift": {models.TenCodes{Code: "10-42", Category: models.TenCodeCategoryOffDuty}, noCalls,
			nil, []string{"tenCode"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := dutyRig(t, tc.code, tc.calls, nil)
			require.NoError(t, r.svc.Tick(context.Background()))
			require.Len(t, r.apns, 1)
			for _, want := range tc.has {
				assert.Contains(t, r.apns[0].body, want)
			}
			for _, not := range tc.hasNoneOf {
				assert.NotContains(t, r.apns[0].body, not)
			}
		})
	}
}

func TestTick_CivilianJobsHaveNoUnitStatus(t *testing.T) {
	r, a := dutyRig(t, models.TenCodes{Code: "10-8"}, func(u, c string) []models.Call { return []models.Call{call(c, "Pursuit", u)} }, nil)
	a.StatusLabel = "On shift"
	require.NoError(t, r.svc.Tick(context.Background()))
	require.Len(t, r.apns, 1)
	assert.NotContains(t, r.apns[0].body, "tenCode")
	assert.NotContains(t, r.apns[0].body, "callLabel")
	r.svc.Calls.(*mocks.CallDatabase).AssertNotCalled(t, "Find", mock.Anything, mock.Anything, mock.Anything)
}

func TestTick_PayStillSentWhenStatusLookupFails(t *testing.T) {
	r, _ := dutyRig(t, models.TenCodes{Code: "10-8"}, noCalls, errors.New("mongo is unwell"))
	require.NoError(t, r.svc.Tick(context.Background()))
	require.Len(t, r.apns, 1)
	assert.Contains(t, r.apns[0].body, `"earnedCents":1250`)
}
