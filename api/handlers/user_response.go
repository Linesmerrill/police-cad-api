package handlers

import (
	"encoding/json"
	"strings"

	"github.com/linesmerrill/police-cad-api/models"
)

// marshalUserWithoutNotifications is the GET /user/{user_id} response. The
// notifications stored on a user are unbounded (one account had 2,915, about
// 900 KB, fetched on every app launch) and have their own paginated endpoint.
//
// The key is left out rather than sent empty: released apps load this record
// into the profile form and PUT all of it back.
func marshalUserWithoutNotifications(user models.User) ([]byte, error) {
	b, err := json.Marshal(user.Details)
	if err != nil {
		return nil, err
	}
	details := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &details); err != nil {
		return nil, err
	}
	delete(details, "notifications")
	return json.Marshal(struct {
		ID      string                     `json:"_id"`
		Details map[string]json.RawMessage `json:"user"`
		Version int32                      `json:"__v"`
	}{user.ID, details, user.Version})
}

// userFieldsNotFromClients are never written by PUT /user/{user_id}. Each has
// its own endpoint. GET returns the secrets blanked (models.UserDetails), so
// the app's profile form, which sends the whole record back, was saving an
// empty password over the real one.
var userFieldsNotFromClients = map[string]bool{
	"password":                 true,
	"passwordChangedAt":        true,
	"resetPasswordToken":       true,
	"resetPasswordExpires":     true,
	"emailVerificationToken":   true,
	"emailVerificationExpires": true,
	"notifications":            true,
}

// clientWritableUserField reports whether PUT /user/{user_id} may write key,
// including a dotted path into a field.
func clientWritableUserField(key string) bool {
	field, _, _ := strings.Cut(key, ".")
	return !userFieldsNotFromClients[field]
}
