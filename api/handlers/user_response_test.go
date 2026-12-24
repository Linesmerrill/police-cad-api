package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
)

const responseTestUser = "5fc51f36c72ff10004dca381"

type storedUser struct{ user models.User }

func (s storedUser) Decode(v interface{}) error {
	*v.(*models.User) = s.user
	return nil
}

type fakeUserStore struct {
	databases.UserDatabase
	user       models.User
	projection interface{}
	set        bson.M
}

func (f *fakeUserStore) FindOne(_ context.Context, _ interface{}, opts ...*options.FindOneOptions) databases.SingleResultHelper {
	if len(opts) > 0 {
		f.projection = opts[0].Projection
	}
	return storedUser{f.user}
}

func (f *fakeUserStore) UpdateOne(_ context.Context, _ interface{}, update interface{}, _ ...*options.UpdateOptions) (*mongo.UpdateResult, error) {
	f.set = update.(bson.M)["$set"].(bson.M)
	return &mongo.UpdateResult{MatchedCount: 1}, nil
}

func getUser(t *testing.T, store *fakeUserStore) []byte {
	t.Helper()
	req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/", nil), map[string]string{"user_id": responseTestUser})
	rec := httptest.NewRecorder()
	User{DB: store}.UserHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.Bytes()
}

func TestUserHandler_LeavesNotificationsOut(t *testing.T) {
	store := &fakeUserStore{user: models.User{ID: responseTestUser, Version: 3, Details: models.UserDetails{
		Username:      "merrill",
		Password:      "hash",
		Communities:   []models.UserCommunity{{CommunityID: "c1", Status: "approved"}},
		Notifications: make([]models.Notification, 2915),
	}}}
	body := getUser(t, store)

	assert.Equal(t, bson.M{"user.notifications": 0}, store.projection)
	assert.Less(t, len(body), 5000)

	var got, full map[string]interface{}
	assert.NoError(t, json.Unmarshal(body, &got))
	b, _ := json.Marshal(store.user)
	assert.NoError(t, json.Unmarshal(b, &full))
	// Absent, not empty; everything else exactly as before.
	assert.NotContains(t, got["user"], "notifications")
	delete(full["user"].(map[string]interface{}), "notifications")
	assert.Equal(t, full, got)
}

// Released apps PUT the whole GET response back from the profile form.
func TestUpdateUser_RoundTripKeepsPasswordAndNotifications(t *testing.T) {
	store := &fakeUserStore{user: models.User{ID: responseTestUser, Details: models.UserDetails{Username: "merrill", Password: "hash"}}}
	var got struct {
		User map[string]interface{} `json:"user"`
	}
	assert.NoError(t, json.Unmarshal(getUser(t, store), &got))
	got.User["callSign"] = "1A-12"
	// From an app that loaded the record before notifications were left out.
	got.User["notifications"] = nil
	got.User["notifications.0.seen"] = true
	b, _ := json.Marshal(got.User)

	req := mux.SetURLVars(httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(b)), map[string]string{"user_id": responseTestUser})
	rec := httptest.NewRecorder()
	User{DB: store}.UpdateUserByIDHandler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1A-12", store.set["user.callSign"])
	assert.Equal(t, "merrill", store.set["user.username"])
	for _, key := range []string{"password", "resetPasswordToken", "resetPasswordExpires", "emailVerificationToken", "emailVerificationExpires", "notifications", "notifications.0.seen"} {
		assert.NotContains(t, store.set, "user."+key)
	}
}
