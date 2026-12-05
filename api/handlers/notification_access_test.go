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
	"github.com/stretchr/testify/mock"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/databases/mocks"
	"github.com/linesmerrill/police-cad-api/models"
)

// Every notification route acts only for the caller: the mobile bearer user,
// or the website backend (gateway secret + ?userId= from its session). These
// run each route three ways: as the user (allowed), as another user (403) and
// as nobody (401), plus the website backend and a bare ?userId=.

const testGatewaySecret = "s3cret"

type caller struct {
	bearer string // a validated mobile token's user
	query  string // ?userId=
	secret string // gateway secret header
}

func callerRequest(method, target string, body []byte, vars map[string]string, c caller) *http.Request {
	if c.query != "" {
		target += "?userId=" + c.query
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if c.secret != "" {
		req.Header.Set(apiGatewayHeader, c.secret)
	}
	if c.bearer != "" {
		req = req.WithContext(api.WithAuthenticatedUserID(req.Context(), c.bearer))
	}
	return mux.SetURLVars(req, vars)
}

// userDBWith returns a user DB that holds `notifications` for uID and accepts
// any update. FindOne is matched with or without options.
func userDBWith(uID primitive.ObjectID, notifications []models.Notification) *mocks.UserDatabase {
	db := userDBReadOnly(uID, notifications)
	db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil).Maybe()
	db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil).Maybe()
	return db
}

// userDBReadOnly is userDBWith without the update expectations, for tests that
// capture the write themselves.
func userDBReadOnly(uID primitive.ObjectID, notifications []models.Notification) *mocks.UserDatabase {
	db := &mocks.UserDatabase{}
	result := &mocks.SingleResultHelper{}
	result.On("Decode", mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(0).(*models.User) = models.User{
			ID:      uID.Hex(),
			Details: models.UserDetails{Username: "owner", Notifications: notifications},
		}
	}).Return(nil)
	db.On("FindOne", mock.Anything, mock.Anything).Return(result).Maybe()
	db.On("FindOne", mock.Anything, mock.Anything, mock.Anything).Return(result).Maybe()
	// The v2 list batch-fetches senders with Find; answer with an empty cursor.
	db.On("Find", mock.Anything, mock.Anything, mock.Anything).Return(func(_ context.Context, _ interface{}, _ ...*options.FindOptions) databases.MongoCursor {
		cursor, _ := databases.NewMongoCursorFromDocuments([]interface{}{})
		return cursor
	}, nil).Maybe()
	db.On("Find", mock.Anything, mock.Anything).Return(func(_ context.Context, _ interface{}, _ ...*options.FindOptions) databases.MongoCursor {
		cursor, _ := databases.NewMongoCursorFromDocuments([]interface{}{})
		return cursor
	}, nil).Maybe()
	return db
}

type notificationRoute struct {
	name   string
	method string
	path   func(userID string) string
	vars   func(userID string) map[string]string
	call   func(User, http.ResponseWriter, *http.Request)
}

func notificationRoutes() []notificationRoute {
	const nid = "notification-0"
	return []notificationRoute{
		{
			name: "mark one read", method: "PUT",
			path: func(u string) string { return "/api/v1/user/" + u + "/notifications/" + nid + "/read" },
			vars: func(u string) map[string]string { return map[string]string{"user_id": u, "notification_id": nid} },
			call: func(h User, w http.ResponseWriter, r *http.Request) { h.MarkNotificationAsReadHandler(w, r) },
		},
		{
			name: "delete one", method: "DELETE",
			path: func(u string) string { return "/api/v1/user/" + u + "/notifications/" + nid },
			vars: func(u string) map[string]string { return map[string]string{"user_id": u, "notification_id": nid} },
			call: func(h User, w http.ResponseWriter, r *http.Request) { h.DeleteNotificationHandler(w, r) },
		},
		{
			name: "list v1", method: "GET",
			path: func(u string) string { return "/api/v1/users/" + u + "/notifications" },
			vars: func(u string) map[string]string { return map[string]string{"user_id": u} },
			call: func(h User, w http.ResponseWriter, r *http.Request) { h.GetUserNotificationsHandler(w, r) },
		},
		{
			name: "list v2", method: "GET",
			path: func(u string) string { return "/api/v2/users/" + u + "/notifications" },
			vars: func(u string) map[string]string { return map[string]string{"user_id": u} },
			call: func(h User, w http.ResponseWriter, r *http.Request) { h.GetUserNotificationsHandlerV2(w, r) },
		},
		{
			name: "mark all read", method: "PUT",
			path: func(u string) string { return "/api/v1/user/" + u + "/notifications/read-all" },
			vars: func(u string) map[string]string { return map[string]string{"user_id": u} },
			call: func(h User, w http.ResponseWriter, r *http.Request) { h.MarkAllNotificationsAsReadHandler(w, r) },
		},
	}
}

