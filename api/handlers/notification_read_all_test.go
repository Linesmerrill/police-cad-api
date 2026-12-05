package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/databases/mocks"
	"github.com/linesmerrill/police-cad-api/models"
)

// readAllRequest builds PUT /user/{user_id}/notifications/read-all. bearerID
// stands in for a validated mobile token; userIDQuery and secret for the
// website backend's ?userId= and gateway secret.
func readAllRequest(pathUserID, bearerID, userIDQuery, secret string) *http.Request {
	target := "/api/v1/user/" + pathUserID + "/notifications/read-all"
	if userIDQuery != "" {
		target += "?userId=" + userIDQuery
	}
	req := httptest.NewRequest("PUT", target, nil)
	if secret != "" {
		req.Header.Set(apiGatewayHeader, secret)
	}
	if bearerID != "" {
		req = req.WithContext(api.WithAuthenticatedUserID(req.Context(), bearerID))
	}
	return mux.SetURLVars(req, map[string]string{"user_id": pathUserID})
}

// readAllUserDB returns a user DB mock holding `notifications` for uID.
func readAllUserDB(uID primitive.ObjectID, notifications []models.Notification) *mocks.UserDatabase {
	db := &mocks.UserDatabase{}
	result := &mocks.SingleResultHelper{}
	result.On("Decode", mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(0).(*models.User) = models.User{
			ID:      uID.Hex(),
			Details: models.UserDetails{Notifications: notifications},
		}
	}).Return(nil)
	db.On("FindOne", mock.Anything, bson.M{"_id": uID}, mock.Anything).Return(result)
	return db
}

func runReadAll(db *mocks.UserDatabase, req *http.Request) (*httptest.ResponseRecorder, map[string]interface{}) {
	rr := httptest.NewRecorder()
	User{DB: db}.MarkAllNotificationsAsReadHandler(rr, req)
	var body map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr, body
}

func TestMarkAllNotificationsRead_OwnUserMarksEveryUnread(t *testing.T) {
	uID := primitive.NewObjectID()
	db := readAllUserDB(uID, buildUnseenNotifications(primitive.NewObjectID().Hex(), 5, 3))

	var gotUpdate interface{}
	var gotOpts []*options.UpdateOptions
	db.On("UpdateOne", mock.Anything, bson.M{"_id": uID}, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			gotUpdate = args.Get(2)
			for _, o := range args[3:] {
				gotOpts = append(gotOpts, o.(*options.UpdateOptions))
			}
		}).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil)

	rr, body := runReadAll(db, readAllRequest(uID.Hex(), uID.Hex(), "", ""))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, float64(3), body["updated"])
	db.AssertNumberOfCalls(t, "UpdateOne", 1)
	assert.Equal(t, bson.M{"$set": bson.M{"user.notifications.$[n].seen": true}}, gotUpdate)
	if assert.Len(t, gotOpts, 1) && assert.NotNil(t, gotOpts[0].ArrayFilters) {
		assert.Equal(t, []interface{}{bson.M{"n.seen": bson.M{"$ne": true}}}, gotOpts[0].ArrayFilters.Filters)
	}
}

func TestMarkAllNotificationsRead_ManyUnreadIsOneWrite(t *testing.T) {
	uID := primitive.NewObjectID()
	db := readAllUserDB(uID, buildUnseenNotifications(primitive.NewObjectID().Hex(), 500, 480))
	db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil)

	rr, body := runReadAll(db, readAllRequest(uID.Hex(), uID.Hex(), "", ""))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, float64(480), body["updated"])
	db.AssertNumberOfCalls(t, "UpdateOne", 1)
}

func TestMarkAllNotificationsRead_NoneUnreadWritesNothing(t *testing.T) {
	uID := primitive.NewObjectID()
	db := readAllUserDB(uID, buildUnseenNotifications(primitive.NewObjectID().Hex(), 4, 0))

	rr, body := runReadAll(db, readAllRequest(uID.Hex(), uID.Hex(), "", ""))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, float64(0), body["updated"])
	db.AssertNotCalled(t, "UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestMarkAllNotificationsRead_EmptyListIsZero(t *testing.T) {
	uID := primitive.NewObjectID()
	db := readAllUserDB(uID, nil)

	rr, body := runReadAll(db, readAllRequest(uID.Hex(), uID.Hex(), "", ""))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, float64(0), body["updated"])
}

func TestMarkAllNotificationsRead_WebsiteBackendWithSecret(t *testing.T) {
	t.Setenv(apiGatewayKeyEnv, "s3cret")
	uID := primitive.NewObjectID()
	db := readAllUserDB(uID, buildUnseenNotifications(primitive.NewObjectID().Hex(), 2, 2))
	db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil)

	rr, body := runReadAll(db, readAllRequest(uID.Hex(), "", uID.Hex(), "s3cret"))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, float64(2), body["updated"])
}

func TestMarkAllNotificationsRead_OtherUserRejected(t *testing.T) {
	t.Setenv(apiGatewayKeyEnv, "s3cret")
	victim := primitive.NewObjectID()
	attacker := primitive.NewObjectID().Hex()

	cases := map[string]*http.Request{
		"bearer for another user":            readAllRequest(victim.Hex(), attacker, "", ""),
		"website backend for another user":   readAllRequest(victim.Hex(), "", attacker, "s3cret"),
		"browser forging ?userId= no secret": readAllRequest(victim.Hex(), "", victim.Hex(), ""),
		"browser with a wrong secret":        readAllRequest(victim.Hex(), "", victim.Hex(), "guess"),
		"nobody":                             readAllRequest(victim.Hex(), "", "", ""),
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			db := &mocks.UserDatabase{}
			rr, _ := runReadAll(db, req)
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rr.Code)
			db.AssertNotCalled(t, "FindOne", mock.Anything, mock.Anything, mock.Anything)
			db.AssertNotCalled(t, "UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestMarkAllNotificationsRead_BadUserID(t *testing.T) {
	rr, _ := runReadAll(&mocks.UserDatabase{}, readAllRequest("not-an-id", "not-an-id", "", ""))
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}
