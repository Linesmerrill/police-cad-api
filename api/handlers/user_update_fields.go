package handlers

import (
	"strings"
)

// userEditableFields are the only keys PUT /api/v1/user/{user_id} writes.
// They are the profile fields the website and mobile app actually send:
// profile picture and background, call sign (the dispatch unit console and
// mobile Manage Units also set it on other members), username, address and
// avatar from the mobile profile editor.
//
// Everything else on the user record (password, email, verification state,
// subscription, deactivation, suspension, communities, notifications, reset
// tokens and so on) has its own flow with its own checks, and is dropped
// here. Unknown keys are ignored rather than refused, because the mobile
// profile editor sends the whole profile, email included, back on save.
var userEditableFields = map[string]bool{
	"username":        true,
	"callSign":        true,
	"address":         true,
	"avatar":          true,
	"profilePicture":  true,
	"backgroundImage": true,
}

// freeSubscription is the one subscription write this route still accepts: the
// mobile app reverting an expired subscription to free (contexts/UserProvider.js).
// It can only ever take a plan away, never grant one.
func freeSubscription() map[string]interface{} {
	return map[string]interface{}{
		"active":    false,
		"plan":      "free",
		"isAnnual":  false,
		"cancelAt":  nil,
		"createdAt": nil,
	}
}

func isFreeSubscriptionDowngrade(value interface{}) bool {
	m, ok := value.(map[string]interface{})
	if !ok {
		return false
	}
	active, _ := m["active"].(bool)
	plan, _ := m["plan"].(string)
	return !active && strings.EqualFold(strings.TrimSpace(plan), "free")
}

// allowedUserUpdate keeps the keys of a PUT /user/{user_id} body that the
// route may write, as "user.<key>" paths for $set. The subscription downgrade
// is written in its canonical form, not as sent. The second value lists the
// keys that were dropped, for logging.
func allowedUserUpdate(fields map[string]interface{}) (map[string]interface{}, []string) {
	set := map[string]interface{}{}
	var dropped []string
	for key, value := range fields {
		switch {
		case userEditableFields[key]:
			set["user."+key] = value
		case key == "subscription" && isFreeSubscriptionDowngrade(value):
			set["user.subscription"] = freeSubscription()
		default:
			dropped = append(dropped, key)
		}
	}
	return set, dropped
}