func TestNotificationRoutes_OnlyTheUserThemselves(t *testing.T) {
	t.Setenv(apiGatewayKeyEnv, testGatewaySecret)
	owner := primitive.NewObjectID()
	other := primitive.NewObjectID().Hex()
	// One unseen notification sent by the owner to themselves, so the v1 list's
	// sender lookup resolves against the same mock.
	notifications := []models.Notification{{
		ID: "notification-0", SentFromID: owner.Hex(), SentToID: owner.Hex(),
		Type: "friend_request", CreatedAt: "2026-12-05T12:00:00Z",
	}}

	cases := []struct {
		name   string
		caller caller
		want   int
	}{
		{"own user (mobile bearer)", caller{bearer: owner.Hex()}, http.StatusOK},
		{"own user (website backend)", caller{query: owner.Hex(), secret: testGatewaySecret}, http.StatusOK},
		{"other user (bearer)", caller{bearer: other}, http.StatusForbidden},
		{"other user (website backend)", caller{query: other, secret: testGatewaySecret}, http.StatusForbidden},
		{"?userId= without the secret", caller{query: owner.Hex()}, http.StatusUnauthorized},
		{"wrong secret", caller{query: owner.Hex(), secret: "guess"}, http.StatusUnauthorized},
		{"no auth", caller{}, http.StatusUnauthorized},
	}

	for _, route := range notificationRoutes() {
		for _, tc := range cases {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				db := userDBWith(owner, notifications)
				rr := httptest.NewRecorder()
				req := callerRequest(route.method, route.path(owner.Hex()), nil, route.vars(owner.Hex()), tc.caller)
				route.call(User{DB: db}, rr, req)

				assert.Equal(t, tc.want, rr.Code, rr.Body.String())
				if tc.want != http.StatusOK {
					db.AssertNotCalled(t, "FindOne", mock.Anything, mock.Anything)
					db.AssertNotCalled(t, "FindOne", mock.Anything, mock.Anything, mock.Anything)
					db.AssertNotCalled(t, "UpdateOne", mock.Anything, mock.Anything, mock.Anything)
					db.AssertNotCalled(t, "UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				}
			})
		}
	}
}

func addNotificationBody(t *testing.T, sentFromID, sentToID string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{
		"sentFromID": sentFromID,
		"sentToID":   sentToID,
		"type":       "join_request",
		"data2":      "Test Community",
	})
	assert.NoError(t, err)
	return b
}

func TestAddNotification_SenderIsTheCaller(t *testing.T) {
	t.Setenv(apiGatewayKeyEnv, testGatewaySecret)
	sender := primitive.NewObjectID().Hex()
	recipient := primitive.NewObjectID()
	impostor := primitive.NewObjectID().Hex()

	cases := []struct {
		name   string
		from   string
		caller caller
		want   int
	}{
		{"own user (mobile bearer)", sender, caller{bearer: sender}, http.StatusOK},
		{"own user (website backend)", sender, caller{query: sender, secret: testGatewaySecret}, http.StatusOK},
		{"empty sender is filled in with the caller", "", caller{bearer: sender}, http.StatusOK},
		{"names another sender (bearer)", sender, caller{bearer: impostor}, http.StatusForbidden},
		{"names another sender (website backend)", sender, caller{query: impostor, secret: testGatewaySecret}, http.StatusForbidden},
		{"?userId= without the secret", sender, caller{query: sender}, http.StatusUnauthorized},
		{"no auth", sender, caller{}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := userDBReadOnly(recipient, nil)
			var pushed interface{}
			db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { pushed = args.Get(2) }).
				Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil).Maybe()
			db.On("UpdateOne", mock.Anything, mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { pushed = args.Get(2) }).
				Return(&mongo.UpdateResult{MatchedCount: 1, ModifiedCount: 1}, nil).Maybe()

			rr := httptest.NewRecorder()
			req := callerRequest("POST", "/api/v1/users/notifications",
				addNotificationBody(t, tc.from, recipient.Hex()), nil, tc.caller)
			User{DB: db}.AddNotificationHandler(rr, req)

			assert.Equal(t, tc.want, rr.Code, rr.Body.String())
			if tc.want == http.StatusOK {
				// The stored notification names the caller as its sender.
				stored := findSentFromID(pushed)
				assert.Equal(t, sender, stored)
			} else {
				assert.Nil(t, pushed, "a refused notification is never written")
			}
		})
	}
}

// findSentFromID digs the stored notification's sender out of whichever
// update shape the handler used ($push of one notification, or $set of a list).
func findSentFromID(update interface{}) string {
	m, ok := update.(bson.M)
	if !ok {
		return ""
	}
	for _, op := range []string{"$push", "$set"} {
		inner, ok := m[op].(bson.M)
		if !ok {
			continue
		}
		switch v := inner["user.notifications"].(type) {
		case models.Notification:
			return v.SentFromID
		case []models.Notification:
			if len(v) > 0 {
				return v[len(v)-1].SentFromID
			}
		}
	}
	return ""
}
