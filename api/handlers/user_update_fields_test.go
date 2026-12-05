package handlers

import (
	"bytes"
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

	"github.com/linesmerrill/police-cad-api/databases/mocks"
)

// putUser runs PUT /api/v1/user/{user_id} with `body` and returns what the
// handler asked Mongo to $set.
func putUser(t *testing.T, body map[string]interface{}) (int, bson.M) {
	t.Helper()
	uID := primitive.NewObjectID()
	db := &mocks.UserDatabase{}
	var set bson.M
	db.On("UpdateOne", mock.Anything, bson.M{"_id": uID}, mock.Anything).
		Run(func(args mock.Arguments) { set = args.Get(2).(bson.M)["$set"].(bson.M) }).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil)

	raw, err := json.Marshal(body)
	assert.NoError(t, err)
	req := httptest.NewRequest("PUT", "/api/v1/user/"+uID.Hex(), bytes.NewReader(raw))
	req = mux.SetURLVars(req, map[string]string{"user_id": uID.Hex()})
	rr := httptest.NewRecorder()
	User{DB: db}.UpdateUserByIDHandler(rr, req)
	return rr.Code, set
}

func TestUpdateUser_WritesTheProfileFieldsClientsSend(t *testing.T) {
	code, set := putUser(t, map[string]interface{}{
		"username":        "newname",
		"callSign":        "1-ADAM-12",
		"address":         "1 Test Way",
		"avatar":          "a.png",
		"profilePicture":  "https://example.test/p.png",
		"backgroundImage": "https://example.test/b.png",
	})
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "newname", set["user.username"])
	assert.Equal(t, "1-ADAM-12", set["user.callSign"])
	assert.Equal(t, "1 Test Way", set["user.address"])
	assert.Equal(t, "a.png", set["user.avatar"])
	assert.Equal(t, "https://example.test/p.png", set["user.profilePicture"])
	assert.Equal(t, "https://example.test/b.png", set["user.backgroundImage"])
	assert.Contains(t, set, "user.updatedAt")
}

func TestUpdateUser_IgnoresEverythingElse(t *testing.T) {
	// Fields that belong to other flows, and keys that are not fields at all.
	code, set := putUser(t, map[string]interface{}{
		"callSign":                 "T-1",
		"password":                 "$2a$10$examplehash",
		"email":                    "someone@example.test",
		"emailVerified":            true,
		"isDeactivated":            true,
		"suspension":               map[string]interface{}{"active": false},
		"communities":              []interface{}{},
		"notifications":            []interface{}{},
		"resetPasswordToken":       "x",
		"subscription":             map[string]interface{}{"active": true, "plan": "premium_plus"},
		"subscription.active":      true,
		"$where":                   "1",
		"user.password":            "x",
		"lastAccessedCommunity":    map[string]interface{}{"communityID": "x"},
		"departmentCallSigns.evil": "x",
	})
	assert.Equal(t, http.StatusOK, code, "old clients that send extra fields keep working")
	assert.Equal(t, bson.M{"user.callSign": "T-1", "user.updatedAt": set["user.updatedAt"]}, set)
}

func TestUpdateUser_SubscriptionOnlyDowngradesToFree(t *testing.T) {
	// The mobile app reverting an expired subscription (contexts/UserProvider.js).
	_, set := putUser(t, map[string]interface{}{
		"subscription": map[string]interface{}{
			"active": false, "plan": "free", "isAnnual": false, "cancelAt": nil, "createdAt": nil,
		},
	})
	assert.Equal(t, freeSubscription(), set["user.subscription"])

	// Anything that is not that downgrade is ignored, however it is dressed up.
	for _, sub := range []interface{}{
		map[string]interface{}{"active": true, "plan": "free"},
		map[string]interface{}{"active": false, "plan": "premium"},
		map[string]interface{}{"plan": "premium_plus"},
		"premium",
		true,
	} {
		_, set := putUser(t, map[string]interface{}{"subscription": sub})
		assert.NotContains(t, set, "user.subscription", "%v", sub)
	}

	// A downgrade carrying extra fields is written in its canonical form only.
	_, set = putUser(t, map[string]interface{}{
		"subscription": map[string]interface{}{"active": false, "plan": "Free", "stripeCustomerId": "cus_x", "isAnnual": true},
	})
	assert.Equal(t, freeSubscription(), set["user.subscription"])
}
