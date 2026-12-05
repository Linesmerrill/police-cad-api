package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/config"
	"github.com/linesmerrill/police-cad-api/models"
)

// MarkAllNotificationsAsReadHandler marks every unread notification of a user
// read in one write, and returns how many it changed.
//
// PUT /api/v1/user/{user_id}/notifications/read-all -> {"updated": n}
//
// A user can only clear their own. The caller is identified the way the admin
// balance adjustment identifies it (resolveAdjustActor): the mobile app's
// bearer token, or the website backend, which holds the gateway secret and
// fills ?userId= in from the logged-in session. A browser can present neither,
// so it cannot clear someone else's bell by putting their ID in the path.
//
// Idempotent: with nothing unread it writes nothing and answers 0.
func (u User) MarkAllNotificationsAsReadHandler(w http.ResponseWriter, r *http.Request) {
	userID := mux.Vars(r)["user_id"]
	uID, err := primitive.ObjectIDFromHex(userID)
	if err != nil {
		config.ErrorStatus("invalid user_id", http.StatusBadRequest, w, err)
		return
	}

	actorID := resolveAdjustActor(r)
	if actorID == "" {
		config.ErrorStatus("authentication required", http.StatusUnauthorized, w,
			fmt.Errorf("mark all notifications read: no authenticated caller"))
		return
	}
	if actorID != userID {
		config.ErrorStatus("you can only mark your own notifications read", http.StatusForbidden, w,
			fmt.Errorf("mark all notifications read: caller %s is not user %s", actorID, userID))
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{"_id": uID}
	dbResp := models.User{}
	projection := options.FindOne().SetProjection(bson.M{"user.notifications": 1})
	if err := u.DB.FindOne(ctx, filter, projection).Decode(&dbResp); err != nil {
		config.InfoStatus("user not found", http.StatusNotFound, w, err)
		return
	}

	unread := 0
	for _, n := range dbResp.Details.Notifications {
		if !n.Seen {
			unread++
		}
	}

	if unread > 0 {
		// One write: the array filter flips every unread element and leaves the
		// rest, including any that arrive between the read above and this update,
		// exactly as they are except for being marked seen.
		update := bson.M{"$set": bson.M{"user.notifications.$[n].seen": true}}
		opts := options.Update().SetArrayFilters(options.ArrayFilters{
			Filters: []interface{}{bson.M{"n.seen": bson.M{"$ne": true}}},
		})
		if _, err := u.DB.UpdateOne(ctx, filter, update, opts); err != nil {
			config.ErrorStatus("failed to mark notifications read", http.StatusInternalServerError, w, err)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]int{"updated": unread})
}
