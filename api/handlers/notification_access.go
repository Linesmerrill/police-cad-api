package handlers

import (
	"fmt"
	"net/http"

	"github.com/linesmerrill/police-cad-api/config"
)

// requireSelf answers whether the caller is the user named in the request,
// and writes the refusal when they are not: 401 when the caller cannot be
// identified, 403 when they are someone else.
//
// The caller is identified the same way as the admin balance adjustment
// (resolveAdjustActor): the mobile app's bearer token, or the website
// backend, which holds the gateway secret and fills ?userId= in from the
// logged-in session. The user ID in the path on its own proves nothing.
//
// Refusals log at info level: they are expected traffic (an old client, an
// expired session), and ErrorStatus would log a stack trace for each one.
func requireSelf(w http.ResponseWriter, r *http.Request, userID, what string) bool {
	actorID := resolveAdjustActor(r)
	if actorID == "" {
		config.InfoStatus("authentication required", http.StatusUnauthorized, w,
			fmt.Errorf("%s: no authenticated caller", what))
		return false
	}
	if actorID != userID {
		config.InfoStatus("you can only access your own notifications", http.StatusForbidden, w,
			fmt.Errorf("%s: caller %s is not user %s", what, actorID, userID))
		return false
	}
	return true
}
