package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/checkout/session"
	"github.com/stripe/stripe-go/v82/coupon"
	"github.com/stripe/stripe-go/v82/subscription"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.uber.org/zap"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/api/scheduler"
	"github.com/linesmerrill/police-cad-api/config"
	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
)

// leaderboardCacheEntry stores cached leaderboard results
type leaderboardCacheEntry struct {
	Data       []map[string]interface{}
	TotalCount int64
	ExpiresAt  time.Time
}

var (
	leaderboardCacheMu sync.RWMutex
	leaderboardCache   = map[string]leaderboardCacheEntry{}
)

// communityPromotionPricing maps tier -> durationMonths -> total price in dollars.
// Must match the frontend PRICING constant in community-pricing/page.tsx.
var communityPromotionPricing = map[string]map[int]float64{
	"basic":    {1: 3, 3: 7, 6: 12},
	"standard": {1: 5, 3: 12, 6: 20},
	"premium":  {1: 8, 3: 19, 6: 32},
	"elite":    {1: 15, 3: 36, 6: 60},
}

// defaultPermissionDefs defines the canonical list of permissions every role should have.
// When new permissions are added here, they will be automatically backfilled on existing
// roles when fetched via GetRolesByCommunityIDHandler.
var defaultPermissionDefs = []struct {
	Name        string
	Description string
}{
	{"manage community settings", "Allows managing community settings"},
	{"manage community events", "Allows managing community events"},
	{"manage departments", "Allows managing departments"},
	{"manage roles", "Allows managing roles"},
	{"manage members", "Allows managing members"},
	{"manage bans", "Allows managing bans"},
	{"manage most wanted", "Allows managing the most wanted list (add, edit, delete, reorder entries)"},
	{"manage records", "Allows deleting civilian records (citations, written warnings, arrest reports) on departments where civilian record deletion is restricted"},
	{"manage ranks", "Allows managing LEO ranks and assigning ranks to members"},
	{"manage forms", "Allows creating, editing and archiving this community's forms and reports"},
	{"view audit logs", "Allows viewing the community audit log"},
	{"administrator", "Members with this permission will have every permission and will also bypass all community specific permissions or restrictions (for example, these members would get access to all settings and pages). This is a dangerous permission to grant."},
}

// isApprovedDepartmentMember reports whether a department member entry counts
// as membership. "approved" is what the member list shows; a "pending" request
// and a "denied" one are entries in the same array but are not membership.
func isApprovedDepartmentMember(m models.MemberStatus) bool {
	return m.Status == "approved"
}

// departmentMembership is what a department's members array says about the
// people in a community: who is in it, and who is waiting on a decision.
type departmentMembership struct {
	// ApprovedIDs are the users actually in the department.
	ApprovedIDs []primitive.ObjectID
	// Requests maps a user id to the status of their entry when it is not
	// membership: "pending" for a join request nobody has actioned, "denied"
	// for one that was turned down.
	Requests map[string]string
}

// getDepartmentMembership reads the given department's members array. Used by
// the community-members and members/search endpoints so the "Add Members"
// screen on mobile and web can leave out people already in the department
// without filtering client-side and shrinking each page below the requested
// limit, and can show who is waiting to join. Returns the zero value on any
// lookup failure — callers treat that as "no exclusion, nothing pending".
func getDepartmentMembership(ctx context.Context, commDB databases.CommunityDatabase, communityID, departmentID string) departmentMembership {
	empty := departmentMembership{}
	if communityID == "" || departmentID == "" {
		return empty
	}
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		return empty
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		return empty
	}
	community, err := commDB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil || community == nil {
		return empty
	}
	for _, dept := range community.Details.Departments {
		if dept.ID != dID {
			continue
		}
		seen := make(map[string]bool, len(dept.Members))
		out := departmentMembership{
			ApprovedIDs: make([]primitive.ObjectID, 0, len(dept.Members)),
			Requests:    map[string]string{},
		}
		for _, m := range dept.Members {
			if m.UserID == "" || seen[m.UserID] {
				continue
			}
			seen[m.UserID] = true
			// Approved members only are excluded. A pending join request is an
			// entry in this same list, and excluding those hid the requester
			// from the picker while the department's own member list — which
			// shows approved members only — said they were not in it. The
			// person simply could not be added by anyone.
			if !isApprovedDepartmentMember(m) {
				out.Requests[m.UserID] = m.Status
				continue
			}
			if oid, oerr := primitive.ObjectIDFromHex(m.UserID); oerr == nil {
				out.ApprovedIDs = append(out.ApprovedIDs, oid)
			}
		}
		return out
	}
	return empty
}

// backfillPermissions adds any missing default permissions to a role's permission list.
// Missing permissions are added with Enabled: false.
func backfillPermissions(roles []models.Role) []models.Role {
	for i := range roles {
		existing := make(map[string]bool, len(roles[i].Permissions))
		for _, p := range roles[i].Permissions {
			existing[p.Name] = true
		}
		for _, def := range defaultPermissionDefs {
			if !existing[def.Name] {
				roles[i].Permissions = append(roles[i].Permissions, models.Permission{
					ID:          primitive.NewObjectID(),
					Name:        def.Name,
					Description: def.Description,
					Enabled:     false,
				})
			}
		}
	}
	return roles
}

// calculateProrationCredit computes the unused-value credit in cents for a boost upgrade.
// Returns 0 if proration cannot be calculated (missing dates, expired, etc.).
func calculateProrationCredit(sub models.Subscription) int64 {
	if sub.PurchaseDate == "" || sub.ExpirationDate == "" || sub.DurationMonths <= 0 || sub.Plan == "" {
		return 0
	}

	purchaseTime, err := time.Parse(time.RFC3339, sub.PurchaseDate)
	if err != nil {
		return 0
	}
	expirationTime, err := time.Parse(time.RFC3339, sub.ExpirationDate)
	if err != nil {
		return 0
	}

	now := time.Now()
	if now.After(expirationTime) || now.Before(purchaseTime) {
		return 0
	}

	totalDuration := expirationTime.Sub(purchaseTime).Seconds()
	if totalDuration <= 0 {
		return 0
	}

	remainingDuration := expirationTime.Sub(now).Seconds()
	unusedFraction := remainingDuration / totalDuration

	plan := strings.ToLower(sub.Plan)
	durations, ok := communityPromotionPricing[plan]
	if !ok {
		return 0
	}
	originalPrice, ok := durations[sub.DurationMonths]
	if !ok || originalPrice <= 0 {
		return 0
	}

	creditCents := int64(math.Floor(originalPrice * unusedFraction * 100))
	if creditCents < 0 {
		creditCents = 0
	}
	return creditCents
}

// getStringOrDefault returns the new value if non-empty, otherwise returns the default
func getStringOrDefault(newVal, defaultVal string) string {
	if newVal != "" {
		return newVal
	}
	return defaultVal
}

// Community struct mostly used for mocking tests
type Community struct {
	DB       databases.CommunityDatabase
	UDB      databases.UserDatabase
	ADB      databases.ArchivedCommunityDatabase
	IDB      databases.InviteCodeDatabase
	UPDB     databases.UserPreferencesDatabase
	CDB      databases.CivilianDatabase
	VDB      databases.VehicleDatabase
	FDB      databases.FirearmDatabase
	DBHelper databases.DatabaseHelper
	PTDB     databases.PushTokenDatabase
	ALDB     databases.AuditLogDatabase
	TLDB     databases.ToneLogDatabase
	OffDB    databases.RpPromoOffenseDatabase
}

// CommunityHandler returns a community given a communityID
func (c Community) CommunityHandler(w http.ResponseWriter, r *http.Request) {
	commID := mux.Vars(r)["community_id"]

	// Retrieve optional query parameters
	field := r.URL.Query().Get("field")
	value := r.URL.Query().Get("value")

	zap.S().Debugf("community_id: %v, field: %v, value: %v", commID, field, value)

	cID, err := primitive.ObjectIDFromHex(commID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Base filter
	filter := bson.M{"_id": cID}

	// Add dynamic filter if field and value are provided
	if field != "" && value != "" {
		filter["community."+field] = value
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Use the IncludingPending variant so we can distinguish a pending-deletion
	// community (410 Gone with a body that lets the client render a route-block
	// page) from a truly missing one (404).
	dbResp, err := c.DB.FindOneIncludingPending(ctx, filter)
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}
	if dbResp.Details.PendingDeletionAt != nil {
		writePendingDeletionGone(w, dbResp)
		return
	}

	// Self-healing: bring legacy pre-permissions communities up to the current
	// schema (a Head Admin role for the owner, default reference data, an
	// initialized members map) so the owner isn't locked out of their own
	// community. Idempotent — writes only when something is actually missing,
	// so healthy communities just read. Re-fetch on repair so this response
	// reflects the healed document.
	if actions, healErr := applyCommunityBackfill(ctx, c.DB, dbResp); healErr != nil {
		zap.S().Warnw("failed to heal legacy community schema", "community_id", commID, "error", healErr)
	} else if len(actions) > 0 {
		zap.S().Infow("healed legacy community schema", "community_id", commID, "actions", actions)
		if healed, refErr := c.DB.FindOneIncludingPending(ctx, filter); refErr == nil {
			dbResp = healed
		}
	}

	// Self-healing: make the owner an approved member of their own community.
	// Pre-2025 communities never gave their owner a user.communities entry, so
	// every surface offered them "Request to Join". Runs before the live member
	// count below so the count includes them. See owner_membership_heal.go.
	if healOwnerMembership(ctx, c.UDB, c.DB, dbResp) {
		zap.S().Infow("healed owner membership", "community_id", commID, "owner_id", dbResp.Details.OwnerID)
	}

	// Ensure no role has nil Permissions or Members — nil slices serialize as
	// JSON null, which crashes mobile clients that call .some() on the array.
	for i := range dbResp.Details.Roles {
		if dbResp.Details.Roles[i].Permissions == nil {
			dbResp.Details.Roles[i].Permissions = []models.Permission{}
		}
		if dbResp.Details.Roles[i].Members == nil {
			dbResp.Details.Roles[i].Members = []string{}
		}
	}

	// Self-healing: overwrite the denormalized MembersCount with a live count
	// from the users collection. Protects against historical drift (e.g. bans
	// that did not decrement the stored field). Uses the same filter as
	// CommunityMembersHandler so both endpoints agree. Backed by the
	// {user.communities.communityId, user.communities.status} compound index
	// (scripts/create_indexes.js).
	memberFilter := bson.M{
		"$and": []bson.M{
			{"user.communities": bson.M{"$exists": true}},
			{"user.communities": bson.M{"$ne": nil}},
			{"user.communities": bson.M{
				"$elemMatch": bson.M{
					"communityId": commID,
					"status":      "approved",
				},
			}},
		},
	}
	if liveCount, countErr := c.UDB.CountDocuments(ctx, memberFilter); countErr == nil {
		dbResp.Details.MembersCount = int(liveCount)
	} else {
		zap.S().Warnw("failed to compute live membersCount; falling back to stored value",
			"community_id", commID, "error", countErr)
	}

	b, err := json.Marshal(dbResp)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// applyCommunityBackfill brings a community up to the current schema using the
// canonical, non-destructive rules in models.BuildCommunityBackfill. It writes
// only when there is something to repair and returns the list of actions taken
// (nil when the community was already healthy). Shared by the owner-facing
// community load path and the admin schema-sync endpoint.
func applyCommunityBackfill(ctx context.Context, cdb databases.CommunityDatabase, community *models.Community) ([]string, error) {
	set, actions := models.BuildCommunityBackfill(community)
	if len(actions) == 0 {
		return nil, nil
	}
	if err := cdb.UpdateOne(ctx, bson.M{"_id": community.ID}, bson.M{"$set": set}); err != nil {
		return nil, err
	}
	return actions, nil
}

// writeCreateCommunityError renders a create-community rejection that a client
// can actually show to a user.
//
// The body carries the reason twice on purpose. `error`/`message` sit at the
// top level, which is the shape the community_limit_reached 403 has always
// used and the shape both clients now read. The nested `response` object
// mirrors them so anything still parsing the standard API error envelope
// (models.ErrorMessageResponse) keeps working. Extra context -- plan, cap,
// active -- is merged in at the top level for the cap case.
//
// These are expected, user-caused rejections, so they log at Info: routing
// them through config.ErrorStatus would emit a stacktrace per attempt and
// flood the logs (see the ErrorStatus note in the handler docs). Previously
// the cap path wrote its response inline with no logging at all, which meant a
// user hitting their limit left no trace anywhere.
func writeCreateCommunityError(w http.ResponseWriter, status int, code, message string, extra map[string]interface{}) {
	zap.S().Infow("create community rejected", "code", code, "status", status)

	body := map[string]interface{}{
		"error":   code,
		"message": message,
		"response": map[string]interface{}{
			"error":   code,
			"message": message,
		},
	}
	for k, v := range extra {
		body[k] = v
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// CreateCommunityHandler creates a new community
func (c Community) CreateCommunityHandler(w http.ResponseWriter, r *http.Request) {
	var newCommunity models.Community

	// Parse the request body to get the new community details
	if err := json.NewDecoder(r.Body).Decode(&newCommunity); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Resolve the owner BEFORE writing anything. This used to be validated
	// only after InsertOne, which meant a request carrying no usable ownerID
	// -- a logged-out web visitor (/communities has no auth gate, so the
	// template renders an empty user), or a mobile client whose SecureStore
	// "userId" had been cleared -- still inserted a community, then 400'd. The
	// caller saw "failed to create community" and every retry orphaned another
	// ownerless document that no user could see, administer or delete.
	//
	// Validating first also means the cap check below can no longer be skipped
	// by simply omitting ownerID.
	ownerHex := strings.TrimSpace(newCommunity.Details.OwnerID)
	if ownerHex == "" {
		writeCreateCommunityError(w, http.StatusBadRequest, "missing_owner",
			"We could not tell who is creating this community. Sign out, sign back in and try again.", nil)
		return
	}
	uID, err := primitive.ObjectIDFromHex(ownerHex)
	if err != nil {
		writeCreateCommunityError(w, http.StatusBadRequest, "invalid_owner",
			"We could not tell who is creating this community. Sign out, sign back in and try again.", nil)
		return
	}
	newCommunity.Details.OwnerID = ownerHex

	// Enforce the owned-community cap. CDB.CountDocuments already excludes
	// pending-deletion communities, so a user who soft-deleted their only
	// free-tier community can immediately create a fresh one. Hard-deletes
	// (admin force-delete) likewise free up a slot. We fetch the owner's
	// plan from the user record rather than trusting anything client-side.
	capCtx, capCancel := api.WithQueryTimeout(r.Context())
	defer capCancel()
	var owner models.User
	if findErr := c.UDB.FindOne(capCtx, bson.M{"_id": uID}).Decode(&owner); findErr == nil {
		plan := models.PlanFromUser(&owner)
		cap := models.CommunityCap(plan)
		active, _ := c.DB.CountDocuments(capCtx, bson.M{"community.ownerID": ownerHex})
		if int(active) >= cap {
			writeCreateCommunityError(w, http.StatusForbidden, "community_limit_reached",
				fmt.Sprintf("Your %s plan allows up to %d communities. Upgrade your plan or delete an existing community to create another.", plan, cap),
				map[string]interface{}{"plan": plan, "cap": cap, "active": active})
			return
		}
	}

	// Generate a new _id for the community
	newCommunity.ID = primitive.NewObjectID()
	// Set the createdAt and updatedAt fields to the current time
	newCommunity.Details.CreatedAt = primitive.NewDateTimeFromTime(time.Now())
	newCommunity.Details.UpdatedAt = primitive.NewDateTimeFromTime(time.Now())
	newCommunity.Details.InviteCodeIds = []string{}
	newCommunity.Details.BanList = []string{}
	newCommunity.Details.Departments = []models.Department{}
	newCommunity.Details.TenCodes = models.DefaultTenCodes()
	newCommunity.Details.Fines = models.DefaultCommunityFines()
	newCommunity.Details.PenalCodes = models.DefaultCommunityPenalCodes()
	newCommunity.Details.MembersCount = 1

	// Normalize onboarding content at creation too. Fill rates say this is where
	// it will actually be set: across live public communities, fields on the
	// create form are filled 78-89% of the time while fields that live only in
	// settings sit at 0.4-4.7%. An invite typed without a scheme is stored
	// canonically rather than refused, since a rejected create loses the whole
	// community over a missing "https://".
	newCommunity.Details.DiscordInviteURL = models.NormalizeDiscordInviteURL(newCommunity.Details.DiscordInviteURL)
	newCommunity.Details.OnboardingSteps = models.NormalizeOnboardingSteps(newCommunity.Details.OnboardingSteps)

	// Initialize the events slice if it is null
	if newCommunity.Details.Events == nil {
		newCommunity.Details.Events = []models.Event{}
	}

	// Add the Head Admin role to the community. The canonical role lives in the
	// models package so create-time and the legacy schema-sync stamp identical
	// roles (see models/community_backfill.go).
	newCommunity.Details.Roles = append(newCommunity.Details.Roles, models.BuildHeadAdminRole(newCommunity.Details.OwnerID))

	// Use request context with timeout for all database operations
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Insert the new community into the database. The owner was resolved up
	// front, so reaching here means we have a real user to attach it to.
	if _, err := c.DB.InsertOne(ctx, newCommunity); err != nil {
		config.ErrorStatus("failed to create community", http.StatusInternalServerError, w, err)
		return
	}

	// Create a new UserCommunity object
	newUserCommunity := models.UserCommunity{
		ID:          primitive.NewObjectID().Hex(),
		CommunityID: newCommunity.ID.Hex(),
		Status:      "approved",
	}

	// Atomically ensure the user's communities array is initialized (no-op if already an array).
	// Using a conditional filter avoids overwriting concurrent modifications.
	filter := bson.M{"_id": uID}
	_, _ = c.UDB.UpdateOne(ctx, bson.M{"_id": uID, "user.communities": nil}, bson.M{"$set": bson.M{"user.communities": bson.A{}}})

	// Atomically append the new community — $addToSet ensures no duplicates.
	update := bson.M{
		"$addToSet": bson.M{"user.communities": newUserCommunity},
	}
	_, err = c.UDB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update user's communities", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message":   "Community created successfully",
		"community": newUserCommunity,
	})
}

// CommunityByCommunityAndOwnerIDHandler returns a community that contains the specified ownerID
func (c Community) CommunityByCommunityAndOwnerIDHandler(w http.ResponseWriter, r *http.Request) {
	commID := mux.Vars(r)["community_id"]
	ownerID := mux.Vars(r)["owner_id"]

	zap.S().Debugf("community_id: %v, owner_id: %v", commID, ownerID)

	cID, err := primitive.ObjectIDFromHex(commID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	dbResp, err := c.DB.FindOne(ctx, bson.M{"_id": cID, "community.ownerID": ownerID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID and ownerID", http.StatusNotFound, w, err)
		return
	}

	b, err := json.Marshal(dbResp)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// CommunitiesByOwnerIDHandler returns all communities that contain the specified ownerID
func (c Community) CommunitiesByOwnerIDHandler(w http.ResponseWriter, r *http.Request) {
	ownerID := mux.Vars(r)["owner_id"]

	zap.S().Debugf("owner_id: %v", ownerID)

	// Parse query parameters for pagination
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find communities by owner ID with pagination.
	//
	// The sort is not optional. Without it Mongo returns natural order, which
	// makes skip/limit paging undefined: pages can repeat or omit documents
	// between requests, and a newly created community can land anywhere. Newest
	// first means a community someone just made is on page 1, where they are
	// looking for it. _id breaks ties so the order is total, not just stable
	// within a timestamp.
	filter := bson.M{"community.ownerID": ownerID}
	options := options.Find().
		SetSort(bson.D{{Key: "community.createdAt", Value: -1}, {Key: "_id", Value: -1}}).
		SetSkip(int64(offset)).
		SetLimit(int64(limit))

	cursor, err := c.DB.Find(ctx, filter, options)
	if err != nil {
		config.ErrorStatus("failed to get communities by ownerID", http.StatusNotFound, w, err)
		return
	}
	defer cursor.Close(ctx)

	var communities []models.Community
	if err = cursor.All(ctx, &communities); err != nil {
		config.ErrorStatus("failed to decode communities", http.StatusInternalServerError, w, err)
		return
	}

	// Self-heal stored membersCount with a live count from the users
	// collection (see liveMemberCounts for why).
	ids := make([]string, 0, len(communities))
	for _, comm := range communities {
		ids = append(ids, comm.ID.Hex())
	}
	liveCounts := liveMemberCounts(ctx, c.UDB, ids)
	for i := range communities {
		if live, ok := liveCounts[communities[i].ID.Hex()]; ok {
			communities[i].Details.MembersCount = live
		}
	}

	b, err := json.Marshal(communities)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// CommunitiesByOwnerIDHandlerV2 returns the communities a user owns, paginated,
// with the total so a client can page through all of them.
//
// The v1 handler above returns a bare array, which carries no total. Callers had
// no way to know whether more existed, so the website set its "communities you
// own" total to the length of the page it just received. With a page size of 6
// that pinned the count at 6 and permanently disabled the next-page control: a
// user who owned more than six could not reach them, and a community they had
// just created never appeared. Hence the envelope.
//
// Pages are 1-based, matching /api/v2/user/{userId}/communities and the v1
// handler this replaces, so a caller can switch without changing its paging.
func (c Community) CommunitiesByOwnerIDHandlerV2(w http.ResponseWriter, r *http.Request) {
	ownerID := mux.Vars(r)["owner_id"]
	if strings.TrimSpace(ownerID) == "" {
		config.ErrorStatus("owner_id is required", http.StatusBadRequest, w, nil)
		return
	}

	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{"community.ownerID": ownerID}

	// Same total ordering as v1 -- see the note there for why it matters.
	findOpts := options.Find().
		SetSort(bson.D{{Key: "community.createdAt", Value: -1}, {Key: "_id", Value: -1}}).
		SetSkip(int64((page - 1) * limit)).
		SetLimit(int64(limit))

	cursor, err := c.DB.Find(ctx, filter, findOpts)
	if err != nil {
		config.ErrorStatus("failed to get communities by ownerID", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	communities := []models.Community{}
	if err = cursor.All(ctx, &communities); err != nil {
		config.ErrorStatus("failed to decode communities", http.StatusInternalServerError, w, err)
		return
	}

	// CountDocuments excludes pending-deletion communities, and so does Find,
	// so the total and the page agree about what exists.
	totalCount, err := c.DB.CountDocuments(ctx, filter)
	if err != nil {
		config.ErrorStatus("failed to count communities by ownerID", http.StatusInternalServerError, w, err)
		return
	}

	// Self-heal stored membersCount with a live count from the users
	// collection (see liveMemberCounts for why).
	ids := make([]string, 0, len(communities))
	for _, comm := range communities {
		ids = append(ids, comm.ID.Hex())
	}
	liveCounts := liveMemberCounts(ctx, c.UDB, ids)
	for i := range communities {
		if live, ok := liveCounts[communities[i].ID.Hex()]; ok {
			communities[i].Details.MembersCount = live
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"data":       communities,
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

// memberStatusFilter reads the optional ?status= on the members endpoints. The
// members list has always meant approved members and still does by default;
// naming a status lists the people in that state instead, which is how the
// Members screen shows who is waiting on a join request without needing a
// second endpoint.
//
// An unknown value falls back to approved rather than returning an empty list,
// so a typo in a client cannot make a community look deserted.
func memberStatusFilter(r *http.Request) string {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status"))) {
	case models.CommunityMemberStatusPending:
		return models.CommunityMemberStatusPending
	case models.CommunityMemberStatusDeclined:
		return models.CommunityMemberStatusDeclined
	case models.CommunityMemberStatusBanned:
		return models.CommunityMemberStatusBanned
	default:
		return models.CommunityMemberStatusApproved
	}
}

// CommunityMembersHandler returns all members of a community
// Deprecated: Use FetchCommunityMembersHandlerV2 instead
func (c Community) CommunityMembersHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse query parameters for pagination
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find all users that belong to the community with pagination
	memberStatus := memberStatusFilter(r)
	andClauses := []bson.M{
		{"user.communities": bson.M{"$exists": true}},
		{"user.communities": bson.M{"$ne": nil}},
		{"user.communities": bson.M{
			"$elemMatch": bson.M{
				"communityId": communityID,
				"status":      memberStatus,
			},
		}},
	}

	// Optional: exclude users already in a given department, and report who is
	// waiting on a join request to it so the picker can say so.
	departmentRequests := map[string]string{}
	if excludeDeptID := r.URL.Query().Get("exclude_dept_id"); excludeDeptID != "" {
		membership := getDepartmentMembership(ctx, c.DB, communityID, excludeDeptID)
		departmentRequests = membership.Requests
		if len(membership.ApprovedIDs) > 0 {
			andClauses = append(andClauses, bson.M{
				"_id": bson.M{"$nin": membership.ApprovedIDs},
			})
		}
	}

	filter := bson.M{"$and": andClauses}

	// Count the total number of users
	totalUsers, err := c.UDB.CountDocuments(ctx, filter)
	if err != nil {
		return
	}

	// Fetch only the first 10 users' details
	options := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit))
	cursor, err := c.UDB.Find(ctx, filter, options)
	if err != nil {
		config.ErrorStatus("failed to get users by community ID", http.StatusInternalServerError, w, err)
		return
	}

	defer cursor.Close(ctx)

	var users []models.User
	if err = cursor.All(ctx, &users); err != nil {
		config.ErrorStatus("failed to decode users", http.StatusInternalServerError, w, err)
		return
	}
	var members []models.User
	onlineCount := 0

	for _, user := range users {
		members = append(members, user)
		if user.Details.IsOnline {
			onlineCount++
		}
	}

	response := map[string]interface{}{
		"members":     members,
		"onlineCount": onlineCount,
		"totalUsers":  totalUsers,
		"page":        page,
		"limit":       limit,
		// Who among these has a join request outstanding on the department the
		// caller asked to exclude, keyed by user id: "pending" or "denied".
		// Empty unless exclude_dept_id was given.
		"departmentRequests": departmentRequests,
	}

	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// GetEventsByCommunityIDHandler returns all events of a community
func (c Community) GetEventsByCommunityIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse query parameters for pagination
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	comm, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Extract the events from the community
	events := comm.Details.Events

	// Apply pagination to the events
	start := offset
	end := offset + limit
	if start > len(events) {
		start = len(events)
	}
	if end > len(events) {
		end = len(events)
	}
	paginatedEvents := events[start:end]

	// Marshal the paginated events to JSON
	b, err := json.Marshal(paginatedEvents)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// AddEventToCommunityHandler adds an event to a community
func (c Community) AddEventToCommunityHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse the request body to get the event details
	var event models.Event
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Generate a new _id for the event
	event.ID = primitive.NewObjectID()

	// Set the createdAt and updatedAt fields to the current time
	now := primitive.NewDateTimeFromTime(time.Now())
	event.CreatedAt = now
	event.UpdatedAt = now

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Initialize the events slice if it is null
	if community.Details.Events == nil {
		community.Details.Events = []models.Event{}
	}

	// Update the community to add the new event
	filter := bson.M{"_id": cID}
	update := bson.M{"$push": bson.M{"community.events": event}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to add event to community", http.StatusInternalServerError, w, err)
		return
	}

	// Return the created event with its ID
	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "event.created", "event", actorID, resolveActorName(c.UDB, actorID), event.ID.Hex(), event.Title, nil)

	response := map[string]interface{}{
		"message": "Event added successfully",
		"event":   event,
	}
	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// GetEventByIDHandler returns an event by ID
func (c Community) GetEventByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	eventID := mux.Vars(r)["eventId"]

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Convert the event ID to a primitive.ObjectID
	eID, err := primitive.ObjectIDFromHex(eventID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	comm, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Find the event by ID within the community
	var event *models.Event
	for _, evt := range comm.Details.Events {
		if evt.ID == eID {
			event = &evt
			break
		}
	}

	if event == nil {
		config.ErrorStatus("event not found", http.StatusNotFound, w, nil)
		return
	}

	// Marshal the event to JSON
	b, err := json.Marshal(event)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// UpdateEventByIDHandler updates an event by ID
func (c Community) UpdateEventByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	eventID := mux.Vars(r)["eventId"]

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Convert the event ID to a primitive.ObjectID
	eID, err := primitive.ObjectIDFromHex(eventID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Parse the request body to get the updated event details
	var updatedEvent map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&updatedEvent); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Set the updatedAt field to the current time
	updatedEvent["updatedAt"] = primitive.NewDateTimeFromTime(time.Now())

	// Create the update document dynamically
	update := bson.M{}
	for key, value := range updatedEvent {
		update["community.events.$."+key] = value
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Update the event in the community
	filter := bson.M{"_id": cID, "community.events._id": eID}
	err = c.DB.UpdateOne(ctx, filter, bson.M{"$set": update})
	if err != nil {
		config.ErrorStatus("failed to update event in community", http.StatusInternalServerError, w, err)
		return
	}

	// Fetch the updated event to return it
	comm, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		// Update succeeded but couldn't fetch - still return success with message only
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "Event updated successfully"}`))
		return
	}

	// Find the updated event by ID
	var returnEvent *models.Event
	for _, evt := range comm.Details.Events {
		if evt.ID == eID {
			returnEvent = &evt
			break
		}
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "event.updated", "event", actorID, resolveActorName(c.UDB, actorID), eventID, "", nil)

	// Return the updated event
	response := map[string]interface{}{
		"message": "Event updated successfully",
		"event":   returnEvent,
	}
	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// DeleteEventByIDHandler deletes an event by ID
func (c Community) DeleteEventByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	eventID := mux.Vars(r)["eventId"]

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Convert the event ID to a primitive.ObjectID
	eID, err := primitive.ObjectIDFromHex(eventID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Update the community to pull the event by ID
	filter := bson.M{"_id": cID}
	update := bson.M{"$pull": bson.M{"community.events": bson.M{"_id": eID}}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to delete event from community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "event.deleted", "event", actorID, resolveActorName(c.UDB, actorID), eventID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Event deleted successfully"}`))
}

// UpdateCommunityFieldHandler updates a field in a community
func (c Community) UpdateCommunityFieldHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["community_id"]

	var req map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}

	objID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid communityId", http.StatusBadRequest, w, err)
		return
	}

	// Fields the server owns are never written through this catch-all. See
	// serverOwnedCommunityFields for what that closed.
	if err := rejectServerOwnedCommunityFields(req); err != nil {
		config.ErrorStatus(err.Error(), http.StatusForbidden, w, err)
		return
	}

	// "Allow civilians to delete their own records" decides what players may
	// do to their own characters, so unlike most keys on this catch-all it is
	// gated: owner, administrator, or "manage community settings" (the same
	// people who see General Settings).
	if gated, vErr := validateAllowCivilianRecordDeletionPatch(req); vErr != nil {
		config.ErrorStatus(vErr.Error(), http.StatusBadRequest, w, nil)
		return
	} else if gated {
		actx, acancel := api.WithQueryTimeout(r.Context())
		current, findErr := c.DB.FindOne(actx, bson.M{"_id": objID})
		acancel()
		if findErr != nil || current == nil {
			config.InfoStatus("community not found", http.StatusNotFound, w, findErr)
			return
		}
		if !authorizeCommunityAction(w, r, current, "manage community settings") {
			return
		}
	}

	// A delisted community cannot be flipped public until the delisting ends.
	if _, setsVisibility := req["visibility"]; setsVisibility {
		vctx, vcancel := api.WithQueryTimeout(r.Context())
		current, findErr := c.DB.FindOne(vctx, bson.M{"_id": objID})
		vcancel()
		if findErr == nil {
			if err := delistedVisibilityError(req, current, time.Now()); err != nil {
				config.ErrorStatus(err.Error(), http.StatusConflict, w, err)
				return
			}
		}
	}

	// Validate and fix creation limit fields if they're empty (should only be int values)
	creationLimitFields := []string{"civilianCreationLimit", "vehicleCreationLimit", "firearmCreationLimit"}
	for _, field := range creationLimitFields {
		if val, exists := req[field]; exists {
			// Check if it's nil first (to avoid panic on type assertion)
			if val == nil {
				// If nil, default to 1
				req[field] = 1
				zap.S().Debugf("%s was nil, defaulting to 1", field)
			} else if strVal, ok := val.(string); ok && strVal == "" {
				// Check if it's an empty string
				req[field] = 1
				zap.S().Debugf("%s was empty string, defaulting to 1", field)
			}
		}
	}

	// Same hardening as UpdateDepartmentDetailsHandler: when the payload
	// includes an `economy` sub-object, validate it strictly so a malformed
	// numeric (e.g. afkPromptIntervalSeconds=3e22-style overflow on the
	// community-level fields) can never land on the document and break every
	// subsequent BSON decode of that community. Other top-level community
	// fields still flow through the existing pass-through code — this endpoint
	// is a catch-all used by many surfaces and we don't want to lock those
	// down piecemeal here.
	if econRaw, exists := req["economy"]; exists {
		cleaned, vErr := validateCommunityEconomyPatch(econRaw)
		if vErr != nil {
			config.ErrorStatus(vErr.Error(), http.StatusBadRequest, w, nil)
			return
		}
		req["economy"] = cleaned
	}

	// Court processing gets the same strict treatment as economy. It is a small
	// object, but respondDays is read by a cron job and autoFileUnanswered
	// decides whether that job touches this community at all — a value stored
	// in a shape the decoder cannot read would break both.
	if courtRaw, exists := req["courtProcessing"]; exists {
		cleaned, vErr := validateCommunityCourtProcessingPatch(courtRaw)
		if vErr != nil {
			config.ErrorStatus(vErr.Error(), http.StatusBadRequest, w, nil)
			return
		}
		req["courtProcessing"] = cleaned
	}

	// Owner-authored onboarding content gets the same treatment. A member who has
	// just requested to join is sent to the community's own Discord, so an invite
	// stored in a shape Discord will not resolve is a dead end for every new
	// member rather than a cosmetic problem.
	if inviteRaw, exists := req["discordInviteUrl"]; exists {
		invite, vErr := normalizeDiscordInvitePatch(inviteRaw)
		if vErr != nil {
			config.ErrorStatus(vErr.Error(), http.StatusBadRequest, w, nil)
			return
		}
		req["discordInviteUrl"] = invite
	}
	if stepsRaw, exists := req["onboardingSteps"]; exists {
		steps, vErr := normalizeOnboardingStepsPatch(stepsRaw)
		if vErr != nil {
			config.ErrorStatus(vErr.Error(), http.StatusBadRequest, w, nil)
			return
		}
		req["onboardingSteps"] = steps
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Prefix the keys with "community." to update nested fields
	update := bson.M{}
	for key, value := range req {
		update["community."+key] = value
	}

	err = c.DB.UpdateOne(ctx, bson.M{"_id": objID}, bson.M{"$set": update})
	if err != nil {
		config.ErrorStatus("failed to update community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log — record which fields were changed
	changedFields := make([]string, 0, len(req))
	for key := range req {
		changedFields = append(changedFields, key)
	}
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, objID, "settings.updated", "settings", actorID, resolveActorName(c.UDB, actorID), "", "", map[string]interface{}{"fields": changedFields})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "community updated successfully"}`))
}

// GetRolesByCommunityIDHandler fetches all roles for a given community ID
func (c Community) GetRolesByCommunityIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	var community *models.Community
	community, err = c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Backfill any missing default permissions on existing roles
	roles := backfillPermissions(community.Details.Roles)

	// Marshal the roles to JSON
	b, err := json.Marshal(roles)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// AddRoleToCommunityHandler adds a role to a community
func (c Community) AddRoleToCommunityHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse the request body to get the role details
	var role models.Role
	if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Generate a new _id for the role
	role.ID = primitive.NewObjectID()

	// Initialize the Members field as an empty array
	role.Members = []string{}

	// Every role starts with the full permission list, disabled. Built from
	// defaultPermissionDefs so a new permission cannot be added there and
	// silently miss new roles: this list had already drifted, and was missing
	// manage ranks, view audit logs and manage community events.
	DefaultPermissions := make([]models.Permission, 0, len(defaultPermissionDefs))
	for _, def := range defaultPermissionDefs {
		DefaultPermissions = append(DefaultPermissions, models.Permission{
			ID:          primitive.NewObjectID(),
			Name:        def.Name,
			Description: def.Description,
			Enabled:     false,
		})
	}

	// Add default permissions to the role
	role.Permissions = append(role.Permissions, DefaultPermissions...)

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// Update the community to add the new role
	filter := bson.M{"_id": cID}
	update := bson.M{"$push": bson.M{"community.roles": role}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to add role to community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.created", "role", actorID, resolveActorName(c.UDB, actorID), role.ID.Hex(), role.Name, nil)

	response := map[string]interface{}{
		"message": "Role added successfully",
		"role_id": role.ID.Hex(),
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(response)
}

// UpdateRoleMembersHandler updates the members of a role in a community
func (c Community) UpdateRoleMembersHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Parse the request body to get the new member IDs
	var memberIDs []string
	if err := json.NewDecoder(r.Body).Decode(&memberIDs); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Append new member IDs to the array
	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// The Head Admin role is owner-only by design; its membership changes only
	// via ownership transfer. Reject attempts to add members to it. The web and
	// mobile clients already hide the add-member control for this role, so this
	// is the server-side backstop (legacy communities predate the client lock).
	for _, role := range community.Details.Roles {
		if role.ID == rID && models.IsHeadAdminRole(role) {
			config.ErrorStatus("cannot add members to the Head Admin role; change it via ownership transfer", http.StatusForbidden, w, nil)
			return
		}
	}

	filter := bson.M{"_id": cID, "community.roles._id": rID}
	update := bson.M{
		"$addToSet": bson.M{
			"community.roles.$.members": bson.M{
				"$each": memberIDs,
			},
		},
	}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update role members", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.member_added", "role", actorID, resolveActorName(c.UDB, actorID), roleID, "", map[string]interface{}{"memberIds": memberIDs})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Role members updated successfully"}`))
}

// UpdateRoleNameHandler updates the name of a role in a community
func (c Community) UpdateRoleNameHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Parse the request body to get the new name
	var requestBody struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// Update the role name in the community
	filter := bson.M{"_id": cID, "community.roles._id": rID}
	update := bson.M{"$set": bson.M{"community.roles.$.name": requestBody.Name}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update role name", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.renamed", "role", actorID, resolveActorName(c.UDB, actorID), roleID, requestBody.Name, nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Role name updated successfully"}`))
}

// DeleteRoleByIDHandler deletes a role by communityId and roleId
func (c Community) DeleteRoleByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// Deleting the role the owner holds admin through would orphan the
	// community. See owner_admin_guard.go.
	if stripsOwnerAdmin(community, rolesWithout(community.Details.Roles, rID)) {
		writeOwnerMustKeepAdmin(w, cID)
		return
	}

	// Update the community to pull the role by ID
	filter := bson.M{"_id": cID}
	update := bson.M{"$pull": bson.M{"community.roles": bson.M{"_id": rID}}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to delete role from community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.deleted", "role", actorID, resolveActorName(c.UDB, actorID), roleID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Role deleted successfully"}`))
}

// ReorderRolesHandler reorders the roles array in a community document.
// PUT /api/v1/community/{communityId}/roles/reorder
func (c Community) ReorderRolesHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse request body
	var requestBody struct {
		RoleIDs []string `json:"roleIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if len(requestBody.RoleIDs) == 0 {
		config.ErrorStatus("roleIds array is required and cannot be empty", http.StatusBadRequest, w, fmt.Errorf("empty roleIds"))
		return
	}

	// Convert community ID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}

	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	existingRoles := community.Details.Roles

	// Validate: request IDs must exactly match existing role IDs
	if len(requestBody.RoleIDs) != len(existingRoles) {
		config.ErrorStatus("roleIds count does not match existing roles count", http.StatusBadRequest, w, fmt.Errorf("expected %d, got %d", len(existingRoles), len(requestBody.RoleIDs)))
		return
	}

	// Build map of existing roles by hex ID
	roleMap := make(map[string]models.Role, len(existingRoles))
	for _, role := range existingRoles {
		roleMap[role.ID.Hex()] = role
	}

	// Verify all IDs exist and no duplicates
	seen := make(map[string]bool, len(requestBody.RoleIDs))
	for _, id := range requestBody.RoleIDs {
		if _, exists := roleMap[id]; !exists {
			config.ErrorStatus(fmt.Sprintf("role ID %s not found in community", id), http.StatusBadRequest, w, fmt.Errorf("unknown role ID"))
			return
		}
		if seen[id] {
			config.ErrorStatus(fmt.Sprintf("duplicate role ID %s", id), http.StatusBadRequest, w, fmt.Errorf("duplicate role ID"))
			return
		}
		seen[id] = true
	}

	// Build reordered roles slice
	reordered := make([]models.Role, 0, len(requestBody.RoleIDs))
	for _, id := range requestBody.RoleIDs {
		reordered = append(reordered, roleMap[id])
	}

	// Pin Head Admin to position 0
	for i, role := range reordered {
		isHeadAdmin := false
		for _, perm := range role.Permissions {
			if perm.Name == "administrator" && strings.EqualFold(perm.Description, "head admin") && perm.Enabled {
				isHeadAdmin = true
				break
			}
		}
		if isHeadAdmin && i > 0 {
			headAdmin := reordered[i]
			reordered = append(reordered[:i], reordered[i+1:]...)
			reordered = append([]models.Role{headAdmin}, reordered...)
			break
		}
	}

	// Save reordered roles
	filter := bson.M{"_id": cID}
	update := bson.M{"$set": bson.M{"community.roles": reordered}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to reorder roles", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.reordered", "role", actorID, resolveActorName(c.UDB, actorID), "", "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Roles reordered successfully"}`))
}

// UpdateRolePermissionsHandler updates the permissions of a role in a community
func (c Community) UpdateRolePermissionsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Parse the request body to get the new permissions
	var requestBody struct {
		Permissions []models.Permission `json:"permissions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// Disabling administrator on the role the owner holds it through would
	// orphan the community. See owner_admin_guard.go.
	after := rolesWith(community.Details.Roles, rID, func(role *models.Role) {
		role.Permissions = requestBody.Permissions
	})
	if stripsOwnerAdmin(community, after) {
		writeOwnerMustKeepAdmin(w, cID)
		return
	}

	// Update the role permissions in the community
	filter := bson.M{"_id": cID, "community.roles._id": rID}
	update := bson.M{"$set": bson.M{"community.roles.$.permissions": requestBody.Permissions}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update role permissions", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.permissions_updated", "role", actorID, resolveActorName(c.UDB, actorID), roleID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Role permissions updated successfully"}`))
}

// CommunitySoftDeleteGraceDays is how long a community stays in the pending-deletion
// state before the scheduler hard-deletes it. Owners cannot self-restore; staff
// handle restores through the admin console.
const CommunitySoftDeleteGraceDays = 30

// writePendingDeletionGone writes a 410 Gone response describing a community
// that is pending deletion. Customer-facing clients render a route-block page
// from this payload.
func writePendingDeletionGone(w http.ResponseWriter, comm *models.Community) {
	payload := map[string]interface{}{
		"error":   "pending_deletion",
		"message": "This community is pending deletion. Contact support to restore access.",
	}
	if comm != nil {
		if comm.Details.ScheduledDeletionAt != nil {
			payload["scheduledDeletionAt"] = comm.Details.ScheduledDeletionAt.Time().UTC().Format(time.RFC3339)
		}
		if comm.Details.Name != "" {
			payload["communityName"] = comm.Details.Name
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(payload)
}

// DeleteCommunityByIDHandler marks a community as pending deletion. The community
// becomes hidden from all customer-facing surfaces (404/410 on direct links) and
// is hard-deleted by the scheduler once ScheduledDeletionAt elapses.
func (c Community) DeleteCommunityByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["community_id"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	existing, err := c.DB.FindOneIncludingPending(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to load community", http.StatusNotFound, w, err)
		return
	}
	if existing.Details.PendingDeletionAt != nil {
		config.ErrorStatus("community is already pending deletion", http.StatusBadRequest, w,
			fmt.Errorf("community %s already has pendingDeletionAt set", communityID))
		return
	}

	now := time.Now().UTC()
	scheduled := now.Add(CommunitySoftDeleteGraceDays * 24 * time.Hour)
	pendingAt := primitive.NewDateTimeFromTime(now)
	scheduledAt := primitive.NewDateTimeFromTime(scheduled)

	actorID := resolveActorFromRequest(r)
	update := bson.M{
		"$set": bson.M{
			"community.pendingDeletionAt":   pendingAt,
			"community.scheduledDeletionAt": scheduledAt,
			"community.deletionRequestedBy": actorID,
			"community.updatedAt":           pendingAt,
		},
	}
	if err := c.DB.UpdateOne(ctx, bson.M{"_id": cID}, update); err != nil {
		config.ErrorStatus("failed to mark community pending deletion", http.StatusInternalServerError, w, err)
		return
	}

	logAudit(c.ALDB, cID, "community.pending_deletion_scheduled", "community", actorID,
		resolveActorName(c.UDB, actorID), communityID, "", map[string]interface{}{
			"scheduledDeletionAt": scheduled.Format(time.RFC3339),
		})

	// A deleted community has nothing left to advertise, so its live server
	// promotions come down with it. Best effort: never blocks the deletion.
	c.removeLiveRpPromotions(ctx, existing, "system", rpPromoRemovedForDeletion)

	resp := map[string]interface{}{
		"message":             "Community scheduled for deletion",
		"scheduledDeletionAt": scheduled.Format(time.RFC3339),
		"graceDays":           CommunitySoftDeleteGraceDays,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// RestoreCommunityPendingDeletionHandler clears the soft-delete fields on a
// community. Staff-only — restores are not exposed to community owners.
func (c Community) RestoreCommunityPendingDeletionHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		CurrentUser map[string]interface{} `json:"currentUser"`
	}
	_ = json.Unmarshal(body, &payload)
	if !hasAdminOrOwnerRole(payload.CurrentUser) {
		config.ErrorStatus("admin or owner role required", http.StatusForbidden, w,
			fmt.Errorf("caller missing admin/owner role"))
		return
	}

	communityID := mux.Vars(r)["community_id"]
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	existing, err := c.DB.FindOneIncludingPending(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to load community", http.StatusNotFound, w, err)
		return
	}
	if existing.Details.PendingDeletionAt == nil {
		config.ErrorStatus("community is not pending deletion", http.StatusBadRequest, w,
			fmt.Errorf("community %s has no pendingDeletionAt", communityID))
		return
	}

	now := primitive.NewDateTimeFromTime(time.Now().UTC())
	update := bson.M{
		"$unset": bson.M{
			"community.pendingDeletionAt":         "",
			"community.scheduledDeletionAt":       "",
			"community.pendingDeletionNotifiedAt": "",
			"community.deletionRequestedBy":       "",
		},
		"$set": bson.M{
			"community.updatedAt": now,
		},
	}
	if err := c.DB.UpdateOne(ctx, bson.M{"_id": cID}, update); err != nil {
		config.ErrorStatus("failed to restore community", http.StatusInternalServerError, w, err)
		return
	}

	adminEmail, _ := payload.CurrentUser["email"].(string)
	logAudit(c.ALDB, cID, "community.pending_deletion_restored", "community", adminEmail,
		adminEmail, communityID, "", nil)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "Community restored"})
}

// ForceDeleteCommunityHandler hard-deletes a community immediately, bypassing
// the 30-day soft-delete grace period. Staff-only — used when the owner has
// explicitly asked support to purge their community now (e.g., free-tier user
// who wants to start fresh and doesn't want to wait the 30 days).
//
// Runs the same cascade the scheduler runs at end-of-grace: removes the
// community doc, pulls user.communities refs, and wipes child collections.
// Requires a typed confirmation in the request body matching the community
// name so a fat-finger on the admin console can't accidentally nuke the
// wrong community.
func (c Community) ForceDeleteCommunityHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		CurrentUser  map[string]interface{} `json:"currentUser"`
		Confirmation string                 `json:"confirmation"`
	}
	_ = json.Unmarshal(body, &payload)
	if !hasAdminOrOwnerRole(payload.CurrentUser) {
		config.ErrorStatus("admin or owner role required", http.StatusForbidden, w,
			fmt.Errorf("caller missing admin/owner role"))
		return
	}

	communityID := mux.Vars(r)["community_id"]
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	existing, err := c.DB.FindOneIncludingPending(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to load community", http.StatusNotFound, w, err)
		return
	}
	if strings.TrimSpace(payload.Confirmation) != existing.Details.Name {
		config.ErrorStatus("confirmation does not match community name", http.StatusBadRequest, w,
			fmt.Errorf("expected %q, got %q", existing.Details.Name, payload.Confirmation))
		return
	}

	adminEmail, _ := payload.CurrentUser["email"].(string)
	// Audit BEFORE the destructive call so the trail survives even if the
	// cascade is partial. Snapshot enough of the doc to identify it later.
	logAudit(c.ALDB, cID, "community.force_deleted", "community", adminEmail, adminEmail, communityID, "",
		map[string]interface{}{
			"communityName":       existing.Details.Name,
			"ownerID":             existing.Details.OwnerID,
			"wasPendingDeletion":  existing.Details.PendingDeletionAt != nil,
			"scheduledDeletionAt": existing.Details.ScheduledDeletionAt,
		})

	scheduler.HardDeleteCommunityWithCascade(ctx, c.DB, c.UDB, c.DBHelper, communityID, cID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"message":       "Community force-deleted",
		"communityId":   communityID,
		"communityName": existing.Details.Name,
	})
}

// TestCronAlertHandler is an admin-only smoke test for the Discord cron-alert
// webhook. Synthesizes an error and sends it through the same SendCronAlert
// path the scheduler uses, so staff can confirm the channel is wired without
// having to wait for a real cron failure. Bypasses dedup by stamping the
// current timestamp into the error message.
func (c Community) TestCronAlertHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		CurrentUser map[string]interface{} `json:"currentUser"`
	}
	_ = json.Unmarshal(body, &payload)
	if !hasAdminOrOwnerRole(payload.CurrentUser) {
		config.ErrorStatus("admin or owner role required", http.StatusForbidden, w,
			fmt.Errorf("caller missing admin/owner role"))
		return
	}

	if os.Getenv("DISCORD_CRON_ERROR_WEBHOOK_URL") == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":      false,
			"message": "DISCORD_CRON_ERROR_WEBHOOK_URL is not set on this dyno. Configure it in Heroku config vars and try again.",
		})
		return
	}

	caller, _ := payload.CurrentUser["email"].(string)
	syntheticErr := fmt.Errorf("test alert from /admin/test-cron-alert at %s (triggered by %s)",
		time.Now().UTC().Format(time.RFC3339), caller)
	scheduler.SendCronAlert(os.Getenv("DYNO"), "testCronAlert", syntheticErr, map[string]string{
		"phase":   "manual_smoke_test",
		"trigger": caller,
	})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      true,
		"message": "Synthetic cron alert dispatched. Check the Discord channel — it should arrive within a few seconds.",
	})
}

// hasAdminOrOwnerRole reports whether the caller's currentUser payload contains
// an admin or owner role. Mirrors the existing checkAdminOrOwnerPermissions
// pattern used elsewhere in the admin handlers.
func hasAdminOrOwnerRole(currentUser map[string]interface{}) bool {
	if currentUser == nil {
		return false
	}
	check := func(s string) bool { return s == "admin" || s == "owner" }
	if role, ok := currentUser["role"].(string); ok && check(role) {
		return true
	}
	roles, ok := currentUser["roles"].([]interface{})
	if !ok {
		return false
	}
	for _, r := range roles {
		if s, ok := r.(string); ok && check(s) {
			return true
		}
	}
	return false
}

// GetBannedUsersHandler returns all banned users of a community
// Deprecated: Use FetchBannedUsersHandlerV2 instead
func (c Community) GetBannedUsersHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Get the list of banned user IDs
	banList := community.Details.BanList

	// Convert banList to a slice of primitive.ObjectID
	var objectIDs []primitive.ObjectID
	for _, id := range banList {
		objID, err := primitive.ObjectIDFromHex(id)
		if err != nil {
			config.ErrorStatus("failed to convert banList ID to ObjectID", http.StatusInternalServerError, w, err)
			return
		}
		objectIDs = append(objectIDs, objID)
	}

	if len(objectIDs) == 0 {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]"))
		return
	}

	// Find the banned users
	userFilter := bson.M{"_id": bson.M{"$in": objectIDs}}
	cursor, err := c.UDB.Find(context.Background(), userFilter)
	if err != nil {
		config.ErrorStatus("failed to get banned users", http.StatusInternalServerError, w, err)
		return
	}

	defer cursor.Close(context.Background())

	var bannedUsers []models.User
	if err = cursor.All(context.Background(), &bannedUsers); err != nil {
		config.ErrorStatus("failed to decode users", http.StatusInternalServerError, w, err)
		return
	}

	// If no banned users are found, return an empty array
	if bannedUsers == nil {
		bannedUsers = []models.User{}
	}

	// Marshal the banned users to JSON
	b, err := json.Marshal(bannedUsers)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// UnbanUserFromCommunityHandler unbans a user from a community
func (u User) UnbanUserFromCommunityHandler(w http.ResponseWriter, r *http.Request) {
	userID := mux.Vars(r)["userId"]

	// Parse the request body to get the community ID
	var requestBody struct {
		CommunityID string `json:"communityId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Convert the user ID and community ID to primitive.ObjectID
	uID, err := primitive.ObjectIDFromHex(userID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	cID, err := primitive.ObjectIDFromHex(requestBody.CommunityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Lifting a ban is an administrative act on that community, same as applying
	// one, and this had no check either.
	unbanCtx, unbanCancel := api.WithQueryTimeout(r.Context())
	defer unbanCancel()
	community, err := u.CDB.FindOne(unbanCtx, bson.M{"_id": cID})
	if err != nil || community == nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage bans") {
		return
	}

	// Delete the matching community object from the user's array of communities
	userFilter := bson.M{"_id": uID}
	userUpdate := bson.M{"$pull": bson.M{"user.communities": bson.M{"communityId": requestBody.CommunityID}}}
	_, err = u.DB.UpdateOne(context.Background(), userFilter, userUpdate)
	if err != nil {
		config.ErrorStatus("failed to remove community from user's communities", http.StatusInternalServerError, w, err)
		return
	}

	// Remove the user ID from the community's banList
	communityFilter := bson.M{"_id": cID}
	communityUpdate := bson.M{"$pull": bson.M{"community.banList": userID}}
	err = u.CDB.UpdateOne(context.Background(), communityFilter, communityUpdate)
	if err != nil {
		config.ErrorStatus("failed to remove user from community ban list", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(u.ALDB, cID, "member.unbanned", "member", actorID, resolveActorName(u.DB, actorID), userID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "User unbanned from community successfully"}`))
}

// addInviteCodeRequest is the body of a create-invite-code request.
//
// createdBy and userId are accepted and ignored: the creator is the
// authenticated actor, not whoever the body names. Released mobile builds and
// the website still send them, so they must not be an error. remainingUses and
// createdAt are likewise ignored; the server derives both.
type addInviteCodeRequest struct {
	Code      string     `json:"code"`
	ExpiresAt *time.Time `json:"expiresAt"`
	MaxUses   int        `json:"maxUses"`
}

// AddInviteCodeHandler adds a new invite code to the community's inviteCodes array
func (c Community) AddInviteCodeHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Only someone who can manage members may mint a code, so the community and
	// the caller's standing in it are settled before anything is written.
	community, communityObjID := c.loadCommunityForInviteCode(w, r, communityID)
	if community == nil {
		return
	}
	actorID, ok := authorizeInviteCodeAction(w, r, community)
	if !ok {
		return
	}

	var inviteCode addInviteCodeRequest
	if err := json.NewDecoder(r.Body).Decode(&inviteCode); err != nil {
		config.ErrorStatus("Invalid request body", http.StatusBadRequest, w, err)
		return
	}

	// Check if the invite code already exists
	existingCode, err := c.IDB.FindOne(context.Background(), bson.M{"code": inviteCode.Code})
	if err != nil && err != mongo.ErrNoDocuments {
		config.ErrorStatus("Failed to check for existing invite code", http.StatusInternalServerError, w, err)
		return
	}
	if existingCode != nil {
		config.ErrorStatus("Invite code already exists", http.StatusConflict, w, nil)
		return
	}

	// Convert ExpiresAt from *time.Time to *primitive.DateTime if provided (no conversion needed since struct matches)
	var expiresAt *time.Time
	if inviteCode.ExpiresAt != nil {
		expiresAt = inviteCode.ExpiresAt // No conversion needed if JSON provides *time.Time
	}

	inviteCodeObj := primitive.NewObjectID() // Generate a new ObjectID for the invite code
	inviteCodeID := inviteCodeObj.Hex()      // Convert ObjectID to string for storage

	// Create the invite code document
	// Handle infinite use case (maxUses = 0) by setting RemainingUses to -1
	remainingUses := inviteCode.MaxUses
	if inviteCode.MaxUses == 0 {
		remainingUses = -1 // Sentinel value for infinite uses
	}
	inviteCodeDoc := models.InviteCode{
		ID:            inviteCodeObj,
		Code:          inviteCode.Code,
		CommunityID:   communityID, // Store as string
		ExpiresAt:     expiresAt,
		MaxUses:       inviteCode.MaxUses,
		RemainingUses: remainingUses,
		CreatedBy:     actorID,
		CreatedAt:     time.Now(),
	}

	// Insert into inviteCodes collection
	if _, err := c.IDB.InsertOne(context.Background(), inviteCodeDoc); err != nil {
		config.ErrorStatus("Failed to save invite code", http.StatusInternalServerError, w, err)
		return
	}

	if err := c.DB.UpdateOne(
		context.Background(),
		bson.M{"_id": communityObjID},
		bson.M{"$push": bson.M{"community.inviteCodeIds": inviteCodeID}},
	); err != nil {
		config.ErrorStatus("Failed to update community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	logAudit(c.ALDB, communityObjID, "invite.created", "invite", actorID, resolveActorName(c.UDB, actorID), inviteCodeID, inviteCodeDoc.Code, nil)

	// Respond with minimal data for security
	response := map[string]string{
		"code":        inviteCodeDoc.Code,
		"communityId": inviteCodeDoc.CommunityID,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetInviteCodeHandler validates an invite code and returns community details
func (c Community) GetInviteCodeHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	inviteCode := vars["invite_code"]

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Query the inviteCodes collection
	// var invite models.InviteCode
	invite, err := c.IDB.FindOne(ctx, bson.M{"code": inviteCode})
	if err != nil {
		// A mistyped or revoked code is an everyday outcome, not a fault.
		config.InfoStatus("Invite code not found", http.StatusNotFound, w, err)
		return
	}

	// A preview has to agree with what joining will actually do, so both the
	// expiry and the remaining uses are judged by the same rules the join query
	// applies (see inviteCodeHasUsesLeft for the two generations of counter).
	currentTime := time.Now()
	if inviteCodeExpired(invite, currentTime) {
		config.InfoStatus("Invite code has expired", http.StatusBadRequest, w, nil)
		return
	}
	if !inviteCodeHasUsesLeft(invite) {
		config.InfoStatus("Invite code has no remaining uses", http.StatusBadRequest, w, nil)
		return
	}

	// Fetch community details
	communityObjID, err := primitive.ObjectIDFromHex(invite.CommunityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}
	// Look up including pending so we can return a clear 410 (rather than a
	// generic 404) when the community is mid-soft-delete. The website surfaces
	// this to the user as "this community is pending deletion".
	community, err := c.DB.FindOneIncludingPending(ctx, bson.M{"_id": communityObjID})
	if err != nil {
		config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		return
	}
	if community.Details.PendingDeletionAt != nil {
		writePendingDeletionGone(w, community)
		return
	}

	// What the invite page needs to introduce the community and to say, on its
	// own, whether the link is still good.
	response := map[string]interface{}{
		"communityName": community.Details.Name,
		"remainingUses": inviteCodeRemainingUses(invite),
		"expiresAt":     invite.ExpiresAt,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// joinCommunityRequest is the body of a join request.
//
// UserID is accepted for compatibility but is never the deciding answer to who
// is joining: a request only joins the account it can prove it is. It is read
// solely on the server-to-server path, where the website backend fills it in
// from the logged-in session and signs the request with the shared secret.
type joinCommunityRequest struct {
	InviteCode string `json:"inviteCode"`
	UserID     string `json:"userId"`
}

// resolveJoinActor returns the account a join request may join.
//
// A code is redeemed for yourself, so the id has to come from something the
// caller cannot choose: the bearer token the middleware verified (the mobile
// app), or, failing that, the id supplied by a caller that also presents the
// server-to-server secret. Only the website backend holds that secret and it
// takes the id from the logged-in session, so a browser cannot name someone
// else. Without either, there is nobody to join.
func resolveJoinActor(r *http.Request, bodyUserID string) string {
	if id := api.GetAuthenticatedUserIDFromContext(r.Context()); id != "" {
		return id
	}
	if hasValidGatewaySecret(r) {
		if id := strings.TrimSpace(r.URL.Query().Get("userId")); id != "" {
			return id
		}
		return strings.TrimSpace(bodyUserID)
	}
	return ""
}

// JoinCommunityHandler processes a join request using an invite code
func (c Community) JoinCommunityHandler(w http.ResponseWriter, r *http.Request) {
	var req joinCommunityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("Invalid request body", http.StatusBadRequest, w, err)
		return
	}

	// Settle who is joining before an invite code is touched, so a caller we
	// cannot identify never spends one of its uses.
	actorID := resolveJoinActor(r, req.UserID)
	if actorID == "" {
		config.ErrorStatus("unauthorized", http.StatusUnauthorized, w, fmt.Errorf("no authenticated user"))
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Reject joins targeting a pending-deletion community before consuming an
	// invite-code use, so a stale invite link doesn't burn a slot. The atomic
	// invite-decrement below would otherwise charge the use and then fail at
	// the community lookup.
	if invitePeek, err := c.IDB.FindOne(ctx, bson.M{"code": req.InviteCode}); err == nil && invitePeek != nil {
		if cObjID, perr := primitive.ObjectIDFromHex(invitePeek.CommunityID); perr == nil {
			if peekComm, perr := c.DB.FindOneIncludingPending(ctx, bson.M{"_id": cObjID}); perr == nil && peekComm.Details.PendingDeletionAt != nil {
				writePendingDeletionGone(w, peekComm)
				return
			}
		}
	}

	// Step 1: Validate the invite code with conditional decrement and increment uses
	var invite models.InviteCode
	pipeline := bson.A{
		bson.M{
			"$set": bson.M{
				"remainingUses": bson.M{
					"$cond": bson.M{
						"if":   bson.M{"$eq": []interface{}{"$remainingUses", -1}},
						"then": -1,
						"else": bson.M{"$subtract": []interface{}{"$remainingUses", 1}},
					},
				},
				"uses": bson.M{
					"$add": []interface{}{bson.M{"$ifNull": []interface{}{"$uses", 0}}, 1},
				},
			},
		},
	}
	// Filter: code must match AND has uses available AND not expired
	// For uses check:
	//   - remainingUses == -1 (unlimited, new codes)
	//   - remainingUses > 0 (has uses remaining, new codes)
	//   - maxUses == 0 (unlimited, legacy codes without remainingUses)
	//   - uses < maxUses (legacy codes where uses is tracked but remainingUses isn't set properly)
	currentTime := time.Now()
	filter := bson.M{
		"code": req.InviteCode,
		"$or": bson.A{
			bson.M{"remainingUses": -1},               // Unlimited uses (new codes)
			bson.M{"remainingUses": bson.M{"$gt": 0}}, // Has uses remaining (new codes)
			bson.M{"maxUses": 0},                      // Unlimited uses (legacy codes)
			bson.M{"$expr": bson.M{ // Legacy codes: uses < maxUses
				"$and": bson.A{
					bson.M{"$gt": bson.A{"$maxUses", 0}},
					bson.M{"$lt": bson.A{bson.M{"$ifNull": bson.A{"$uses", 0}}, "$maxUses"}},
				},
			}},
		},
		"$and": bson.A{
			bson.M{"$or": bson.A{
				bson.M{"expiresAt": nil},                        // No expiry set
				bson.M{"expiresAt": bson.M{"$gt": currentTime}}, // Not expired yet
			}},
		},
	}
	if err := c.IDB.FindOneAndUpdate(
		ctx,
		filter,
		pipeline, // Pass the pipeline array directly
	).Decode(&invite); err != nil {
		if err == mongo.ErrNoDocuments {
			config.ErrorStatus("Invalid or expired invite code", http.StatusBadRequest, w, err)
		} else {
			config.ErrorStatus("Database error", http.StatusInternalServerError, w, err)
		}
		return
	}

	// Convert IDs to ObjectID
	userObjID, err := primitive.ObjectIDFromHex(actorID)
	if err != nil {
		config.ErrorStatus("Invalid user ID", http.StatusBadRequest, w, err)
		return
	}
	communityObjID, err := primitive.ObjectIDFromHex(invite.CommunityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Fetch user and community in parallel for better performance
	type userResult struct {
		user *models.User
		err  error
	}
	type communityResult struct {
		community *models.Community
		err       error
	}

	userChan := make(chan userResult, 1)
	communityChan := make(chan communityResult, 1)

	// Fetch user (async)
	go func() {
		var user models.User
		err := c.UDB.FindOne(ctx, bson.M{"_id": userObjID}).Decode(&user)
		userChan <- userResult{user: &user, err: err}
	}()

	// Fetch community (async)
	go func() {
		community, err := c.DB.FindOne(ctx, bson.M{"_id": communityObjID})
		communityChan <- communityResult{community: community, err: err}
	}()

	// Wait for both queries to complete
	userRes := <-userChan
	communityRes := <-communityChan

	if userRes.err != nil {
		config.ErrorStatus("Failed to fetch user", http.StatusInternalServerError, w, userRes.err)
		return
	}
	if communityRes.err != nil {
		config.ErrorStatus("Failed to fetch community", http.StatusInternalServerError, w, communityRes.err)
		return
	}

	user := *userRes.user
	community := *communityRes.community

	// A ban is a ban however the user arrives. Checking it here covers both the
	// first-time join and the return of someone who already has a membership
	// row, so an invite code is never a way back in.
	if rejectIfBanned(w, r, &community, actorID, "joining a community") {
		return
	}

	// Step 2 & 3: Check existing community status
	var existingCommunity *models.UserCommunity
	for i := range user.Details.Communities {
		if user.Details.Communities[i].CommunityID == invite.CommunityID {
			existingCommunity = &user.Details.Communities[i]
			break
		}
	}

	update := bson.M{}
	if existingCommunity != nil {
		// Step 3: Update status to approved if not approved and not banned, preserve other fields
		if existingCommunity.Status != "approved" && existingCommunity.Status != "banned" {
			update = bson.M{
				"$set": bson.M{
					"user.communities.$": bson.M{
						"_id":         existingCommunity.ID,
						"status":      "approved",
						"communityId": existingCommunity.CommunityID,
					},
				},
			}
			// Match the specific communityId in the query
			_, err = c.UDB.UpdateOne(
				ctx,
				bson.M{"_id": userObjID, "user.communities.communityId": invite.CommunityID},
				update,
			)
			if err != nil {
				config.ErrorStatus("Failed to update user status", http.StatusInternalServerError, w, err)
				return
			}
		}
	} else {
		// Step 4: Insert a new entry. Banned users were already turned away above.
		newCommunityEntry := bson.M{
			"_id":         primitive.NewObjectID().Hex(),
			"communityId": invite.CommunityID,
			"status":      "approved",
		}

		// Atomically ensure communities array is initialized (no-op if already an array).
		_, _ = c.UDB.UpdateOne(ctx, bson.M{"_id": userObjID, "user.communities": nil}, bson.M{"$set": bson.M{"user.communities": bson.A{}}})

		// Atomically append the new community entry.
		update = bson.M{
			"$push": bson.M{"user.communities": newCommunityEntry},
		}
		_, err = c.UDB.UpdateOne(
			ctx,
			bson.M{"_id": userObjID},
			update,
		)
		if err != nil {
			config.ErrorStatus("Failed to update user", http.StatusInternalServerError, w, err)
			return
		}
	}

	// Step 5: Increment membersCount in two cases:
	//   1. New entry.
	//   2. Existing entry transitioned from a non-approved, non-banned status
	//      to "approved" via the update at Step 3 above.
	isNewEntry := existingCommunity == nil
	becameApproved := existingCommunity != nil &&
		existingCommunity.Status != "approved" &&
		existingCommunity.Status != "banned"
	if isNewEntry || becameApproved {
		if err := c.DB.UpdateOne(
			ctx,
			bson.M{"_id": communityObjID},
			bson.M{"$inc": bson.M{"community.membersCount": 1}},
		); err != nil {
			config.ErrorStatus("Failed to update community members count", http.StatusInternalServerError, w, err)
			return
		}
	}

	// Audit log
	logAudit(c.ALDB, communityObjID, "member.joined", "member", actorID, resolveActorName(c.UDB, actorID), actorID, "", nil)

	// Respond with success
	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"status":      "joined",
		"communityId": invite.CommunityID,
		"community": map[string]interface{}{
			"_id":       community.ID.Hex(),
			"name":      community.Details.Name,
			"imageLink": community.Details.ImageLink,
		},
	}
	json.NewEncoder(w).Encode(response)
}

// Helper function to check if a slice contains a string
func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// userBannedFromCommunity reports whether the given user is on the community's
// ban list. The community-wide broadcast handlers (panic, signal-100, tones)
// must consult this so a ban actually stops a user from triggering alerts —
// otherwise a banned user's client keeps the community context and can keep
// spamming these endpoints (the ban list was previously never checked here).
func userBannedFromCommunity(community *models.Community, userID string) bool {
	if community == nil || userID == "" {
		return false
	}
	return contains(community.Details.BanList, userID)
}

// rejectIfBanned writes a 403 and returns true if the acting user is banned from
// the community. It checks BOTH the actor id supplied in the request body AND the
// authenticated (bearer-token) user id from the request context. The authenticated
// id is token-verified and cannot be forged, so checking it stops a banned user
// from bypassing the ban by putting someone else's id in the request body. (When
// no bearer token is present — e.g. the website's static API token — only the
// body id is available; closing that residual gap is the broader auth-hardening
// effort tracked separately.) Uses InfoStatus so a banned client retrying in a
// loop doesn't flood the error logs with stacktraces.
func rejectIfBanned(w http.ResponseWriter, r *http.Request, community *models.Community, bodyUserID, action string) bool {
	authID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userBannedFromCommunity(community, bodyUserID) ||
		(authID != "" && userBannedFromCommunity(community, authID)) {
		config.InfoStatus("banned user blocked from "+action, http.StatusForbidden, w, nil)
		return true
	}
	return false
}

// sortDepartmentsByUserPreferences sorts departments based on user's custom order preference
func (c Community) sortDepartmentsByUserPreferences(ctx context.Context, departments []models.Department, userID, communityID string) []models.Department {
	// If no userID provided, return departments as-is
	if userID == "" {
		return departments
	}

	// Get user preferences
	var userPreferences models.UserPreferences
	err := c.UPDB.FindOne(ctx, bson.M{"userId": userID}).Decode(&userPreferences)
	if err != nil {
		// If no preferences found, return departments as-is
		return departments
	}

	// Get department order for this community
	communityPref, exists := userPreferences.CommunityPreferences[communityID]
	if !exists || len(communityPref.DepartmentOrder) == 0 {
		// If no preferences for this community, return departments as-is
		return departments
	}

	// Create a map of department ID to order for quick lookup
	orderMap := make(map[string]int)
	for _, deptOrder := range communityPref.DepartmentOrder {
		orderMap[deptOrder.DepartmentID] = deptOrder.Order
	}

	// Create a copy of departments to sort
	sortedDepartments := make([]models.Department, len(departments))
	copy(sortedDepartments, departments)

	// Sort departments based on user preferences
	sort.SliceStable(sortedDepartments, func(i, j int) bool {
		orderI, existsI := orderMap[sortedDepartments[i].ID.Hex()]
		orderJ, existsJ := orderMap[sortedDepartments[j].ID.Hex()]

		// If both departments have preferences, sort by order
		if existsI && existsJ {
			return orderI < orderJ
		}

		// If only one has preferences, prioritize the one with preferences
		if existsI && !existsJ {
			return true
		}
		if !existsI && existsJ {
			return false
		}

		// If neither has preferences, maintain original order
		return i < j
	})

	return sortedDepartments
}

// DeleteRoleMemberHandler deletes a member from a role in a community
func (c Community) DeleteRoleMemberHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]
	memberID := mux.Vars(r)["memberId"]

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !authorizeCommunityAction(w, r, community, "manage roles") {
		return
	}

	// Removing the owner from the role they hold admin through would orphan
	// the community. See owner_admin_guard.go.
	after := rolesWith(community.Details.Roles, rID, func(role *models.Role) {
		kept := role.Members[:0]
		for _, m := range role.Members {
			if m != memberID {
				kept = append(kept, m)
			}
		}
		role.Members = kept
	})
	if stripsOwnerAdmin(community, after) {
		writeOwnerMustKeepAdmin(w, cID)
		return
	}

	// Update the community to pull the member from the role
	filter := bson.M{"_id": cID, "community.roles._id": rID}
	update := bson.M{"$pull": bson.M{"community.roles.$.members": memberID}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to delete role member", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "role.member_removed", "role", actorID, resolveActorName(c.UDB, actorID), memberID, "", map[string]interface{}{"roleId": roleID})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Role member deleted successfully"}`))
}

// FetchCommunityMembersByRoleIDHandler returns all members of a role in a community
// Deprecated: Use FetchCommunityMembersByRoleIDHandlerV2 for paginated results with user details
func (c Community) FetchCommunityMembersByRoleIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Find the community by ID
	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Find the role by ID within the community
	var role *models.Role
	for _, r := range community.Details.Roles {
		if r.ID == rID {
			role = &r
			break
		}
	}

	if role == nil {
		config.ErrorStatus("role not found", http.StatusNotFound, w, nil)
		return
	}

	// Return the members array
	response := map[string]interface{}{
		"members": role.Members,
	}

	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// FetchCommunityMembersByRoleIDHandlerV2 returns paginated members of a role in a community with populated user details
func (c Community) FetchCommunityMembersByRoleIDHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	roleID := mux.Vars(r)["roleId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent abuse
	}

	// Convert the community ID and role ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	rID, err := primitive.ObjectIDFromHex(roleID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Find the role by ID within the community
	var role *models.Role
	for _, r := range community.Details.Roles {
		if r.ID == rID {
			role = &r
			break
		}
	}

	if role == nil {
		config.ErrorStatus("role not found", http.StatusNotFound, w, fmt.Errorf("role with ID %s not found in community", roleID))
		return
	}

	// Calculate pagination
	totalMembers := len(role.Members)
	offset := (page - 1) * limit
	end := offset + limit
	if end > totalMembers {
		end = totalMembers
	}
	if offset >= totalMembers {
		// Return empty result for pages beyond available data
		response := map[string]interface{}{
			"members": []interface{}{},
			"pagination": map[string]interface{}{
				"currentPage": page,
				"totalPages":  (totalMembers + limit - 1) / limit,
				"totalCount":  totalMembers,
				"hasNextPage": false,
				"hasPrevPage": page > 1,
			},
		}
		responseBytes, _ := json.Marshal(response)
		w.WriteHeader(http.StatusOK)
		w.Write(responseBytes)
		return
	}

	// Get paginated member IDs
	paginatedMemberIDs := role.Members[offset:end]

	// Convert member IDs to ObjectIDs for batch query
	var memberObjectIDs []primitive.ObjectID
	for _, memberID := range paginatedMemberIDs {
		memberObjectID, err := primitive.ObjectIDFromHex(memberID)
		if err != nil {
			// Skip invalid ObjectIDs
			continue
		}
		memberObjectIDs = append(memberObjectIDs, memberObjectID)
	}

	// Batch fetch all users in a single query (fixes N+1 query problem)
	var users []models.User
	if len(memberObjectIDs) > 0 {
		userFilter := bson.M{"_id": bson.M{"$in": memberObjectIDs}}
		cursor, err := c.UDB.Find(ctx, userFilter)
		if err == nil {
			defer cursor.Close(ctx)
			cursor.All(ctx, &users)
		}
	}

	// Create a map for O(1) lookup (user.ID is already a string)
	userMap := make(map[string]models.User)
	for _, user := range users {
		userMap[user.ID] = user
	}

	// Populate user details for each member (now using batch-fetched data)
	var populatedMembers []map[string]interface{}
	for _, memberID := range paginatedMemberIDs {
		user, exists := userMap[memberID]
		if !exists {
			// Skip users that can't be found
			continue
		}

		// Check if user is verified (has active premium or premium+ subscription)
		isVerified := false
		if user.Details.Subscription.Active && (user.Details.Subscription.Plan == "premium" || user.Details.Subscription.Plan == "premium_plus") {
			isVerified = true
		}

		// Create member object with required fields
		member := map[string]interface{}{
			"id":             user.ID,
			"username":       user.Details.Username,
			"profilePicture": user.Details.ProfilePicture,
			"callSign":       user.Details.CallSign,
			"isVerified":     isVerified,
		}

		populatedMembers = append(populatedMembers, member)
	}

	// Calculate pagination info
	totalPages := (totalMembers + limit - 1) / limit
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	// Build response
	response := map[string]interface{}{
		"members": populatedMembers,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalMembers,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
		},
	}

	responseBytes, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(responseBytes)
}

// FetchUserDepartmentsHandler returns all departments where the user is a member with status "approved"
func (c Community) FetchUserDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	zap.S().Debugf("Fetch user departments")
	communityID := mux.Vars(r)["communityId"]
	userID := mux.Vars(r)["userId"]

	// Convert the community ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Initialize departments to an empty array if it is null
	if community.Details.Departments == nil {
		community.Details.Departments = []models.Department{}
	}

	// Sort departments based on user preferences first
	sortedDepartments := c.sortDepartmentsByUserPreferences(ctx, community.Details.Departments, userID, communityID)

	// Initialize the userDepartments slice
	var userDepartments []models.Department

	// Filter departments where the user is a member with status "approved" or approval is not required
	for _, department := range sortedDepartments {
		zap.S().Debugf("Fetch department by department name %s", department.Name)
		if !department.ApprovalRequired {
			userDepartments = append(userDepartments, department)
		} else {
			for _, member := range department.Members {
				if member.UserID == userID && member.Status == "approved" {
					userDepartments = append(userDepartments, department)
					break
				}
			}
		}
	}

	// Return the filtered departments
	response := map[string]interface{}{
		"departments": userDepartments,
	}

	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// FetchAllCommunityDepartmentsHandler returns all departments of a community
func (c Community) FetchAllCommunityDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := r.URL.Query().Get("userId")

	// Convert the community ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Initialize departments to an empty array if it is null
	if community.Details.Departments == nil {
		community.Details.Departments = []models.Department{}
	}

	// Sort departments based on user preferences if userID is provided
	sortedDepartments := c.sortDepartmentsByUserPreferences(ctx, community.Details.Departments, userID, communityID)

	// Return the departments array
	response := map[string]interface{}{
		"departments": sortedDepartments,
	}

	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// CreateCommunityDepartmentHandler adds a new department to a community
func (c Community) CreateCommunityDepartmentHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse the request body to get the department details
	var department models.Department
	if err := json.NewDecoder(r.Body).Decode(&department); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Generate a new _id for the department if not supplied
	if department.ID.IsZero() {
		department.ID = primitive.NewObjectID()
	}

	// Generate new _id for the template if not supplied
	if department.Template.ID.IsZero() {
		department.Template.ID = primitive.NewObjectID()
	}

	// Generate new _id for each component if not supplied
	for i := range department.Template.Components {
		if department.Template.Components[i].ID.IsZero() {
			department.Template.Components[i].ID = primitive.NewObjectID()
		}
	}

	// Ensure slice fields are initialized so MongoDB stores [] instead of null.
	// A null array causes $push to fail when adding ranks later.
	if department.Ranks == nil {
		department.Ranks = []models.Rank{}
	}
	if department.Members == nil {
		department.Members = []models.MemberStatus{}
	}

	// Set the createdAt and updatedAt fields to the current time
	now := primitive.NewDateTimeFromTime(time.Now())
	department.CreatedAt = now
	department.UpdatedAt = now

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for database operations
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Update the community to add the new department
	// Note: $push works even if community.departments is null - MongoDB will create the array
	filter := bson.M{"_id": cID}
	update := bson.M{"$push": bson.M{"community.departments": department}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to add department to community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "department.created", "department", actorID, resolveActorName(c.UDB, actorID), department.ID.Hex(), department.Name, nil)

	response := map[string]interface{}{
		"message":       "Department added successfully",
		"department_id": department.ID.Hex(),
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(response)
}

// DeleteCommunityDepartmentByIDHandler deletes a department by ID
func (c Community) DeleteCommunityDepartmentByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	// Convert the community ID and department ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Update the community to pull the department by ID
	filter := bson.M{"_id": cID}
	update := bson.M{"$pull": bson.M{"community.departments": bson.M{"_id": dID}}}
	
	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to delete department from community", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "department.deleted", "department", actorID, resolveActorName(c.UDB, actorID), departmentID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Department deleted successfully"}`))
}

// UpdateDepartmentMembersHandler updates the members of a department in a community
func (c Community) UpdateDepartmentMembersHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	var requestBody struct {
		Members []string `json:"members"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	communityDoc, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}

	deptIndex := -1
	for i, dep := range communityDoc.Details.Departments {
		if dep.ID == dID {
			deptIndex = i
			break
		}
	}
	if deptIndex == -1 {
		config.ErrorStatus("department not found", http.StatusNotFound, w, fmt.Errorf("department not found"))
		return
	}

	// An entry in the members array is not the same as membership: a pending
	// join request and a denied one live in that array too, and only "approved"
	// counts as being in the department.
	approved := make(map[string]bool)
	awaiting := make(map[string]bool)
	for _, m := range communityDoc.Details.Departments[deptIndex].Members {
		if isApprovedDepartmentMember(m) {
			approved[m.UserID] = true
			continue
		}
		awaiting[m.UserID] = true
	}

	// Someone already in the department is skipped, not an error. The pickers that
	// feed this endpoint work off a paginated roster that can be stale or partial,
	// and two admins can click at the same time, so a 409 here was a routine
	// "Failed to add user" for a request that had nothing wrong with it. Rejecting
	// the whole call also half-applied a bulk add: members before the duplicate were
	// already written when the error went back.
	//
	// Someone with a pending or denied entry is approved rather than added again.
	// Adding them by hand is exactly what approving them means, and a second entry
	// would leave the department holding two rows for one person.
	newMembers := []interface{}{}
	promote := []string{}
	added := []string{}
	skipped := []string{}
	for _, memberID := range requestBody.Members {
		if memberID == "" {
			continue
		}
		if approved[memberID] {
			skipped = append(skipped, memberID)
			continue
		}
		approved[memberID] = true // also dedupes repeats within one request
		if awaiting[memberID] {
			promote = append(promote, memberID)
			added = append(added, memberID)
			continue
		}
		newMembers = append(newMembers, bson.M{
			"_id":       primitive.NewObjectID(),
			"userID":    memberID,
			"status":    "approved",
			"tenCodeID": "",
		})
		added = append(added, memberID)
	}

	membersPath := fmt.Sprintf("community.departments.%d.members", deptIndex)

	// Promotions and the push go in separate writes: Mongo refuses a $set and a
	// $push that touch the same array in one update.
	if len(promote) > 0 {
		set := bson.M{}
		filters := make([]interface{}, 0, len(promote))
		for i, memberID := range promote {
			alias := fmt.Sprintf("m%d", i)
			set[fmt.Sprintf("%s.$[%s].status", membersPath, alias)] = "approved"
			filters = append(filters, bson.M{alias + ".userID": memberID})
		}
		opts := options.Update().SetArrayFilters(options.ArrayFilters{Filters: filters})
		if err := c.DB.UpdateOne(ctx, bson.M{"_id": cID}, bson.M{"$set": set}, opts); err != nil {
			config.ErrorStatus("failed to approve department members", http.StatusInternalServerError, w, err)
			return
		}
	}

	if len(newMembers) > 0 {
		update := bson.M{
			"$push": bson.M{
				membersPath: bson.M{"$each": newMembers},
			},
		}
		if err := c.DB.UpdateOne(ctx, bson.M{"_id": cID}, update); err != nil {
			config.ErrorStatus("failed to update department members", http.StatusInternalServerError, w, err)
			return
		}
	}

	// Tell the people who were just added. Adding someone here is the same event
	// as approving their request from a notification, and that path has always
	// told them — this one told nobody, so a member could be put into a
	// department and never learn they were in it.
	if len(added) > 0 {
		department := communityDoc.Details.Departments[deptIndex]
		actorID := resolveActorFromRequest(r)
		promoted := make(map[string]bool, len(promote))
		for _, memberID := range promote {
			promoted[memberID] = true
		}

		for _, memberID := range added {
			previousStatus := ""
			if promoted[memberID] {
				previousStatus = "pending"

				// Their request has been actioned, so clear the join_request
				// notification from every admin who received one. Otherwise it
				// lingers as "requesting to join" for all other staff, who can
				// each spend time on a request that is already handled. Mirrors
				// UpdateDepartmentJoinRequestHandler.
				notifMatch := bson.M{
					"type":       "join_request",
					"sentFromID": memberID,
					"data1":      communityID,
					"data3":      departmentID,
				}
				// Best-effort cleanup — never fail the add if this errors.
				_, _ = c.UDB.UpdateMany(ctx,
					bson.M{"user.notifications": bson.M{"$elemMatch": notifMatch}},
					bson.M{"$pull": bson.M{"user.notifications": notifMatch}},
				)
			}

			notifyJoinResolved(ctx, c.UDB, c.PTDB, c.UPDB, JoinResolution{
				Status:         "approved",
				PreviousStatus: previousStatus,
				RequesterID:    memberID,
				ActorID:        actorID,
				CommunityID:    communityID,
				CommunityName:  communityDoc.Details.Name,
				DepartmentID:   departmentID,
				DepartmentName: department.Name,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message":  "Department members updated successfully",
		"added":    added,
		"approved": promote,
		"skipped":  skipped,
	})
}

// SetMemberTenCodeHandler sets the Ten-Code for a member in a department
func (c Community) SetMemberTenCodeHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := mux.Vars(r)["userId"]

	var requestBody models.MemberDetail
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Ensure the members map is initialized
	if community.Details.Members == nil {
		community.Details.Members = make(map[string]models.MemberDetail)
	}

	// Update or add the TenCodeID for the user, preserving existing fields
	members := community.Details.Members
	members[userID] = mergeMemberTenCode(members[userID], requestBody)

	// Update the community in the database
	filter := bson.M{"_id": cID}
	update := bson.M{"$set": bson.M{"community.members": members}}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update member Ten-Code", http.StatusInternalServerError, w, err)
		return
	}

	// Broadcast the ten-code change so dispatch dashboards update without polling.
	c.notifyUnitStatusChanged(community, communityID, userID, members[userID])

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Ten-Code set successfully"}`))
}

// GetDepartmentCallSignsHandler returns the department callsigns for a member in a community
func (c Community) GetDepartmentCallSignsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := mux.Vars(r)["userId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	memberDetail := community.Details.Members[userID]
	callSigns := memberDetail.DepartmentCallSigns
	if callSigns == nil {
		callSigns = map[string]string{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"departmentCallSigns": callSigns,
	})
}

// authorizeCommunityAction verifies the requester (resolved from the request) is the
// community owner or holds one of the given permissions on the already-loaded community.
// On failure it writes the appropriate error response (401 if the caller cannot be
// identified, 403 if they lack permission) and returns false.
func authorizeCommunityAction(w http.ResponseWriter, r *http.Request, community *models.Community, permissionNames ...string) bool {
	actorID := resolveActorFromRequest(r)
	if actorID == "" {
		config.ErrorStatus("unauthorized", http.StatusUnauthorized, w, fmt.Errorf("no authenticated user"))
		return false
	}
	if !userHasCommunityPermission(community, actorID, permissionNames...) {
		config.ErrorStatus("insufficient permissions", http.StatusForbidden, w, fmt.Errorf("user %s lacks required permission", actorID))
		return false
	}
	return true
}

// userHasCommunityPermission checks if a user is the community owner or has a role
// with "administrator" or any of the specified permission names enabled.
func userHasCommunityPermission(community *models.Community, userID string, permissionNames ...string) bool {
	if community.Details.OwnerID == userID {
		return true
	}
	for _, role := range community.Details.Roles {
		isMember := false
		for _, m := range role.Members {
			if m == userID {
				isMember = true
				break
			}
		}
		if !isMember {
			continue
		}
		for _, p := range role.Permissions {
			if !p.Enabled {
				continue
			}
			if p.Name == "administrator" {
				return true
			}
			for _, name := range permissionNames {
				if p.Name == name {
					return true
				}
			}
		}
	}
	return false
}

// SetDepartmentCallSignHandler sets a department-specific callsign for a member in a community
func (c Community) SetDepartmentCallSignHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := mux.Vars(r)["userId"]

	var request struct {
		DepartmentID     string `json:"departmentId"`
		CallSign         string `json:"callSign"`
		RequestingUserID string `json:"requestingUserId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if request.DepartmentID == "" {
		config.ErrorStatus("departmentId is required", http.StatusBadRequest, w, fmt.Errorf("missing departmentId"))
		return
	}

	// Validate callsign max length (matching existing 10-char constraint)
	if len(request.CallSign) > 10 {
		config.ErrorStatus("callSign must be 10 characters or fewer", http.StatusBadRequest, w, fmt.Errorf("callSign too long"))
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// If a different user is making the request on behalf of the target, verify permissions
	if request.RequestingUserID != "" && request.RequestingUserID != userID {
		if !userHasCommunityPermission(community, request.RequestingUserID, "manage members") {
			config.ErrorStatus("insufficient permissions to manage another member's call sign", http.StatusForbidden, w, fmt.Errorf("user does not have permission"))
			return
		}
	}

	filter := bson.M{"_id": cID}

	// If members is null in the database, initialize it first so dot-notation updates work
	if community.Details.Members == nil {
		community.Details.Members = make(map[string]models.MemberDetail)
		err = c.DB.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"community.members": bson.M{}}})
		if err != nil {
			config.ErrorStatus("failed to initialize community members", http.StatusInternalServerError, w, err)
			return
		}
	}

	member := community.Details.Members[userID]
	if member.DepartmentCallSigns == nil {
		member.DepartmentCallSigns = make(map[string]string)
	}

	if request.CallSign == "" {
		// Empty callsign removes the override, falling back to global callsign
		delete(member.DepartmentCallSigns, request.DepartmentID)
	} else {
		member.DepartmentCallSigns[request.DepartmentID] = request.CallSign
	}
	community.Details.Members[userID] = member

	setFields := bson.M{"community.members." + userID + ".departmentCallSigns": member.DepartmentCallSigns}

	// If the member has no active department set, set it to this department
	if member.ActiveDepartmentID == "" && request.CallSign != "" {
		setFields["community.members."+userID+".activeDepartmentId"] = request.DepartmentID
		// Look up the department name
		for _, dept := range community.Details.Departments {
			if dept.ID.Hex() == request.DepartmentID {
				setFields["community.members."+userID+".activeDepartmentName"] = dept.Name
				break
			}
		}
	}

	update := bson.M{"$set": setFields}
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update department callsign", http.StatusInternalServerError, w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message":             "Department callsign updated successfully",
		"departmentCallSigns": member.DepartmentCallSigns,
	})
}

// FetchDepartmentByIDHandler returns a department by ID
func (c Community) FetchDepartmentByIDHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	// Convert the community ID and department ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community by ID
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Find the department by ID within the community
	var department *models.Department
	for _, dept := range community.Details.Departments {
		if dept.ID == dID {
			department = &dept
			break
		}
	}

	if department == nil {
		config.ErrorStatus("department not found", http.StatusNotFound, w, nil)
		return
	}

	// Return the department details
	response := map[string]interface{}{
		"department": department,
	}

	b, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(b)
}

// RemoveUserFromDepartmentHandler removes a user from a department
func (c Community) RemoveUserFromDepartmentHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	var requestBody struct {
		UserID string `json:"userId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	filter := bson.M{"_id": cID, "community.departments._id": dID}
	update := bson.M{"$pull": bson.M{"community.departments.$.members": bson.M{"userID": requestBody.UserID}}}
	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to remove user from department", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log for department member removal
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "department.member_removed", "department", actorID, resolveActorName(c.UDB, actorID), requestBody.UserID, resolveActorName(c.UDB, requestBody.UserID), map[string]interface{}{"departmentId": departmentID})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "User removed from department successfully"}`))
}

// UpdateDepartmentImageLinkHandler updates the image link of a department
func (c Community) UpdateDepartmentImageLinkHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	var requestBody struct {
		ImageURL string `json:"imageUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	filter := bson.M{"_id": cID, "community.departments._id": dID}
	update := bson.M{"$set": bson.M{"community.departments.$.image": requestBody.ImageURL}}
	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to update department image link", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Department image link updated successfully"}`))
}

// departmentPatchBounds are the per-field sanity limits applied to numeric
// economy fields when updating a department. They guard against junk values
// (NaN, Infinity, scientific-notation doubles, negative numbers) ever landing
// on the document — those used to permanently break community reads because
// the Go BSON decoder would overflow trying to coerce a Double back into the
// int-typed model field. Bounds are intentionally generous; they only reject
// values that are obviously wrong.
var departmentPatchBounds = map[string]struct {
	min int64
	max int64
}{
	"basePayPerHour":           {0, 1_000_000_000},     // cents/hr (cap = $10M/hr)
	"maxSessionMinutes":        {1, 24 * 60 * 7},       // 1 min .. 1 week
	"afkPromptIntervalSeconds": {30, 86400},            // 30s .. 1 day
	"afkGraceSeconds":          {10, 86400},            // 10s .. 1 day
}

// coerceJSONInt accepts any JSON number (decoded as float64 by encoding/json),
// rejects NaN/Infinity/non-integer/out-of-range values, and returns the int64.
// JSON booleans, strings, and other types are rejected — clients must send a
// real number for numeric fields.
func coerceJSONInt(raw interface{}, lo, hi int64) (int64, error) {
	f, ok := raw.(float64)
	if !ok {
		return 0, fmt.Errorf("expected number, got %T", raw)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("value is not finite")
	}
	if f != math.Trunc(f) {
		return 0, fmt.Errorf("value must be an integer")
	}
	if f < float64(lo) || f > float64(hi) {
		return 0, fmt.Errorf("value %v out of range [%d, %d]", f, lo, hi)
	}
	return int64(f), nil
}

// communityEconomyPatchBounds matches the EconomySettings model fields. Same
// rationale as departmentPatchBounds: prevent any client (mobile, web, or
// otherwise) from persisting a non-int / out-of-range value that the Go BSON
// decoder cannot read back. Caps are intentionally generous; they only reject
// values that are obviously wrong.
var communityEconomyPatchBounds = map[string]struct {
	min int64
	max int64
}{
	// Reasonable ranges, kept identical to the website form
	// (public/js/settings-validation.js) and the mobile form
	// (utils/settingsValidation.js), so an owner sees a clear message there
	// instead of a rejected save here. Change all three together.
	"defaultStartingBalance": {0, 1_000_000_000}, // cents: $0 .. $10,000,000
	"defaultDueDays":         {1, 365},           // a day .. a year
	"contestExtensionDays":   {1, 365},
}

// validateCommunityCourtProcessingPatch validates the `courtProcessing`
// sub-object of a community PATCH. Same allowlist approach as the economy
// validator: unknown fields are rejected rather than silently stored.
func validateCommunityCourtProcessingPatch(raw interface{}) (bson.M, error) {
	obj, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid courtProcessing: expected an object")
	}
	clean := bson.M{}
	for key, value := range obj {
		switch key {
		case "autoFileUnanswered":
			b, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("invalid courtProcessing.%s: expected boolean", key)
			}
			clean[key] = b
		case "respondDays":
			n, ierr := coerceJSONInt(value, 1, int64(models.MaxRespondDays))
			if ierr != nil {
				return nil, fmt.Errorf("invalid courtProcessing.respondDays: %s", ierr.Error())
			}
			clean[key] = n
		default:
			return nil, fmt.Errorf("field courtProcessing.%q is not updatable via this endpoint", key)
		}
	}
	return clean, nil
}

// validateCommunityEconomyPatch takes the raw `economy` sub-object from a
// community PATCH body, validates every field with a strict allowlist (same
// approach as UpdateDepartmentDetailsHandler), and returns a clean bson.M
// safe to write under `community.economy`. Unknown fields are rejected so
// arbitrary keys cannot be smuggled onto community.economy.
func validateCommunityEconomyPatch(raw interface{}) (bson.M, error) {
	if raw == nil {
		return bson.M{}, nil
	}
	m, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid economy: expected object")
	}
	clean := bson.M{}
	for key, value := range m {
		switch key {
		case "enabled", "allowNegativeBalance":
			b, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("invalid economy.%s: expected boolean", key)
			}
			clean[key] = b
		case "fineMode":
			s, ok := value.(string)
			if !ok || (s != "inbox" && s != "auto_debit") {
				return nil, fmt.Errorf("invalid economy.fineMode: expected \"inbox\" or \"auto_debit\"")
			}
			clean[key] = s
		case "maxTransferCents":
			// 0 means "use the default". Otherwise a cap under $1 makes no sense,
			// and the top is the hard transfer ceiling.
			n, ierr := coerceJSONInt(value, 0, TransferCeilingCents)
			if ierr != nil {
				return nil, fmt.Errorf("invalid economy.maxTransferCents: %s", ierr.Error())
			}
			if n != 0 && n < 100 {
				return nil, fmt.Errorf("invalid economy.maxTransferCents: must be 0 to use the default, or at least 100 cents")
			}
			clean[key] = n
		case "defaultStartingBalance", "defaultDueDays", "contestExtensionDays":
			bounds := communityEconomyPatchBounds[key]
			n, ierr := coerceJSONInt(value, bounds.min, bounds.max)
			if ierr != nil {
				return nil, fmt.Errorf("invalid economy.%s: %s", key, ierr.Error())
			}
			clean[key] = n
		default:
			return nil, fmt.Errorf("field economy.%q is not updatable via this endpoint", key)
		}
	}
	return clean, nil
}

// UpdateDepartmentDetailsHandler updates the details of a department.
//
// The body is a partial document — every field is optional. We allowlist the
// fields that legitimate clients (web + mobile) actually send, validate types
// and (for numeric fields) ranges, and write only those fields. Anything else
// is rejected with 400 to keep the document well-formed and to close a
// mass-assignment vector (callers could previously set _id, members, ranks,
// etc. by simply naming the field in the JSON body).
func (c Community) UpdateDepartmentDetailsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	var raw map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	update := bson.M{}
	for key, value := range raw {
		switch key {
		// String fields
		case "name", "description", "image", "toneSound":
			s, ok := value.(string)
			if !ok {
				config.ErrorStatus(fmt.Sprintf("invalid %s: expected string", key), http.StatusBadRequest, w, nil)
				return
			}
			update["community.departments.$."+key] = s

		// Constrained string enums
		case "payoutMode":
			s, ok := value.(string)
			if !ok || (s != "on_heartbeat" && s != "on_clockout") {
				config.ErrorStatus("invalid payoutMode: expected \"on_heartbeat\" or \"on_clockout\"", http.StatusBadRequest, w, nil)
				return
			}
			update["community.departments.$."+key] = s

		// Bool fields
		// Deprecated: record deletion moved to the community-level
		// allowCivilianRecordDeletion. Older mobile builds still send this
		// key, so it is validated and dropped rather than rejected.
		case "restrictCivilianRecordDeletion":
			if _, ok := value.(bool); !ok {
				config.ErrorStatus(fmt.Sprintf("invalid %s: expected boolean", key), http.StatusBadRequest, w, nil)
				return
			}

		case "approvalRequired", "economyEnabled":
			b, ok := value.(bool)
			if !ok {
				config.ErrorStatus(fmt.Sprintf("invalid %s: expected boolean", key), http.StatusBadRequest, w, nil)
				return
			}
			update["community.departments.$."+key] = b

		// Range-checked numeric fields
		case "basePayPerHour", "maxSessionMinutes", "afkPromptIntervalSeconds", "afkGraceSeconds":
			bounds := departmentPatchBounds[key]
			n, ierr := coerceJSONInt(value, bounds.min, bounds.max)
			if ierr != nil {
				config.ErrorStatus(fmt.Sprintf("invalid %s: %s", key, ierr.Error()), http.StatusBadRequest, w, nil)
				return
			}
			update["community.departments.$."+key] = n

		// Opaque object fields — passed through as-is. These are too deeply
		// structured to validate inline here; the model decoder will reject
		// truly malformed shapes on the next read.
		case "template", "templateRef":
			if _, ok := value.(map[string]interface{}); !ok && value != nil {
				config.ErrorStatus(fmt.Sprintf("invalid %s: expected object", key), http.StatusBadRequest, w, nil)
				return
			}
			update["community.departments.$."+key] = value

		default:
			config.ErrorStatus(fmt.Sprintf("field %q is not updatable via this endpoint", key), http.StatusBadRequest, w, nil)
			return
		}
	}

	if len(update) == 0 {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"message": "no fields to update"}`))
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{"_id": cID, "community.departments._id": dID}
	err = c.DB.UpdateOne(ctx, filter, bson.M{"$set": update})
	if err != nil {
		config.ErrorStatus("failed to update department details", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "department.updated", "department", actorID, resolveActorName(c.UDB, actorID), departmentID, "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Department details updated successfully"}`))
}

// UpdateDepartmentJoinRequestHandler updates the join request status for a user in a department
func (c Community) UpdateDepartmentJoinRequestHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]
	departmentID := vars["departmentId"]

	var requestBody struct {
		UserID string `json:"userId"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Convert IDs to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid communityId", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("invalid departmentId", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// First, verify that the community, department, and user exist
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to find community by ID", http.StatusNotFound, w, err)
		return
	}

	// Find the department within the community
	var department *models.Department
	for i := range community.Details.Departments {
		if community.Details.Departments[i].ID == dID {
			department = &community.Details.Departments[i]
			break
		}
	}
	if department == nil {
		config.ErrorStatus("department not found", http.StatusNotFound, w, nil)
		return
	}

	// Verify the user exists in the department members. The current status is kept
	// so the resolution notification below can tell an actual state change from an
	// admin re-approving someone who was already approved.
	userFound := false
	var previousMemberStatus string
	for _, member := range department.Members {
		if member.UserID == requestBody.UserID {
			userFound = true
			previousMemberStatus = member.Status
			break
		}
	}
	if !userFound {
		config.ErrorStatus("user not found in department members", http.StatusNotFound, w, nil)
		return
	}

	// Use MongoDB arrayFilters to update the specific member's status within the specific department
	filter := bson.M{
		"_id":                      cID,
		"community.departments._id": dID,
	}

	update := bson.M{
		"$set": bson.M{
			"community.departments.$[dept].members.$[member].status": requestBody.Status,
		},
	}

	// Set up arrayFilters to match the specific department and member
	arrayFilters := options.Update().SetArrayFilters(options.ArrayFilters{
		Filters: []interface{}{
			bson.M{"dept._id": dID},
			bson.M{"member.userID": requestBody.UserID},
		},
	})

	err = c.DB.UpdateOne(ctx, filter, update, arrayFilters)
	if err != nil {
		config.ErrorStatus("failed to update department join request", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log for department join request decision
	actorID := resolveActorFromRequest(r)
	auditAction := "department.member_approved"
	if requestBody.Status == "declined" {
		auditAction = "department.member_declined"
	}
	logAudit(c.ALDB, cID, auditAction, "department", actorID, resolveActorName(c.UDB, actorID), requestBody.UserID, resolveActorName(c.UDB, requestBody.UserID), map[string]interface{}{"departmentId": departmentID})

	// Once the request is resolved (approved or declined), clear the matching
	// join_request notifications from every admin who received one. Otherwise the
	// notification lingers as "requesting to join" for all other staff until each
	// surface manually refetches — so multiple staff can spend time acting on a
	// request that was already handled. Department notifications carry
	// data1=communityId and data3=departmentId. Mirrors the cleanup done on
	// request cancellation (user.go) and community-level resolution.
	if requestBody.Status == "approved" || requestBody.Status == "declined" {
		notifMatch := bson.M{
			"type":       "join_request",
			"sentFromID": requestBody.UserID,
			"data1":      communityID,
			"data3":      departmentID,
		}
		notifFilter := bson.M{"user.notifications": bson.M{"$elemMatch": notifMatch}}
		notifUpdate := bson.M{"$pull": bson.M{"user.notifications": notifMatch}}
		// Best-effort cleanup — never fail the resolution if this errors.
		_, _ = c.UDB.UpdateMany(ctx, notifFilter, notifUpdate)

		// Then tell the requester, who otherwise learns nothing: the admins' copy
		// is cleared and no message is sent to the person who asked to join.
		notifyJoinResolved(ctx, c.UDB, c.PTDB, c.UPDB, JoinResolution{
			Status:         requestBody.Status,
			PreviousStatus: previousMemberStatus,
			RequesterID:    requestBody.UserID,
			ActorID:        actorID,
			CommunityID:    communityID,
			CommunityName:  community.Details.Name,
			DepartmentID:   departmentID,
			DepartmentName: department.Name,
		})
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Department join request updated successfully"}`))
}

// DeleteTenCodeHandler deletes a Ten-Code from a department
func (c Community) DeleteTenCodeHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	codeID := mux.Vars(r)["codeId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	tID, err := primitive.ObjectIDFromHex(codeID)
	if err != nil {
		config.ErrorStatus("invalid Ten-Code ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{
		"_id": cID,
	}
	update := bson.M{
		"$pull": bson.M{"community.tenCodes": bson.M{"_id": tID}},
	}

	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to delete Ten-Code", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "ten_codes.updated", "ten_codes", actorID, resolveActorName(c.UDB, actorID), codeID, "", map[string]interface{}{"action": "deleted"})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Ten-Code deleted successfully"}`))
}

// UpdateTenCodeHandler updates a Ten-Code in a department
func (c Community) UpdateTenCodeHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	codeID := mux.Vars(r)["codeId"]

	var requestBody map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}
	tID, err := primitive.ObjectIDFromHex(codeID)
	if err != nil {
		config.ErrorStatus("invalid Ten-Code ID", http.StatusBadRequest, w, err)
		return
	}

	filter := bson.M{
		"_id":                    cID,
		"community.tenCodes._id": tID,
	}

	// Only the fields a ten-code actually has. The loop used to write whatever
	// key the body carried straight into the document.
	update := bson.M{}
	for key, value := range requestBody {
		switch key {
		case "code", "description":
			update["community.tenCodes.$[tenCode]."+key] = value
		case "category":
			category, _ := value.(string)
			category = strings.TrimSpace(strings.ToLower(category))
			if !models.IsValidTenCodeCategory(category) {
				config.ErrorStatus("category must be available, busy, emergency or off-duty", http.StatusBadRequest, w, nil)
				return
			}
			update["community.tenCodes.$[tenCode].category"] = category
		}
	}
	if len(update) == 0 {
		config.ErrorStatus("nothing to update", http.StatusBadRequest, w, nil)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	arrayFilters := options.Update().SetArrayFilters(options.ArrayFilters{
		Filters: []interface{}{bson.M{"tenCode._id": tID}},
	})

	err = c.DB.UpdateOne(ctx, filter, bson.M{"$set": update}, arrayFilters)
	if err != nil {
		config.ErrorStatus("failed to update Ten-Code", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "ten_codes.updated", "ten_codes", actorID, resolveActorName(c.UDB, actorID), codeID, "", map[string]interface{}{"action": "edited"})

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Ten-Code updated successfully"}`))
}

// AddTenCodeHandler adds a new Ten-Code to a department
func (c Community) AddTenCodeHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	var requestBody struct {
		Code        string `json:"code"`
		Description string `json:"description"`
		Category    string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	category := strings.TrimSpace(strings.ToLower(requestBody.Category))
	if !models.IsValidTenCodeCategory(category) {
		config.ErrorStatus("category must be available, busy, emergency or off-duty", http.StatusBadRequest, w, nil)
		return
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Create a new Ten-Code object based on the updated model
	newTenCode := models.TenCodes{
		ID:          primitive.NewObjectID(),
		Code:        requestBody.Code,
		Description: requestBody.Description,
		Category:    category,
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{
		"_id": cID,
	}
	update := bson.M{
		"$push": bson.M{"community.tenCodes": newTenCode},
	}

	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to add Ten-Code", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "ten_codes.updated", "ten_codes", actorID, resolveActorName(c.UDB, actorID), "", "", map[string]interface{}{"action": "added"})

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message": "Ten-Code added successfully",
		"tenCode": newTenCode,
	})
}

// BulkReplaceTenCodesHandler replaces all ten codes for a community with the provided array.
// Used for importing ten codes from a file.
func (c Community) BulkReplaceTenCodesHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	var requestBody []struct {
		Code        string `json:"code"`
		Description string `json:"description"`
		Category    string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if len(requestBody) == 0 {
		config.ErrorStatus("at least one ten code is required", http.StatusBadRequest, w, nil)
		return
	}

	// Validate and build ten codes with new IDs
	var tenCodes []models.TenCodes
	for i, item := range requestBody {
		code := strings.TrimSpace(item.Code)
		description := strings.TrimSpace(item.Description)
		if code == "" || description == "" {
			config.ErrorStatus(fmt.Sprintf("ten code at index %d has empty code or description", i), http.StatusBadRequest, w, nil)
			return
		}
		category := strings.TrimSpace(strings.ToLower(item.Category))
		if !models.IsValidTenCodeCategory(category) {
			config.ErrorStatus(fmt.Sprintf("ten code at index %d has an unknown category; use available, busy, emergency or off-duty", i), http.StatusBadRequest, w, nil)
			return
		}
		tenCodes = append(tenCodes, models.TenCodes{
			ID:          primitive.NewObjectID(),
			Code:        code,
			Description: description,
			Category:    category,
		})
	}

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{"_id": cID}
	update := bson.M{"$set": bson.M{"community.tenCodes": tenCodes}}

	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to replace ten codes", http.StatusInternalServerError, w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message":  "Ten codes replaced successfully",
		"tenCodes": tenCodes,
	})
}

// ResetTenCodesHandler resets community ten codes to defaults
func (c Community) ResetTenCodesHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	defaults := models.DefaultTenCodes()

	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.tenCodes": defaults,
		},
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to reset community ten codes", http.StatusInternalServerError, w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(defaults)
}

// SetCommunityFinesHandler updates the community fines
func (c Community) SetCommunityFinesHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse the request body
	var finesData struct {
		Currency   string            `json:"currency"`
		Categories []models.Category `json:"categories"`
	}
	if err := json.NewDecoder(r.Body).Decode(&finesData); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Validate community ID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Prepare the update
	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.fines": models.CommunityFine{
				Currency:   finesData.Currency,
				Categories: finesData.Categories,
			},
		},
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Update the community in the database
	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update community fines", http.StatusInternalServerError, w, err)
		return
	}

	// Audit log
	actorID := resolveActorFromRequest(r)
	logAudit(c.ALDB, cID, "fines.updated", "fines", actorID, resolveActorName(c.UDB, actorID), "", "", nil)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"message": "Community fines updated successfully"}`))
}

// GetEliteCommunitiesHandler returns a paginated list of elite communities
// Deprecated: Use FetchEliteCommunitiesHandler instead
func (c Community) GetEliteCommunitiesHandler(w http.ResponseWriter, r *http.Request) {
	// Parse pagination parameters
	Limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || Limit <= 0 {
		Limit = 10 // Default limit
	}
	Page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || Page < 0 {
		Page = 0 // Default page
	}
	skip := int64(Page * Limit)
	limit64 := int64(Limit)

	// Build the aggregation pipeline
	pipeline := mongo.Pipeline{
		// Match communities with "elite" subscription and "public" visibility
		{{"$match", excludeDelistedCommunities(excludeDemoCommunities(bson.M{"community.subscription.plan": "elite", "community.visibility": "public"}))}},

		// Add a random field for sorting
		{{"$addFields", bson.M{"randomSort": bson.M{"$rand": bson.M{}}}}},

		// Sort by the random field
		{{"$sort", bson.M{"randomSort": 1}}},

		// Skip and limit for pagination
		{{"$skip", skip}},
		{{"$limit", limit64}},
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Execute the aggregation
	cursor, err := c.DB.Aggregate(ctx, pipeline)
	if err != nil {
		config.ErrorStatus("failed to fetch elite communities", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	// Decode the results
	var communities []models.Community
	if err := cursor.All(ctx, &communities); err != nil {
		config.ErrorStatus("failed to decode communities", http.StatusInternalServerError, w, err)
		return
	}

	// Create the paginated response
	// Use same filter for count - consider making this resilient if it times out
	countFilter := excludeDelistedCommunities(excludeDemoCommunities(bson.M{"community.subscription.plan": "elite", "community.visibility": "public"}))
	totalCount, err := c.DB.CountDocuments(ctx, countFilter)
	if err != nil {
		// If count fails, use result count as fallback
		zap.S().Warnw("failed to count elite communities", "error", err)
		totalCount = int64(len(communities))
	}
	paginatedResponse := PaginatedDataResponse{
		Page:       Page,
		TotalCount: totalCount,
		Data:       communities,
	}

	// Send the response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(paginatedResponse)
}

// FetchEliteCommunitiesHandler returns a paginated list of elite communities with reduced data for speed and performance
func (c Community) FetchEliteCommunitiesHandler(w http.ResponseWriter, r *http.Request) {
	// Parse pagination parameters
	Limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || Limit <= 0 {
		Limit = 10
	}
	Page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || Page < 0 {
		Page = 0
	}
	skip := int64(Page * Limit)
	limit64 := int64(Limit)

	// Aggregation pipeline for elite + public communities
	pipeline := mongo.Pipeline{
		{{"$match", excludeDelistedCommunities(excludeDemoCommunities(bson.M{"community.subscription.plan": "elite", "community.visibility": "public"}))}},
		{{"$addFields", bson.M{"randomSort": bson.M{"$rand": bson.M{}}}}},
		{{"$sort", bson.M{"randomSort": 1}}},
		{{"$skip", skip}},
		{{"$limit", limit64}},
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	cursor, err := c.DB.Aggregate(ctx, pipeline)
	if err != nil {
		config.ErrorStatus("failed to fetch elite communities", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	// Decode all results
	var decodedCommunities []struct {
		ID        primitive.ObjectID `bson:"_id"`
		Community struct {
			Name                   string   `bson:"name"`
			ImageLink              string   `bson:"imageLink"`
			MembersCount           int      `bson:"membersCount"`
			Tags                   []string `bson:"tags"`
			PromotionalText        string   `bson:"promotionalText"`
			PromotionalDescription string   `bson:"promotionalDescription"`
		} `bson:"community"`
	}
	if err := cursor.All(ctx, &decodedCommunities); err != nil {
		config.ErrorStatus("failed to decode communities", http.StatusInternalServerError, w, err)
		return
	}

	// Self-heal stored membersCount with a live count from the users
	// collection (see liveMemberCounts for why).
	ids := make([]string, 0, len(decodedCommunities))
	for _, item := range decodedCommunities {
		ids = append(ids, item.ID.Hex())
	}
	liveCounts := liveMemberCounts(ctx, c.UDB, ids)

	// Trimmed down result structure
	var responseData []map[string]interface{}
	for _, item := range decodedCommunities {
		membersCount := item.Community.MembersCount
		if live, ok := liveCounts[item.ID.Hex()]; ok {
			membersCount = live
		}
		responseData = append(responseData, map[string]interface{}{
			"_id":                    item.ID,
			"name":                   item.Community.Name,
			"imageLink":              item.Community.ImageLink,
			"membersCount":           membersCount,
			"tags":                   item.Community.Tags,
			"promotionalText":        item.Community.PromotionalText,
			"promotionalDescription": item.Community.PromotionalDescription,
		})
	}

	// Count total matching documents (use same ctx from aggregation)
	totalCount, _ := c.DB.CountDocuments(ctx, excludeDelistedCommunities(excludeDemoCommunities(bson.M{
		"community.subscription.plan": "elite",
		"community.visibility":        "public",
	})))

	// Return paginated response
	response := map[string]interface{}{
		"page":       Page,
		"totalCount": totalCount,
		"data":       responseData,
		"limit":      Limit,
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// CreateCommunityCheckoutSessionHandler creates a Stripe checkout session for community promotions
// Community promotions are one-time payments (not recurring subscriptions)
func (c Community) CreateCommunityCheckoutSessionHandler(w http.ResponseWriter, r *http.Request) {
	var requestBody struct {
		UserID         string `json:"userId"`
		CommunityID    string `json:"communityId"`
		Tier           string `json:"tier"`           // basic, standard, premium, elite
		DurationMonths int    `json:"durationMonths"` // 1, 3, or 6
	}

	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if requestBody.UserID == "" {
		config.ErrorStatus("user ID is required", http.StatusBadRequest, w, nil)
		return
	}

	if requestBody.CommunityID == "" {
		config.ErrorStatus("community ID is required", http.StatusBadRequest, w, nil)
		return
	}

	if requestBody.Tier == "" {
		config.ErrorStatus("tier is required", http.StatusBadRequest, w, nil)
		return
	}

	// Validate duration
	if requestBody.DurationMonths != 1 && requestBody.DurationMonths != 3 && requestBody.DurationMonths != 6 {
		config.ErrorStatus("duration must be 1, 3, or 6 months", http.StatusBadRequest, w, nil)
		return
	}

	// Get the price ID based on tier and duration
	var priceID string
	var quantity int64 = 1
	tier := strings.ToLower(requestBody.Tier)

	// Validate tier
	if tier != "basic" && tier != "standard" && tier != "premium" && tier != "elite" {
		config.ErrorStatus("invalid tier. Must be one of: basic, standard, premium, elite", http.StatusBadRequest, w, nil)
		return
	}

	// Block downgrades: fetch community and compare tier ranks
	tierRank := map[string]int{"basic": 1, "standard": 2, "premium": 3, "elite": 4}
	cID, err := primitive.ObjectIDFromHex(requestBody.CommunityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}
	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	var prorationCreditCents int64
	if community.Details.Subscription.Active {
		currentPlan := strings.ToLower(community.Details.Subscription.Plan)
		if tierRank[tier] < tierRank[currentPlan] {
			config.ErrorStatus(fmt.Sprintf("cannot downgrade from %s to %s. Choose %s or higher.", currentPlan, tier, currentPlan), http.StatusBadRequest, w, nil)
			return
		}
		// Calculate proration credit for upgrades (not same-tier extensions)
		if tierRank[tier] > tierRank[currentPlan] {
			prorationCreditCents = calculateProrationCredit(community.Details.Subscription)
			zap.S().Infof("Proration credit for community %s upgrading from %s to %s: %d cents",
				requestBody.CommunityID, currentPlan, tier, prorationCreditCents)
		}
	}

	// Try per-duration price first (for discounted bundles)
	// Format: STRIPE_{TIER}_PROMOTION_{DURATION}MONTH_PRICE_ID
	durationEnvKey := fmt.Sprintf("STRIPE_%s_PROMOTION_%dMONTH_PRICE_ID", strings.ToUpper(tier), requestBody.DurationMonths)
	priceID = os.Getenv(durationEnvKey)

	// Fall back to monthly price × quantity if per-duration price not configured
	if priceID == "" {
		monthlyEnvKey := fmt.Sprintf("STRIPE_%s_PROMOTION_MONTHLY_PRICE_ID", strings.ToUpper(tier))
		priceID = os.Getenv(monthlyEnvKey)
		quantity = int64(requestBody.DurationMonths)
	}

	if priceID == "" {
		config.ErrorStatus("price ID for tier is not configured", http.StatusInternalServerError, w, nil)
		return
	}

	// Calculate expiration date
	expirationDate := time.Now().AddDate(0, requestBody.DurationMonths, 0)

	// Build success/cancel URLs pointing to frontend
	frontendURL := os.Getenv("PUBLIC_WEB_BASE_URL")
	if frontendURL == "" {
		frontendURL = "https://www.linespolice-cad.com"
	}
	successURL := fmt.Sprintf("%s/community-promotion/success?session_id={CHECKOUT_SESSION_ID}", frontendURL)
	cancelURL := fmt.Sprintf("%s/community-promotion/cancel", frontendURL)

	// Create a Stripe Checkout Session (one-time payment, not subscription)
	params := &stripe.CheckoutSessionParams{
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		Mode:               stripe.String("payment"), // One-time payment
		LineItems: []*stripe.CheckoutSessionLineItemParams{
			{
				Price:    stripe.String(priceID),
				Quantity: stripe.Int64(quantity),
			},
		},
		Metadata: map[string]string{
			"type":           "community_promotion",
			"userId":         requestBody.UserID,
			"communityId":    requestBody.CommunityID,
			"tier":           tier,
			"durationMonths": strconv.Itoa(requestBody.DurationMonths),
			"expirationDate": expirationDate.Format(time.RFC3339),
			"source":         "stripe",
		},
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
	}

	// Apply proration coupon for upgrades
	if prorationCreditCents > 0 {
		// Cap credit so minimum charge is $0.50 (50 cents)
		newPriceDollars, _ := communityPromotionPricing[tier][requestBody.DurationMonths]
		newPriceCents := int64(newPriceDollars * 100)
		maxCredit := newPriceCents - 50
		if maxCredit < 0 {
			maxCredit = 0
		}
		if prorationCreditCents > maxCredit {
			prorationCreditCents = maxCredit
		}

		if prorationCreditCents > 0 {
			couponParams := &stripe.CouponParams{
				AmountOff:      stripe.Int64(prorationCreditCents),
				Currency:       stripe.String("usd"),
				Duration:       stripe.String(string(stripe.CouponDurationOnce)),
				MaxRedemptions: stripe.Int64(1),
				Name:           stripe.String(fmt.Sprintf("Upgrade credit: %s to %s", community.Details.Subscription.Plan, tier)),
			}
			couponParams.RedeemBy = stripe.Int64(time.Now().Add(1 * time.Hour).Unix())

			createdCoupon, couponErr := coupon.New(couponParams)
			if couponErr != nil {
				zap.S().Errorf("Failed to create proration coupon for community %s: %v", requestBody.CommunityID, couponErr)
			} else {
				params.Discounts = []*stripe.CheckoutSessionDiscountParams{
					{Coupon: stripe.String(createdCoupon.ID)},
				}
				params.Metadata["prorationCreditCents"] = strconv.FormatInt(prorationCreditCents, 10)
				params.Metadata["previousPlan"] = community.Details.Subscription.Plan
			}
		}
	}

	checkoutSession, err := session.New(params)
	if err != nil {
		config.ErrorStatus("failed to create checkout session", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"checkoutSession": checkoutSession,
	})
}

// SubscribeCommunityHandler subscribes a community to a specific tier
func (c Community) SubscribeCommunityHandler(w http.ResponseWriter, r *http.Request) {
	var requestBody struct {
		UserID                 string `json:"userId"`
		CommunityID            string `json:"communityId"`
		SubscriptionID         string `json:"subscriptionId"`
		Status                 string `json:"status"`
		Tier                   string `json:"tier"`
		IsAnnual               bool   `json:"isAnnual"`
		PromotionalText        string `json:"promotionalText"`
		PromotionalDescription string `json:"promotionalDescription"`
		PurchaseDate           string `json:"purchaseDate"`
		ExpirationDate         string `json:"expirationDate"`
		DurationMonths         int    `json:"durationMonths"`
	}

	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	cID, err := primitive.ObjectIDFromHex(requestBody.CommunityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	isActive := requestBody.Status == "active"

	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.subscriptionCreatedBy":       requestBody.UserID,
			"community.promotionalText":             requestBody.PromotionalText,
			"community.promotionalDescription":      requestBody.PromotionalDescription,
			"community.subscription.id":             requestBody.SubscriptionID,
			"community.subscription.plan":           requestBody.Tier,
			"community.subscription.isAnnual":       requestBody.IsAnnual,
			"community.subscription.active":         isActive,
			"community.subscription.purchaseDate":   requestBody.PurchaseDate,
			"community.subscription.expirationDate": requestBody.ExpirationDate,
			"community.subscription.durationMonths": requestBody.DurationMonths,
			"community.subscription.createdAt":      primitive.NewDateTimeFromTime(time.Now()),
			"community.subscription.updatedAt":      primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to subscribe community", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"message": "Community subscribed successfully",
	})
}

// GetCommunityUserSubscriptions returns the list of communities a user is subscribed to
func (c Community) GetCommunityUserSubscriptions(w http.ResponseWriter, r *http.Request) {
	// Extract user_id from the path
	userID := mux.Vars(r)["user_id"]

	// Parse pagination parameters
	Limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || Limit <= 0 {
		Limit = 10 // Default limit
	}
	Page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || Page < 0 {
		Page = 0 // Default page
	}
	skip := int64(Page * Limit)
	limit64 := int64(Limit)

	// Validate user_id
	// uID, err := primitive.ObjectIDFromHex(userID)
	// if err != nil {
	// 	config.ErrorStatus("invalid user ID", http.StatusBadRequest, w, err)
	// 	return
	// }

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Build the filter to match communities with subscriptionCreatedBy equal to user_id
	filter := bson.M{"community.subscriptionCreatedBy": userID}

	// Fetch the paginated list of communities
	opts := options.Find().SetSkip(skip).SetLimit(limit64)
	cursor, err := c.DB.Find(ctx, filter, opts)
	if err != nil {
		config.ErrorStatus("failed to fetch communities", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	var communities []models.Community
	if err := cursor.All(ctx, &communities); err != nil {
		config.ErrorStatus("failed to decode communities", http.StatusInternalServerError, w, err)
		return
	}
	
	// OPTIMIZATION: Estimate total count based on results (skip expensive CountDocuments)
	// CountDocuments requires scanning even with index, estimate based on results
	// If we got a full page, there's likely more; otherwise this is likely all
	var totalCount int64
	if len(communities) == int(limit64) {
		totalCount = int64(len(communities)) + 1 // Indicate there might be more
	} else {
		totalCount = int64(len(communities))
	}

	// Create the paginated response
	paginatedResponse := PaginatedDataResponse{
		Page:       Page,
		TotalCount: totalCount,
		Data:       communities,
	}

	// Send the response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(paginatedResponse)
}

// CancelCommunitySubscriptionHandler cancels a user's subscription
func (c Community) CancelCommunitySubscriptionHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CommunityID string `json:"communityId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if req.CommunityID == "" {
		config.ErrorStatus("community ID is required", http.StatusBadRequest, w, nil)
		return
	}

	// Convert the community ID to a primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(req.CommunityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Retrieve the user from the database
	// comm := models.Community{}
	comm, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus(fmt.Sprint("failed to find community ", req.CommunityID), http.StatusInternalServerError, w, err)
		return
	}

	// Update the subscription in Stripe to cancel at the end of the period
	params := &stripe.SubscriptionParams{
		CancelAtPeriodEnd: stripe.Bool(true),
	}
	sub, err := subscription.Update(comm.Details.Subscription.ID, params)
	if err != nil {
		config.ErrorStatus(fmt.Sprint("Failed to cancel subscription", req.CommunityID), http.StatusInternalServerError, w, err)
		return
	}

	cancelAtTime := time.Unix(sub.CancelAt, 0)
	cancelAtPrimitive := primitive.NewDateTimeFromTime(cancelAtTime)

	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.subscription.cancelAt":  cancelAtPrimitive,
			"community.subscription.updatedAt": primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to update user subscription", http.StatusInternalServerError, w, err)
		return
	}

	// Respond with the end date of the current billing cycle
	response := struct {
		Success bool   `json:"success"`
		EndDate int64  `json:"endDate"` // Unix timestamp
		Message string `json:"message"`
	}{
		Success: true,
		EndDate: sub.CancelAt,
		Message: "Subscription will be canceled at the end of the current billing cycle.",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// FetchCommunitiesByTagHandler returns communities by tag
// Deprecated: Use FetchCommunitiesByTagHandlerV2 instead
func (c Community) FetchCommunitiesByTagHandler(w http.ResponseWriter, r *http.Request) {
	tag := mux.Vars(r)["tag"]
	if tag == "" {
		config.ErrorStatus("tag is required", http.StatusBadRequest, w, nil)
		return
	}

	// Parse pagination parameters
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 10 // Default limit
	}

	// Step 1: Fetch a large random pool of public communities that match the tag
	pipeline := mongo.Pipeline{
		{{"$match", excludeDelistedCommunitiesD(excludeDemoCommunitiesD(bson.D{
			{"community.visibility", "public"},
			{"community.tags", tag},
		}))}},
		{{"$sample", bson.D{
			{"size", 50},
		}}},
		{{"$project", bson.D{
			{"community.name", 1},
			{"_id", 1},
			{"community.tags", 1},
			{"community.imageLink", 1},
			{"community.membersCount", 1},
			{"community.subscription", 1},
			{"community.visibility", 1},
		}}},
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	cursor, err := c.DB.Aggregate(ctx, pipeline)
	if err != nil {
		config.ErrorStatus("failed to fetch communities", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	var allCommunities []models.Community
	if err := cursor.All(ctx, &allCommunities); err != nil {
		config.ErrorStatus("failed to parse communities", http.StatusInternalServerError, w, err)
		return
	}

	// Step 2: Group communities by subscription plan
	var elites, premiums, standards, basics, others []models.Community
	for _, community := range allCommunities {
		plan := community.Details.Subscription.Plan
		switch plan {
		case "elite":
			elites = append(elites, community)
		case "premium":
			premiums = append(premiums, community)
		case "standard":
			standards = append(standards, community)
		case "basic":
			basics = append(basics, community)
		default:
			others = append(others, community)
		}
	}

	// Step 3: Assemble the final prioritized list
	var finalResults []models.Community
	pickRandom := func(list []models.Community) {
		if len(list) > 0 {
			rand.Seed(time.Now().UnixNano())
			finalResults = append(finalResults, list[rand.Intn(len(list))])
		}
	}

	pickRandom(elites)
	pickRandom(premiums)
	pickRandom(standards)
	pickRandom(basics)

	// Step 4: Fill the rest randomly from others
	remainingSlots := limit - len(finalResults)
	if remainingSlots > 0 && len(others) > 0 {
		rand.Seed(time.Now().UnixNano())
		rand.Shuffle(len(others), func(i, j int) {
			others[i], others[j] = others[j], others[i]
		})
		if remainingSlots > len(others) {
			remainingSlots = len(others)
		}
		finalResults = append(finalResults, others[:remainingSlots]...)
	}

	// Step 5: Deduplicate by _id
	unique := make(map[string]bool)
	var dedupedResults []models.Community
	for _, community := range finalResults {
		id := community.ID.Hex()
		if !unique[id] {
			unique[id] = true
			dedupedResults = append(dedupedResults, community)
		}
	}

	// Step 6: Send the response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(dedupedResults)
}

// FetchCommunitiesByTagHandlerV2 returns communities by tag with pagination and optimized data
func (c Community) FetchCommunitiesByTagHandlerV2(w http.ResponseWriter, r *http.Request) {
	tag := mux.Vars(r)["tag"]
	if tag == "" {
		config.ErrorStatus("tag is required", http.StatusBadRequest, w, nil)
		return
	}

	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 10
	}

	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 0 {
		page = 0
	}
	skip := int64(page * limit)

	// Struct for decoding
	type liteCommunity struct {
		ID        primitive.ObjectID `bson:"_id"`
		Community struct {
			Name                   string   `bson:"name"`
			ImageLink              string   `bson:"imageLink"`
			MembersCount           int      `bson:"membersCount"`
			Tags                   []string `bson:"tags"`
			PromotionalText        string   `bson:"promotionalText"`
			PromotionalDescription string   `bson:"promotionalDescription"`
			Subscription           struct {
				Active bool   `bson:"active"`
				Plan   string `bson:"plan"`
			} `bson:"subscription"`
		} `bson:"community"`
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Build match stage
	matchStage := bson.D{{"community.visibility", "public"}}
	if tag != "all" {
		// Direct array matching - MongoDB will use array index efficiently
		matchStage = append(matchStage, bson.E{"community.tags", tag})
	}
	matchStage = excludeDelistedCommunitiesD(excludeDemoCommunitiesD(matchStage))

	// OPTIMIZATION: For "all" tag, skip expensive sort on large collection
	// Use _id sort instead (can use _id index) or skip sort entirely for first page
	var sortStage bson.D
	if tag == "all" && page == 0 {
		// For first page of "all", skip sort to avoid expensive operation
		// Just use natural order (or _id sort which is faster)
		sortStage = bson.D{{"_id", 1}}
	} else {
		// For other cases, sort by name for consistent pagination
		sortStage = bson.D{{"community.name", 1}}
	}

	// Aggregation pipeline with paging
	pipeline := mongo.Pipeline{
		{{"$match", matchStage}},
		{{"$sort", sortStage}},
		{{"$skip", skip}},
		{{"$limit", int64(limit)}},
		{{"$project", bson.D{
			{"_id", 1},
			{"community.name", 1},
			{"community.imageLink", 1},
			{"community.membersCount", 1},
			{"community.tags", 1},
			{"community.promotionalText", 1},
			{"community.promotionalDescription", 1},
			{"community.subscription", 1},
		}}},
	}

	// Run aggregation and count in parallel for better performance
	type aggResult struct {
		results []liteCommunity
		err     error
	}
	type countResult struct {
		total int64
		err   error
	}

	aggChan := make(chan aggResult, 1)
	countChan := make(chan countResult, 1)

	// Run aggregation (async)
	go func() {
		cursor, err := c.DB.Aggregate(ctx, pipeline)
		if err != nil {
			aggChan <- aggResult{err: err}
			return
		}
		defer cursor.Close(ctx)

		var results []liteCommunity
		if err := cursor.All(ctx, &results); err != nil {
			aggChan <- aggResult{err: err}
			return
		}
		aggChan <- aggResult{results: results}
	}()

	// Run count (async) - only if needed (skip for "all" tag to avoid expensive count)
	go func() {
		if tag == "all" && page == 0 {
			// For first page of "all", we can skip count to save time
			countChan <- countResult{total: -1} // -1 means "not calculated"
			return
		}
		countFilter := excludeDelistedCommunities(bson.M{"community.visibility": "public"})
		if tag != "all" {
			countFilter["community.tags"] = tag
		}
		countFilter = excludeDemoCommunities(countFilter)
		totalCount, err := c.DB.CountDocuments(ctx, countFilter)
		countChan <- countResult{total: totalCount, err: err}
	}()

	// Wait for aggregation to complete
	aggRes := <-aggChan
	if aggRes.err != nil {
		config.ErrorStatus("failed to fetch communities", http.StatusInternalServerError, w, aggRes.err)
		return
	}

	results := aggRes.results

	// Self-heal stored membersCount with a live count from the users
	// collection (see liveMemberCounts for why).
	ids := make([]string, 0, len(results))
	for _, item := range results {
		ids = append(ids, item.ID.Hex())
	}
	liveCounts := liveMemberCounts(ctx, c.UDB, ids)

	// Format response
	var data []map[string]interface{}
	for _, item := range results {
		membersCount := item.Community.MembersCount
		if live, ok := liveCounts[item.ID.Hex()]; ok {
			membersCount = live
		}
		data = append(data, map[string]interface{}{
			"_id":                    item.ID,
			"name":                   item.Community.Name,
			"imageLink":              item.Community.ImageLink,
			"membersCount":           membersCount,
			"tags":                   item.Community.Tags,
			"promotionalText":        item.Community.PromotionalText,
			"promotionalDescription": item.Community.PromotionalDescription,
			"subscription": map[string]interface{}{
				"active": item.Community.Subscription.Active,
				"plan":   item.Community.Subscription.Plan,
			},
		})
	}

	// Get count result
	countRes := <-countChan
	totalCount := countRes.total
	if countRes.err != nil {
		totalCount = -1 // Indicate count failed
	}

	// Return response
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"tag":        tag,
		"limit":      limit,
		"page":       page,
		"totalCount": totalCount,
		"data":       data,
	})
}

// ArchiveCommunityHandler archives a community
func (c *Community) ArchiveCommunityHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["community_id"]

	// Fetch community details
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID: "+err.Error(), http.StatusBadRequest, w, err)
		return
	}

	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("Failed to fetch community: "+err.Error(), http.StatusInternalServerError, w, err)
		return
	}

	// Write to archivedcommunities collection
	_, err = c.ADB.InsertOne(context.Background(), *community)
	if err != nil {
		config.ErrorStatus("Failed to archive community: "+err.Error(), http.StatusInternalServerError, w, err)
		return
	}

	// Delete from communities collection
	err = c.DB.DeleteOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("Failed to delete community: "+err.Error(), http.StatusInternalServerError, w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"success": true, "message": "Community archived successfully"}`))
}

// GetOnlineUsersHandler returns a list of online users in a community
func (c *Community) GetOnlineUsersHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1 // Default to page 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10 // Default limit
	}
	skip := (page - 1) * limit

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Query for users with the specified communityId and status "online" in the communities array
	filter := bson.M{
		"user.communities": bson.M{
			"$elemMatch": bson.M{
				"communityId": communityID,
				"status":      "approved",
			},
		},
		"user.isOnline": true,
	}
	opts := options.Find().SetSkip(int64(skip)).SetLimit(int64(limit))

	cursor, err := c.UDB.Find(ctx, filter, opts)
	if err != nil {
		config.ErrorStatus("Failed to fetch online users", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	var users []models.User
	if err := cursor.All(ctx, &users); err != nil {
		config.ErrorStatus("Failed to parse users", http.StatusInternalServerError, w, err)
		return
	}

	// Get the total count of online users
	total, err := c.UDB.CountDocuments(ctx, filter)
	if err != nil {
		config.ErrorStatus("Failed to count online users", http.StatusInternalServerError, w, err)
		return
	}

	// Prepare the response
	response := struct {
		Total int           `json:"total"`
		Page  int           `json:"page"`
		Users []models.User `json:"users"`
	}{
		Total: int(total),
		Page:  page,
		Users: users,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetActiveTenCodeHandler returns the active Ten-Code for a user in a community
func (c Community) GetActiveTenCodeHandler(w http.ResponseWriter, r *http.Request) {
	// Parse query parameters
	vars := mux.Vars(r)
	communityID := vars["communityId"]
	userID := r.URL.Query().Get("userId")

	if communityID == "" || userID == "" {
		config.ErrorStatus("communityId and userId are required", http.StatusBadRequest, w, fmt.Errorf("communityId and userId are required"))
		return
	}

	// Convert communityID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid communityId", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Fetch the community
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		if err == mongo.ErrNoDocuments {
			config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		} else {
			config.ErrorStatus("Failed to fetch community", http.StatusInternalServerError, w, err)
		}
		return
	}

	// Retrieve the user's tenCodeID from the members map
	memberDetails, exists := community.Details.Members[userID]
	if !exists {
		config.ErrorStatus("[GetActiveTenCodeHandler] User not found in community members", http.StatusNotFound, w, fmt.Errorf("user not found in community members"))
		return
	}
	tenCodeID := memberDetails.TenCodeID

	// No active ten-code (user is "offline") is a normal state, not an error.
	// Return 200 with null so the metrics dashboard doesn't flag the common case as a 4xx.
	if tenCodeID == "" {
		writeNullActiveTenCode(w)
		return
	}

	tenCodeIDObjectID, err := primitive.ObjectIDFromHex(tenCodeID)
	if err != nil {
		config.ErrorStatus("Invalid tenCodeId", http.StatusBadRequest, w, err)
		return
	}

	var code, description string
	for _, tenCode := range community.Details.TenCodes {
		if tenCode.ID == tenCodeIDObjectID {
			code = tenCode.Code
			description = tenCode.Description
			break
		}
	}

	if code == "" || description == "" {
		// Stale pointer (the ten-code was deleted out from under the member).
		// Treat as "no active code" for the client; log at info so it's still discoverable.
		zap.S().Infow("Active tenCodeID points at a code that no longer exists in community",
			"communityId", communityID, "userId", userID, "tenCodeId", tenCodeID)
		writeNullActiveTenCode(w)
		return
	}

	response := map[string]string{
		"code":        code,
		"description": description,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func writeNullActiveTenCode(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("null"))
}

// GetPaginatedDepartmentsHandler returns a paginated list of departments by communityId
// Supports optional templateFilter query parameter to filter by template type (e.g., "Police", "Civilian", "Dispatch")
func (c Community) GetPaginatedDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := r.URL.Query().Get("userId")
	templateFilter := r.URL.Query().Get("templateFilter") // Optional filter by template name

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1 // Default to page 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10 // Default limit
	}
	offset := (page - 1) * limit

	// Convert communityID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Fetch the community
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		return
	}

	// Sort departments based on user preferences first
	sortedDepartments := c.sortDepartmentsByUserPreferences(ctx, community.Details.Departments, userID, communityID)

	// Check if user is an administrator
	isAdmin := false
	for _, role := range community.Details.Roles {
		for _, memberID := range role.Members {
			if memberID == userID {
				for _, perm := range role.Permissions {
					if perm.Name == "administrator" && perm.Enabled {
						isAdmin = true
						break
					}
				}
			}
			if isAdmin {
				break
			}
		}
		if isAdmin {
			break
		}
	}

	// Collect all template types (for filter UI) and process all departments
	templateTypesMap := make(map[string]int) // template name -> count
	var filteredDepartments []map[string]interface{}
	for _, department := range sortedDepartments {
		// Determine user's access status for this department
		// accessStatus: "approved" (can access), "pending" (request sent), "locked" (needs to request)
		accessStatus := "approved" // Default for public departments
		if department.ApprovalRequired {
			// Admins always have access
			if isAdmin {
				accessStatus = "approved"
			} else {
				accessStatus = "locked" // Default for private departments
				for _, member := range department.Members {
					if member.UserID == userID {
						if member.Status == "approved" {
							accessStatus = "approved"
						} else if member.Status == "pending" {
							accessStatus = "pending"
						}
						break
					}
				}
			}
		}

		// Track template types for filter options (before applying template filter)
		templateName := department.Template.Name
		if templateName != "" {
			templateTypesMap[templateName]++
		} else {
			templateTypesMap["Other"]++
		}

		// Apply template filter if specified
		if templateFilter != "" {
			deptTemplateName := department.Template.Name
			if deptTemplateName == "" {
				deptTemplateName = "Other"
			}
			if !strings.EqualFold(deptTemplateName, templateFilter) {
				continue
			}
		}

		// Add department with only required fields
		departmentData := map[string]interface{}{
			"_id":              department.ID,
			"name":             department.Name,
			"description":      department.Description,
			"image":            department.Image,
			"approvalRequired": department.ApprovalRequired,
			"accessStatus":     accessStatus,
		}

		// Add template name if available (legacy template system)
		if department.Template.Name != "" {
			departmentData["templateName"] = department.Template.Name
		}

		filteredDepartments = append(filteredDepartments, departmentData)
	}

	// Convert template types map to sorted slice
	var templateTypes []map[string]interface{}
	for name, count := range templateTypesMap {
		templateTypes = append(templateTypes, map[string]interface{}{
			"name":  name,
			"count": count,
		})
	}

	// Apply pagination
	start := offset
	end := offset + limit
	if start > len(filteredDepartments) {
		start = len(filteredDepartments)
	}
	if end > len(filteredDepartments) {
		end = len(filteredDepartments)
	}
	paginatedDepartments := filteredDepartments[start:end]

	// Return the response
	response := map[string]interface{}{
		"page":          page,
		"limit":         limit,
		"totalCount":    len(filteredDepartments),
		"data":          paginatedDepartments,
		"templateTypes": templateTypes,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetUserMemberDepartmentsHandler returns a paginated list of departments that the user belongs to.
// This includes public departments (approvalRequired=false) and private departments where user has "approved" status.
func (c Community) GetUserMemberDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := r.URL.Query().Get("userId")

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	offset := (page - 1) * limit

	// Convert communityID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Fetch the community
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		return
	}

	// Sort departments based on user preferences
	sortedDepartments := c.sortDepartmentsByUserPreferences(ctx, community.Details.Departments, userID, communityID)

	// Check if user is an administrator
	isAdmin := false
	for _, role := range community.Details.Roles {
		for _, memberID := range role.Members {
			if memberID == userID {
				for _, perm := range role.Permissions {
					if perm.Name == "administrator" && perm.Enabled {
						isAdmin = true
						break
					}
				}
			}
			if isAdmin {
				break
			}
		}
		if isAdmin {
			break
		}
	}

	// Filter to only departments the user is a member of
	var memberDepartments []map[string]interface{}
	for _, department := range sortedDepartments {
		isMember := false

		if !department.ApprovalRequired || isAdmin {
			// Public departments: all community members have access
			// Admins: always have access
			isMember = true
		} else {
			// Private departments: check membership
			for _, member := range department.Members {
				if member.UserID == userID && member.Status == "approved" {
					isMember = true
					break
				}
			}
		}

		if !isMember {
			continue
		}

		departmentData := map[string]interface{}{
			"_id":         department.ID,
			"name":        department.Name,
			"description": department.Description,
			"image":       department.Image,
		}

		if department.Template.Name != "" {
			departmentData["templateName"] = department.Template.Name
		}

		memberDepartments = append(memberDepartments, departmentData)
	}

	// Apply pagination
	start := offset
	end := offset + limit
	if start > len(memberDepartments) {
		start = len(memberDepartments)
	}
	if end > len(memberDepartments) {
		end = len(memberDepartments)
	}
	paginatedDepartments := memberDepartments[start:end]

	response := map[string]interface{}{
		"page":       page,
		"limit":      limit,
		"totalCount": len(memberDepartments),
		"data":       paginatedDepartments,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetNonMemberDepartmentsHandler returns a paginated list of departments that the user is not a member of
func (c Community) GetNonMemberDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := r.URL.Query().Get("userId")

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1 // Default to page 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10 // Default limit
	}
	offset := (page - 1) * limit

	// Convert communityID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// OPTIMIZATION: Use aggregation to filter departments in MongoDB instead of loading entire community
	// This avoids loading huge community documents with many departments/members
	// Note: Details field is mapped to "community" in BSON
	pipeline := mongo.Pipeline{
		{{"$match", bson.M{"_id": cID}}},
		{{"$unwind", "$community.departments"}},
		{{"$match", bson.M{
			"community.departments.approvalRequired": true,
			"$or": []bson.M{
				{"community.departments.members": bson.M{"$exists": false}},
				{"community.departments.members": bson.M{"$size": 0}},
				{"community.departments.members": bson.M{
					"$not": bson.M{
						"$elemMatch": bson.M{
							"userID": userID,
							"status": "approved",
						},
					},
				}},
			},
		}}},
		{{"$project", bson.M{
			"_id":              "$community.departments._id",
			"name":             "$community.departments.name",
			"description":      "$community.departments.description",
			"image":            "$community.departments.image",
			"approvalRequired": "$community.departments.approvalRequired",
			"templateName":     "$community.departments.template.name",
		}}},
	}

	cursor, err := c.DB.Aggregate(ctx, pipeline)
	if err != nil {
		config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		return
	}
	defer cursor.Close(ctx)

	var filteredDepartments []map[string]interface{}
	if err = cursor.All(ctx, &filteredDepartments); err != nil {
		config.ErrorStatus("Failed to fetch departments", http.StatusInternalServerError, w, err)
		return
	}

	// Apply pagination
	start := offset
	end := offset + limit
	if start > len(filteredDepartments) {
		start = len(filteredDepartments)
	}
	if end > len(filteredDepartments) {
		end = len(filteredDepartments)
	}
	paginatedDepartments := filteredDepartments[start:end]

	// Return the response
	response := map[string]interface{}{
		"page":       page,
		"limit":      limit,
		"totalCount": len(filteredDepartments),
		"data":       paginatedDepartments,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetPaginatedAllDepartmentsHandler returns a paginated list of all departments by communityId
func (c Community) GetPaginatedAllDepartmentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	userID := r.URL.Query().Get("userId")

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1 // Default to page 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10 // Default limit
	}
	offset := (page - 1) * limit

	// Convert communityID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("Invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Fetch the community
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("Community not found", http.StatusNotFound, w, err)
		return
	}

	// Sort departments based on user preferences first
	sortedDepartments := c.sortDepartmentsByUserPreferences(ctx, community.Details.Departments, userID, communityID)

	// Filter departments
	var filteredDepartments []map[string]interface{}
	for _, department := range sortedDepartments {
		if department.ApprovalRequired {
			// Check if user is not in the members list or status is not "approved"
			isMember := false
			for _, member := range department.Members {
				if member.UserID == userID && member.Status == "approved" {
					isMember = true
					break
				}
			}
			if isMember {
				continue
			}

			// Add department with only required fields
			filteredDepartments = append(filteredDepartments, map[string]interface{}{
				"_id":   department.ID,
				"name":  department.Name,
				"image": department.Image,
			})
		}
	}

	// Apply pagination
	start := offset
	end := offset + limit
	if start > len(filteredDepartments) {
		start = len(filteredDepartments)
	}
	if end > len(filteredDepartments) {
		end = len(filteredDepartments)
	}
	paginatedDepartments := filteredDepartments[start:end]

	// Return the response
	response := map[string]interface{}{
		"page":       page,
		"limit":      limit,
		"totalCount": len(filteredDepartments),
		"data":       paginatedDepartments,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// FetchBannedUsersHandlerV2 returns paginated banned users of a community with populated user details
func (c Community) FetchBannedUsersHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent abuse
	}

	// Convert the community ID to primitive.ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("failed to get objectID from Hex", http.StatusBadRequest, w, err)
		return
	}

	// Find the community by ID
	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community by ID", http.StatusNotFound, w, err)
		return
	}

	// Get the list of banned user IDs
	banList := community.Details.BanList

	// Calculate pagination
	totalBannedUsers := len(banList)
	offset := (page - 1) * limit
	end := offset + limit
	if end > totalBannedUsers {
		end = totalBannedUsers
	}
	if offset >= totalBannedUsers {
		// Return empty result for pages beyond available data
		response := map[string]interface{}{
			"bannedUsers": []interface{}{},
			"pagination": map[string]interface{}{
				"currentPage": page,
				"totalPages":  (totalBannedUsers + limit - 1) / limit,
				"totalCount":  totalBannedUsers,
				"hasNextPage": false,
				"hasPrevPage": page > 1,
			},
		}
		responseBytes, _ := json.Marshal(response)
		w.WriteHeader(http.StatusOK)
		w.Write(responseBytes)
		return
	}

	// Get paginated banned user IDs
	paginatedBanList := banList[offset:end]

	// Convert paginated banList to a slice of primitive.ObjectID
	var objectIDs []primitive.ObjectID
	for _, id := range paginatedBanList {
		objID, err := primitive.ObjectIDFromHex(id)
		if err != nil {
			// Skip invalid ObjectIDs
			continue
		}
		objectIDs = append(objectIDs, objID)
	}

	if len(objectIDs) == 0 {
		// Return empty result if no valid ObjectIDs
		response := map[string]interface{}{
			"bannedUsers": []interface{}{},
			"pagination": map[string]interface{}{
				"currentPage": page,
				"totalPages":  (totalBannedUsers + limit - 1) / limit,
				"totalCount":  totalBannedUsers,
				"hasNextPage": page < (totalBannedUsers+limit-1)/limit,
				"hasPrevPage": page > 1,
			},
		}
		responseBytes, _ := json.Marshal(response)
		w.WriteHeader(http.StatusOK)
		w.Write(responseBytes)
		return
	}

	// Find the banned users
	userFilter := bson.M{"_id": bson.M{"$in": objectIDs}}
	cursor, err := c.UDB.Find(context.Background(), userFilter)
	if err != nil {
		config.ErrorStatus("failed to get banned users", http.StatusInternalServerError, w, err)
		return
	}

	defer cursor.Close(context.Background())

	var bannedUsers []models.User
	if err = cursor.All(context.Background(), &bannedUsers); err != nil {
		config.ErrorStatus("failed to decode users", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each banned user
	var populatedBannedUsers []map[string]interface{}
	for _, user := range bannedUsers {
		// Check if user is verified (has active premium or premium+ subscription)
		isVerified := false
		if user.Details.Subscription.Active && (user.Details.Subscription.Plan == "premium" || user.Details.Subscription.Plan == "premium_plus") {
			isVerified = true
		}

		// Create banned user object with required fields
		bannedUser := map[string]interface{}{
			"id":             user.ID,
			"username":       user.Details.Username,
			"profilePicture": user.Details.ProfilePicture,
			"callSign":       user.Details.CallSign,
			"isVerified":     isVerified,
		}

		populatedBannedUsers = append(populatedBannedUsers, bannedUser)
	}

	// Calculate pagination info
	totalPages := (totalBannedUsers + limit - 1) / limit
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	// Build response
	response := map[string]interface{}{
		"bannedUsers": populatedBannedUsers,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalBannedUsers,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
		},
	}

	responseBytes, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(responseBytes)
}

// ensureCommunityMembership makes user an approved member of communityID,
// promoting an existing non-approved entry rather than adding a second one.
//
// Membership is read from user.communities[].status, not from the community's
// members map (see the note on Community.Details.Members), so this is the write
// that actually makes someone a member. Returns whether anything changed, which
// is useful for audit; callers that treat this as best-effort can ignore it.
//
// community.membersCount is the number of approved members, so whenever this
// creates or promotes an approved entry it also bumps the stored count. Every
// caller (owner heal, V1 heal, ownership transfer) goes through here, which
// keeps that bookkeeping in one place. cdb may be nil to skip the count.
func ensureCommunityMembership(ctx context.Context, udb databases.UserDatabase, cdb databases.CommunityDatabase, userID primitive.ObjectID, communityID string, user *models.User) bool {
	if !approveCommunityMembership(ctx, udb, userID, communityID, user) {
		return false
	}
	incrementMembersCount(ctx, cdb, communityID)
	return true
}

// approveCommunityMembership is the user-side write behind
// ensureCommunityMembership. It reports whether an approved entry was actually
// created or promoted: the filters only match while the entry is still missing
// or unapproved, so two requests racing to heal the same user cannot both
// report a change (and so cannot both bump membersCount).
func approveCommunityMembership(ctx context.Context, udb databases.UserDatabase, userID primitive.ObjectID, communityID string, user *models.User) bool {
	if udb == nil || user == nil {
		return false
	}
	for _, uc := range user.Details.Communities {
		if uc.CommunityID != communityID {
			continue
		}
		if uc.Status == "approved" {
			return false
		}
		// Present but pending/declined/blocked: promote it in place. Pushing a
		// second entry would leave two rows for one community, and whichever the
		// membership scan hits first decides access.
		res, err := udb.UpdateOne(ctx,
			bson.M{"_id": userID, "user.communities": bson.M{"$elemMatch": bson.M{
				"communityId": communityID,
				"status":      bson.M{"$ne": "approved"},
			}}},
			bson.M{"$set": bson.M{"user.communities.$.status": "approved"}})
		return err == nil && (res == nil || res.ModifiedCount > 0)
	}

	// No entry at all. Initialize the array first when it is missing or null, the
	// same two-step CreateCommunityHandler uses, because $push onto a null field
	// errors instead of creating an array.
	_, _ = udb.UpdateOne(ctx,
		bson.M{"_id": userID, "user.communities": nil},
		bson.M{"$set": bson.M{"user.communities": bson.A{}}})
	res, err := udb.UpdateOne(ctx,
		bson.M{"_id": userID, "user.communities.communityId": bson.M{"$ne": communityID}},
		bson.M{"$addToSet": bson.M{"user.communities": models.UserCommunity{
			ID:          primitive.NewObjectID().Hex(),
			CommunityID: communityID,
			Status:      "approved",
		}}})
	return err == nil && (res == nil || res.ModifiedCount > 0)
}

// incrementMembersCount adds one approved member to the stored
// community.membersCount. Best-effort: read paths recompute the count live, so
// a failed bump only leaves the stored value briefly stale.
func incrementMembersCount(ctx context.Context, cdb databases.CommunityDatabase, communityID string) {
	if cdb == nil {
		return
	}
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		return
	}
	if err := cdb.UpdateOne(ctx, bson.M{"_id": cID}, bson.M{"$inc": bson.M{"community.membersCount": 1}}); err != nil {
		zap.S().Warnw("failed to increment membersCount", "community_id", communityID, "error", err)
	}
}

// TransferCommunityOwnershipHandler hands a community to a new owner, who also
// receives Head Admin and an approved membership.
func (c Community) TransferCommunityOwnershipHandler(w http.ResponseWriter, r *http.Request) {
	// Get community ID from URL parameters
	communityID := mux.Vars(r)["communityId"]

	// Parse request body
	var transferRequest struct {
		CurrentUserID string `json:"currentUserId"`
		NewOwnerID    string `json:"newOwnerId"`
	}

	if err := json.NewDecoder(r.Body).Decode(&transferRequest); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Validate required fields
	if transferRequest.CurrentUserID == "" || transferRequest.NewOwnerID == "" {
		config.ErrorStatus("currentUserId and newOwnerId are required", http.StatusBadRequest, w, fmt.Errorf("missing required fields"))
		return
	}

	// Convert community ID to ObjectID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Fetch the community
	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}

	// Ownership IS the authorization for this endpoint. The owner is the
	// community's ultimate authority and can always hand it over.
	//
	// This used to carry a second gate requiring the owner to also be a member
	// of a role literally named "Head Admin" with "administrator" enabled. That
	// gate produced only false 403s: owners can rename roles (see
	// models.IsHeadAdminRole, which is why the canonical check is by permission
	// structure and never by name), and a community whose owner holds no admin
	// role at all is the legacy shape BuildCommunityBackfill repairs rather than
	// an unauthorized caller. Being the owner is already strictly stronger than
	// holding administrator, so the check gated nothing it did not already have.
	if community.Details.OwnerID != transferRequest.CurrentUserID {
		config.ErrorStatus("only the current owner can transfer ownership", http.StatusForbidden, w, fmt.Errorf("user is not the community owner"))
		return
	}

	// Validate that new owner exists
	newOwnerID, err := primitive.ObjectIDFromHex(transferRequest.NewOwnerID)
	if err != nil {
		config.ErrorStatus("invalid new owner ID", http.StatusBadRequest, w, err)
		return
	}

	// Check if new owner exists
	var newOwner models.User
	err = c.UDB.FindOne(context.Background(), bson.M{"_id": newOwnerID}).Decode(&newOwner)
	if err != nil {
		config.ErrorStatus("new owner not found", http.StatusNotFound, w, err)
		return
	}

	// Update the community with new owner
	update := bson.M{
		"$set": bson.M{
			"community.ownerID":   transferRequest.NewOwnerID,
			"community.updatedAt": primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	// Hand the admin role over along with ownership, so the new owner can
	// actually administer what they now own.
	//
	// The role is located by permission structure (models.IsHeadAdminRole), not
	// by the name "Head Admin", because owners can rename roles — matching on
	// the name silently found nothing and left the new owner locked out of their
	// own community. If the community has no admin role at all (legacy shape),
	// stamp the canonical one onto the new owner rather than transferring them
	// into a community they cannot manage.
	//
	// The whole roles array is written at once, as BuildCommunityBackfill does,
	// keeping the write atomic and avoiding positional-path pitfalls.
	if transferRequest.CurrentUserID != transferRequest.NewOwnerID {
		newRoles := append([]models.Role{}, community.Details.Roles...)

		headAdminIdx := -1
		for i := range newRoles {
			if models.IsHeadAdminRole(newRoles[i]) {
				headAdminIdx = i
				break
			}
		}

		if headAdminIdx >= 0 {
			// Drop the outgoing owner, ensure the incoming one is present.
			hasNewOwner := false
			members := make([]string, 0, len(newRoles[headAdminIdx].Members)+1)
			for _, member := range newRoles[headAdminIdx].Members {
				if member == transferRequest.CurrentUserID {
					continue
				}
				if member == transferRequest.NewOwnerID {
					hasNewOwner = true
				}
				members = append(members, member)
			}
			if !hasNewOwner {
				members = append(members, transferRequest.NewOwnerID)
			}
			newRoles[headAdminIdx].Members = members
		} else {
			newRoles = append(newRoles, models.BuildHeadAdminRole(transferRequest.NewOwnerID))
		}

		update["$set"].(bson.M)["community.roles"] = newRoles

		// The owner must be an approved member, so they cannot also be on the
		// ban list. Only pulled when present: $pull on a null banList errors.
		for _, banned := range community.Details.BanList {
			if banned == transferRequest.NewOwnerID {
				update["$pull"] = bson.M{"community.banList": transferRequest.NewOwnerID}
				break
			}
		}
	}

	// Apply the update
	err = c.DB.UpdateOne(context.Background(), bson.M{"_id": cID}, update)
	if err != nil {
		config.ErrorStatus("failed to transfer ownership", http.StatusInternalServerError, w, err)
		return
	}

	// Ensure the incoming owner is actually a member of the community they now
	// own. Nothing here required them to be one: the endpoint validated only that
	// the id belonged to a real user, so ownership could be handed to someone
	// with no user.communities entry at all.
	//
	// That entry is what membership is read from — community.Members is not a
	// reliable membership source — so without it the new owner reads as a
	// non-member everywhere, most visibly on the departments screen, and their
	// only way in is to request to join. Approving that request needs the owner
	// or a community administrator, which after the previous owner leaves is
	// nobody. The admin-console transfer (AdminTransferOwnershipHandler) has
	// always done this; the user-facing one never did.
	//
	// Best-effort: ownership has already moved and the caller is not left in a
	// half-transferred state if the membership write fails.
	ensureCommunityMembership(context.Background(), c.UDB, c.DB, newOwnerID, communityID, &newOwner)

	// Return success response
	response := map[string]interface{}{
		"message":    "Community ownership transferred successfully",
		"newOwnerId": transferRequest.NewOwnerID,
	}

	responseBytes, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(responseBytes)
}

// FetchCommunityMembersHandlerV2 returns paginated members of a community with populated user details
func (c Community) FetchCommunityMembersHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent abuse
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Find all users that belong to the community with pagination
	memberStatus := memberStatusFilter(r)
	andClauses := []bson.M{
		{"user.communities": bson.M{"$exists": true}},
		{"user.communities": bson.M{"$ne": nil}},
		{"user.communities": bson.M{
			"$elemMatch": bson.M{
				"communityId": communityID,
				"status":      memberStatus,
			},
		}},
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Optional: exclude users already in a given department, matching the v1
	// members and members/search endpoints, so an "Add Members" picker never
	// offers someone the department already has, and report who is waiting on a
	// join request to it.
	departmentRequests := map[string]string{}
	if excludeDeptID := r.URL.Query().Get("exclude_dept_id"); excludeDeptID != "" {
		membership := getDepartmentMembership(ctx, c.DB, communityID, excludeDeptID)
		departmentRequests = membership.Requests
		if len(membership.ApprovedIDs) > 0 {
			andClauses = append(andClauses, bson.M{
				"_id": bson.M{"$nin": membership.ApprovedIDs},
			})
		}
	}

	filter := bson.M{"$and": andClauses}

	// Execute CountDocuments and Find in parallel for better performance
	type findResult struct {
		users []models.User
		err   error
	}
	type countResult struct {
		total int64
		err   error
	}

	findChan := make(chan findResult, 1)
	countChan := make(chan countResult, 1)

	// Fetch users with pagination (async)
	go func() {
		findOptions := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit))
		cursor, err := c.UDB.Find(ctx, filter, findOptions)
		if err != nil {
			findChan <- findResult{err: err}
			return
		}
		defer cursor.Close(ctx)

		var users []models.User
		if err = cursor.All(ctx, &users); err != nil {
			findChan <- findResult{err: err}
			return
		}
		findChan <- findResult{users: users}
	}()

	// Count total users (async)
	go func() {
		total, err := c.UDB.CountDocuments(ctx, filter)
		countChan <- countResult{total: total, err: err}
	}()

	// Wait for both queries to complete
	findRes := <-findChan
	countRes := <-countChan

	if findRes.err != nil {
		config.ErrorStatus("failed to get users by community ID", http.StatusInternalServerError, w, findRes.err)
		return
	}

	users := findRes.users
	totalUsers := countRes.total
	if countRes.err != nil {
		// If count fails, use length of results as fallback
		totalUsers = int64(len(users))
	}

	// Populate user details for each member
	var populatedMembers []map[string]interface{}
	for _, user := range users {
		// Check if user is verified (has active premium or premium+ subscription)
		isVerified := false
		if user.Details.Subscription.Active && (user.Details.Subscription.Plan == "premium" || user.Details.Subscription.Plan == "premium_plus") {
			isVerified = true
		}

		// Create member object with required fields
		member := map[string]interface{}{
			"id":             user.ID,
			"username":       user.Details.Username,
			"profilePicture": user.Details.ProfilePicture,
			"callSign":       user.Details.CallSign,
			"isVerified":     isVerified,
		}

		populatedMembers = append(populatedMembers, member)
	}

	// Calculate pagination info
	totalPages := (totalUsers + int64(limit) - 1) / int64(limit)
	hasNextPage := page < int(totalPages)
	hasPrevPage := page > 1

	// Build response
	response := map[string]interface{}{
		"members": populatedMembers,
		// Who among these has a join request outstanding on the department the
		// caller asked to exclude, keyed by user id: "pending" or "denied".
		// Empty unless exclude_dept_id was given.
		"departmentRequests": departmentRequests,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalUsers,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
		},
	}

	responseBytes, err := json.Marshal(response)
	if err != nil {
		config.ErrorStatus("failed to marshal response", http.StatusInternalServerError, w, err)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write(responseBytes)
}

// FetchCommunityUnitsHandlerV2 returns paginated members enriched with ten-code status,
// department assignments, and department call signs — optimized for dispatch/unit management.
func (c Community) FetchCommunityUnitsHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}

	// Optional search query
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	// Optional department filter
	departmentFilter := r.URL.Query().Get("department")

	offset := (page - 1) * limit

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Fetch community data (ten codes, members map, departments) and user list in parallel
	type communityResult struct {
		community *models.Community
		err       error
	}
	type usersResult struct {
		users []models.User
		total int64
		err   error
	}

	commChan := make(chan communityResult, 1)
	usersChan := make(chan usersResult, 1)

	// Community data
	go func() {
		community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
		commChan <- communityResult{community: community, err: err}
	}()

	// Users with pagination
	go func() {
		filter := bson.M{
			"user.communities": bson.M{
				"$elemMatch": bson.M{
					"communityId": communityID,
					"status":      "approved",
				},
			},
		}

		// Add search filter if provided
		if search != "" {
			filter["$or"] = []bson.M{
				{"user.username": bson.M{"$regex": search, "$options": "i"}},
				{"user.callSign": bson.M{"$regex": search, "$options": "i"}},
			}
		}

		// Count and find in parallel
		type countRes struct {
			n   int64
			err error
		}
		type findRes struct {
			users []models.User
			err   error
		}
		cntCh := make(chan countRes, 1)
		fndCh := make(chan findRes, 1)

		go func() {
			n, err := c.UDB.CountDocuments(ctx, filter)
			cntCh <- countRes{n: n, err: err}
		}()
		go func() {
			opts := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit)).
				SetSort(bson.D{{Key: "user.username", Value: 1}})
			cursor, err := c.UDB.Find(ctx, filter, opts)
			if err != nil {
				fndCh <- findRes{err: err}
				return
			}
			defer cursor.Close(ctx)
			var users []models.User
			err = cursor.All(ctx, &users)
			fndCh <- findRes{users: users, err: err}
		}()

		cnt := <-cntCh
		fnd := <-fndCh
		if fnd.err != nil {
			usersChan <- usersResult{err: fnd.err}
			return
		}
		total := cnt.n
		if cnt.err != nil {
			total = int64(len(fnd.users))
		}
		usersChan <- usersResult{users: fnd.users, total: total}
	}()

	commRes := <-commChan
	usersRes := <-usersChan

	if commRes.err != nil {
		config.ErrorStatus("failed to get community", http.StatusNotFound, w, commRes.err)
		return
	}
	if usersRes.err != nil {
		config.ErrorStatus("failed to get members", http.StatusInternalServerError, w, usersRes.err)
		return
	}

	community := commRes.community
	membersMap := community.Details.Members
	if membersMap == nil {
		membersMap = map[string]models.MemberDetail{}
	}

	// Build department lookup: userId -> []department info
	type deptInfo struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Template string `json:"template,omitempty"`
	}
	userDeptMap := map[string][]deptInfo{}
	userDeptSeen := map[string]map[string]bool{} // userId -> set of deptIDs already added
	for _, dept := range community.Details.Departments {
		dID := dept.ID.Hex()
		for _, ms := range dept.Members {
			uid := ms.UserID
			if uid == "" {
				continue
			}
			if userDeptSeen[uid] == nil {
				userDeptSeen[uid] = map[string]bool{}
			}
			if userDeptSeen[uid][dID] {
				continue // skip duplicate membership entries
			}
			userDeptSeen[uid][dID] = true
			userDeptMap[uid] = append(userDeptMap[uid], deptInfo{
				ID:       dID,
				Name:     dept.Name,
				Template: dept.Template.Name,
			})
		}
	}

	// Build ten-code lookup
	tenCodeMap := map[string]map[string]string{}
	for _, tc := range community.Details.TenCodes {
		tenCodeMap[tc.ID.Hex()] = map[string]string{
			"id":   tc.ID.Hex(),
			"code": tc.Code,
		}
	}

	// Build enriched response
	units := []map[string]interface{}{}
	for _, user := range usersRes.users {
		uid := user.ID
		member := membersMap[uid]

		// Apply department filter if specified
		if departmentFilter != "" {
			depts := userDeptMap[uid]
			inDept := false
			for _, d := range depts {
				if d.ID == departmentFilter {
					inDept = true
					break
				}
			}
			if !inDept {
				continue
			}
		}

		// Resolve ten code
		var tenCode map[string]string
		if member.TenCodeID != "" {
			tenCode = tenCodeMap[member.TenCodeID]
		}

		// Resolve call sign: prefer active-department-specific, then any department call sign, then global
		resolvedCallSign := user.Details.CallSign
		if member.DepartmentCallSigns != nil {
			if member.ActiveDepartmentID != "" {
				if dcs, ok := member.DepartmentCallSigns[member.ActiveDepartmentID]; ok && dcs != "" {
					resolvedCallSign = dcs
				}
			}
			// If still using global and there are department call signs, use the first one found
			if resolvedCallSign == user.Details.CallSign {
				for _, dcs := range member.DepartmentCallSigns {
					if dcs != "" {
						resolvedCallSign = dcs
						break
					}
				}
			}
		}

		// Ensure active department is included in the departments list
		depts := userDeptMap[uid]
		if member.ActiveDepartmentID != "" {
			found := false
			for _, d := range depts {
				if d.ID == member.ActiveDepartmentID {
					found = true
					break
				}
			}
			if !found {
				// Look up the department info
				for _, dept := range community.Details.Departments {
					if dept.ID.Hex() == member.ActiveDepartmentID {
						depts = append(depts, deptInfo{
							ID:       dept.ID.Hex(),
							Name:     dept.Name,
							Template: dept.Template.Name,
						})
						break
					}
				}
			}
		}

		unit := map[string]interface{}{
			"id":                  uid,
			"username":            user.Details.Username,
			"profilePicture":      user.Details.ProfilePicture,
			"globalCallSign":      user.Details.CallSign,
			"resolvedCallSign":    resolvedCallSign,
			"tenCode":             tenCode,
			"activeDepartmentId":  member.ActiveDepartmentID,
			"activeDepartmentName": member.ActiveDepartmentName,
			"departmentCallSigns": member.DepartmentCallSigns,
			"departments":         depts,
		}

		units = append(units, unit)
	}

	totalPages := (usersRes.total + int64(limit) - 1) / int64(limit)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"units": units,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  usersRes.total,
			"hasNextPage": page < int(totalPages),
			"hasPrevPage": page > 1,
		},
	})
}

// FetchCommunityMembersExcludeRoleHandlerV2 fetches community members who are NOT in a specific role
func (c *Community) FetchCommunityMembersExcludeRoleHandlerV2(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]
	roleID := vars["roleId"]

	// Parse pagination parameters
	page := 1
	limit := 20
	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
			page = p
		}
	}
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	if limit > 100 {
		limit = 100
	}

	// Validate ObjectIDs
	if !primitive.IsValidObjectID(communityID) {
		http.Error(w, "Invalid community ID", http.StatusBadRequest)
		return
	}
	if !primitive.IsValidObjectID(roleID) {
		http.Error(w, "Invalid role ID", http.StatusBadRequest)
		return
	}

	ctx := r.Context()

	// Step 1: Get the role to find current members
	communityObjID, _ := primitive.ObjectIDFromHex(communityID)
	community, err := c.DB.FindOne(ctx, bson.M{"_id": communityObjID})
	if err != nil {
		if err == mongo.ErrNoDocuments {
			http.Error(w, "Community not found", http.StatusNotFound)
			return
		}
		http.Error(w, "Failed to fetch community", http.StatusInternalServerError)
		return
	}

	// Find the specific role
	var targetRole *models.Role
	for _, role := range community.Details.Roles {
		if role.ID.Hex() == roleID {
			targetRole = &role
			break
		}
	}

	if targetRole == nil {
		http.Error(w, "Role not found", http.StatusNotFound)
		return
	}

	// Step 2: Get all community members (approved status)
	communityFilter := bson.M{
		"$and": []bson.M{
			{"user.communities": bson.M{"$exists": true}},
			{"user.communities": bson.M{"$ne": nil}},
			{"user.communities": bson.M{
				"$elemMatch": bson.M{
					"communityId": communityID,
					"status":      "approved",
				},
			}},
		},
	}

	// Count total community members
	totalCount, err := c.UDB.CountDocuments(ctx, communityFilter)
	if err != nil {
		http.Error(w, "Failed to count community members", http.StatusInternalServerError)
		return
	}

	// Step 3: Get paginated community members
	skip := int64((page - 1) * limit)
	findOptions := options.Find().SetSkip(skip).SetLimit(int64(limit))

	cursor, err := c.UDB.Find(ctx, communityFilter, findOptions)
	if err != nil {
		http.Error(w, "Failed to fetch community members", http.StatusInternalServerError)
		return
	}
	defer cursor.Close(ctx)

	var users []models.User
	if err = cursor.All(ctx, &users); err != nil {
		http.Error(w, "Failed to decode users", http.StatusInternalServerError)
		return
	}

	// Step 4: Filter out users who are in the target role
	var filteredUsers []map[string]interface{}
	for _, user := range users {
		// Check if user is NOT in the target role
		isInRole := false
		for _, memberID := range targetRole.Members {
			if memberID == user.ID {
				isInRole = true
				break
			}
		}

		// Only include users NOT in the role
		if !isInRole {
			userData := map[string]interface{}{
				"id":             user.ID,
				"username":       user.Details.Username,
				"profilePicture": user.Details.ProfilePicture,
				"callSign":       user.Details.CallSign,
				"isVerified":     user.Details.Subscription.Active,
			}
			filteredUsers = append(filteredUsers, userData)
		}
	}

	// Calculate pagination info
	totalPages := int(math.Ceil(float64(totalCount) / float64(limit)))
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	response := map[string]interface{}{
		"members": filteredUsers,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalCount,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// UpdateDepartmentComponentsHandler updates the components of a department with pagination
func (c Community) UpdateDepartmentComponentsHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]
	departmentID := mux.Vars(r)["departmentId"]

	// Parse pagination parameters
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 10 // Default limit
	}
	if limit > 100 {
		limit = 100 // Max limit
	}

	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1 // Default page
	}
	skip := (page - 1) * limit

	// Parse request body for component updates
	var requestBody struct {
		Components []models.Component `json:"components"`
	}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Validate required fields
	if len(requestBody.Components) == 0 {
		config.ErrorStatus("components array is required", http.StatusBadRequest, w, fmt.Errorf("components array cannot be empty"))
		return
	}

	// Convert IDs to ObjectIDs
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}
	dID, err := primitive.ObjectIDFromHex(departmentID)
	if err != nil {
		config.ErrorStatus("invalid department ID", http.StatusBadRequest, w, err)
		return
	}

	// Use request context with timeout for database operations
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	// Find the community and department
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to find community", http.StatusNotFound, w, err)
		return
	}

	// Find the department
	var targetDepartment *models.Department
	for i, dept := range community.Details.Departments {
		if dept.ID == dID {
			targetDepartment = &community.Details.Departments[i]
			break
		}
	}

	if targetDepartment == nil {
		config.ErrorStatus("department not found", http.StatusNotFound, w, fmt.Errorf("department not found"))
		return
	}

	// Update components preserving the request array order (for drag-to-reorder)
	components := targetDepartment.Template.Components
	if components == nil {
		components = []models.Component{}
	}

	// Index existing components by ID and name for lookup
	componentByID := make(map[string]models.Component)
	for _, comp := range components {
		componentByID[comp.ID.Hex()] = comp
	}
	componentByName := make(map[string]models.Component)
	for _, comp := range components {
		if comp.Name != "" {
			componentByName[comp.Name] = comp
		}
	}

	// Build the updated array in request order to preserve drag-to-reorder
	zeroID := primitive.NilObjectID.Hex()
	updatedComponents := make([]models.Component, 0, len(requestBody.Components))
	for _, newComp := range requestBody.Components {
		idHex := newComp.ID.Hex()

		if idHex != "" && idHex != zeroID {
			// Has a valid _id — merge with existing
			if existing, exists := componentByID[idHex]; exists {
				existing.Name = newComp.Name
				existing.Enabled = newComp.Enabled
				updatedComponents = append(updatedComponents, existing)
			} else {
				updatedComponents = append(updatedComponents, newComp)
			}
		} else if newComp.Name != "" {
			// No valid _id — try to match by name
			if existing, found := componentByName[newComp.Name]; found {
				existing.Enabled = newComp.Enabled
				updatedComponents = append(updatedComponents, existing)
			} else {
				// New component — assign a new ObjectID
				newComp.ID = primitive.NewObjectID()
				updatedComponents = append(updatedComponents, newComp)
			}
		}
	}

	// Apply pagination to the updated components for response
	totalComponents := len(updatedComponents)
	startIndex := skip
	endIndex := skip + limit

	var paginatedComponents []models.Component
	if startIndex >= totalComponents {
		paginatedComponents = []models.Component{}
	} else {
		if endIndex > totalComponents {
			endIndex = totalComponents
		}
		paginatedComponents = updatedComponents[startIndex:endIndex]
	}

	// Calculate pagination metadata
	totalPages := (totalComponents + limit - 1) / limit
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	// Update the department in the database with the full components array
	filter := bson.M{"_id": cID, "community.departments._id": dID}
	update := bson.M{
		"$set": bson.M{
			"community.departments.$.template.components": updatedComponents,
			"community.departments.$.updatedAt":           primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(ctx, filter, update)
	if err != nil {
		config.ErrorStatus("failed to update department components", http.StatusInternalServerError, w, err)
		return
	}

	// Build response with pagination
	response := map[string]interface{}{
		"components": paginatedComponents,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"limit":       limit,
			"totalCount":  totalComponents,
			"totalPages":  totalPages,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// GetCommunityInviteCodesHandlerV2 returns paginated invite codes for a community with populated user details
func (c Community) GetCommunityInviteCodesHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// The outstanding codes are the keys to the community, so only someone who
	// can manage members may read them.
	community, _ := c.loadCommunityForInviteCode(w, r, communityID)
	if community == nil {
		return
	}
	if _, ok := authorizeInviteCodeAction(w, r, community); !ok {
		return
	}

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent abuse
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Find invite codes for this community
	filter := bson.M{"communityId": communityID}

	// Count total invite codes
	totalInviteCodes, err := c.IDB.CountDocuments(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to count invite codes", http.StatusInternalServerError, w, err)
		return
	}

	// Count expired invite codes
	expiredFilter := bson.M{
		"communityId": communityID,
		"expiresAt":   bson.M{"$lt": time.Now(), "$ne": nil},
	}
	expiredCount, err := c.IDB.CountDocuments(context.Background(), expiredFilter)
	if err != nil {
		// Don't fail the request, just set to 0
		expiredCount = 0
	}

	// Fetch invite codes with pagination
	options := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit)).SetSort(bson.D{{"createdAt", -1}})
	inviteCodes, err := c.IDB.Find(context.Background(), filter, options)
	if err != nil {
		config.ErrorStatus("failed to get invite codes", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each invite code
	var populatedInviteCodes []map[string]interface{}
	for _, inviteCode := range inviteCodes {
		// Get user details for createdBy
		var createdByUser map[string]interface{}
		if inviteCode.CreatedBy != "" {
			userObjID, err := primitive.ObjectIDFromHex(inviteCode.CreatedBy)
			if err == nil {
				var user models.User
				err = c.UDB.FindOne(context.Background(), bson.M{"_id": userObjID}).Decode(&user)
				if err == nil {
					// Who made the code, by name. An address is not part of
					// that answer, so it stays out of the response.
					createdByUser = map[string]interface{}{
						"id":       user.ID,
						"username": user.Details.Username,
					}
				}
			}
		}

		// Build the populated invite code
		populatedInviteCode := map[string]interface{}{
			"_id":           inviteCode.ID,
			"code":          inviteCode.Code,
			"communityId":   inviteCode.CommunityID,
			"expiresAt":     inviteCode.ExpiresAt,
			"maxUses":       inviteCode.MaxUses,
			"remainingUses": inviteCode.RemainingUses,
			"uses":          inviteCode.Uses,
			"createdBy":     inviteCode.CreatedBy,
			"createdByUser": createdByUser,
			"createdAt":     inviteCode.CreatedAt,
		}

		populatedInviteCodes = append(populatedInviteCodes, populatedInviteCode)
	}

	// Calculate pagination metadata
	totalPages := int((totalInviteCodes + int64(limit) - 1) / int64(limit))
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	// Build response
	response := map[string]interface{}{
		"inviteCodes":  populatedInviteCodes,
		"expiredCount": expiredCount,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalInviteCodes,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
			"limit":       limit,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// DeleteInviteCodeHandler deletes an invite code by ID
func (c Community) DeleteInviteCodeHandler(w http.ResponseWriter, r *http.Request) {
	inviteCodeID := mux.Vars(r)["inviteCodeId"]

	// Convert string ID to ObjectID
	objID, err := primitive.ObjectIDFromHex(inviteCodeID)
	if err != nil {
		config.ErrorStatus("invalid invite code ID", http.StatusBadRequest, w, err)
		return
	}

	// The code says which community it belongs to, and that community says who
	// is allowed to revoke it: only someone who can manage its members.
	inviteCode, err := c.IDB.FindOne(context.Background(), bson.M{"_id": objID})
	if err != nil {
		config.InfoStatus("invite code not found", http.StatusNotFound, w, err)
		return
	}
	community, communityObjID := c.loadCommunityForInviteCode(w, r, inviteCode.CommunityID)
	if community == nil {
		return
	}
	actorID, ok := authorizeInviteCodeAction(w, r, community)
	if !ok {
		return
	}

	// Delete the invite code
	err = c.IDB.DeleteOne(context.Background(), bson.M{"_id": objID})
	if err != nil {
		config.ErrorStatus("failed to delete invite code", http.StatusInternalServerError, w, err)
		return
	}

	// Remove the invite code ID from the community's inviteCodeIds array
	c.DB.UpdateOne(
		context.Background(),
		bson.M{"_id": communityObjID},
		bson.M{"$pull": bson.M{"community.inviteCodeIds": inviteCodeID}},
	)

	// Audit log
	logAudit(c.ALDB, communityObjID, "invite.deleted", "invite", actorID, resolveActorName(c.UDB, actorID), inviteCodeID, inviteCode.Code, nil)

	// Return success response
	response := map[string]interface{}{
		"success": true,
		"message": "Invite code deleted successfully",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// DeleteExpiredInviteCodesHandler bulk deletes all expired invite codes for a community
func (c Community) DeleteExpiredInviteCodesHandler(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Clearing out codes is managing who can get in, so the caller needs to be
	// someone who can manage members.
	community, communityObjID := c.loadCommunityForInviteCode(w, r, communityID)
	if community == nil {
		return
	}
	if _, ok := authorizeInviteCodeAction(w, r, community); !ok {
		return
	}

	// Find all expired invite codes for this community
	now := time.Now()
	filter := bson.M{
		"communityId": communityID,
		"expiresAt":   bson.M{"$lt": now, "$ne": nil},
	}

	// Get the IDs of expired invite codes first (for updating community)
	expiredCodes, err := c.IDB.Find(context.Background(), filter, nil)
	if err != nil {
		config.ErrorStatus("failed to find expired invite codes", http.StatusInternalServerError, w, err)
		return
	}

	if len(expiredCodes) == 0 {
		response := map[string]interface{}{
			"success":      true,
			"deletedCount": 0,
			"message":      "No expired invite codes found",
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		return
	}

	// Collect the IDs to remove from community
	var expiredCodeIDs []string
	for _, code := range expiredCodes {
		expiredCodeIDs = append(expiredCodeIDs, code.ID.Hex())
	}

	// Delete all expired invite codes
	deleteResult, err := c.IDB.DeleteMany(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to delete expired invite codes", http.StatusInternalServerError, w, err)
		return
	}

	// Remove the expired invite code IDs from the community's inviteCodeIds array
	c.DB.UpdateOne(
		context.Background(),
		bson.M{"_id": communityObjID},
		bson.M{"$pull": bson.M{"community.inviteCodeIds": bson.M{"$in": expiredCodeIDs}}},
	)

	// Return success response
	response := map[string]interface{}{
		"success":      true,
		"deletedCount": deleteResult,
		"message":      "Expired invite codes deleted successfully",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetCommunityCiviliansHandlerV2 returns paginated civilians for a community
func (c Community) GetCommunityCiviliansHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent abuse
	}

	// Calculate the offset for pagination
	offset := (page - 1) * limit

	// Find civilians for this community
	filter := communityRecordFilter("civilian", communityID, r.URL.Query().Get("q"))

	// Count total civilians
	totalCivilians, err := c.CDB.CountDocuments(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to count civilians", http.StatusInternalServerError, w, err)
		return
	}

	// Fetch civilians with pagination
	options := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit)).SetSort(bson.D{{"civilian.createdAt", -1}})
	civilians, err := c.CDB.Find(context.Background(), filter, options)
	if err != nil {
		config.ErrorStatus("failed to get civilians", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each civilian
	var populatedCivilians []map[string]interface{}
	for _, civilian := range civilians {
		// Get user details for userID
		var userDetails map[string]interface{}
		if civilian.Details.UserID != "" {
			userObjID, err := primitive.ObjectIDFromHex(civilian.Details.UserID)
			if err == nil {
				var user models.User
				err = c.UDB.FindOne(context.Background(), bson.M{"_id": userObjID}).Decode(&user)
				if err == nil {
					userDetails = map[string]interface{}{
						"id":       user.ID,
						"username": user.Details.Username,
					}
				}
			}
		}

		// Build the populated civilian
		populatedCivilian := map[string]interface{}{
			"_id":      civilian.ID,
			"civilian": civilian.Details,
			"user":     userDetails,
			"__v":      civilian.Version,
		}

		populatedCivilians = append(populatedCivilians, populatedCivilian)
	}

	// Calculate pagination metadata
	totalPages := int((totalCivilians + int64(limit) - 1) / int64(limit))
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	// Build response
	response := map[string]interface{}{
		"civilians": populatedCivilians,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalCivilians,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
			"limit":       limit,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetCommunityVehiclesHandlerV2 returns paginated vehicles for a community
func (c Community) GetCommunityVehiclesHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	offset := (page - 1) * limit

	filter := communityRecordFilter("vehicle", communityID, r.URL.Query().Get("q"))

	totalVehicles, err := c.VDB.CountDocuments(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to count vehicles", http.StatusInternalServerError, w, err)
		return
	}

	opts := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit)).SetSort(bson.D{{"vehicle.createdAt", -1}})
	vehicles, err := c.VDB.Find(context.Background(), filter, opts)
	if err != nil {
		config.ErrorStatus("failed to get vehicles", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each vehicle
	var populatedVehicles []map[string]interface{}
	for _, vehicle := range vehicles {
		var userDetails map[string]interface{}
		if vehicle.Details.UserID != "" {
			userObjID, err := primitive.ObjectIDFromHex(vehicle.Details.UserID)
			if err == nil {
				var user models.User
				err = c.UDB.FindOne(context.Background(), bson.M{"_id": userObjID}).Decode(&user)
				if err == nil {
					userDetails = map[string]interface{}{
						"id":       user.ID,
						"username": user.Details.Username,
						"email":    user.Details.Email,
					}
				}
			}
		}

		populatedVehicle := map[string]interface{}{
			"_id":     vehicle.ID,
			"vehicle": vehicle.Details,
			"user":    userDetails,
			"__v":     vehicle.Version,
		}
		populatedVehicles = append(populatedVehicles, populatedVehicle)
	}

	totalPages := int((totalVehicles + int64(limit) - 1) / int64(limit))
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	response := map[string]interface{}{
		"vehicles": populatedVehicles,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalVehicles,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
			"limit":       limit,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetCommunityFirearmsHandlerV2 returns paginated firearms for a community
func (c Community) GetCommunityFirearmsHandlerV2(w http.ResponseWriter, r *http.Request) {
	communityID := mux.Vars(r)["communityId"]

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	offset := (page - 1) * limit

	filter := communityRecordFilter("firearm", communityID, r.URL.Query().Get("q"))

	totalFirearms, err := c.FDB.CountDocuments(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to count firearms", http.StatusInternalServerError, w, err)
		return
	}

	opts := options.Find().SetSkip(int64(offset)).SetLimit(int64(limit)).SetSort(bson.D{{"firearm.createdAt", -1}})
	firearms, err := c.FDB.Find(context.Background(), filter, opts)
	if err != nil {
		config.ErrorStatus("failed to get firearms", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each firearm
	var populatedFirearms []map[string]interface{}
	for _, firearm := range firearms {
		var userDetails map[string]interface{}
		if firearm.Details.UserID != "" {
			userObjID, err := primitive.ObjectIDFromHex(firearm.Details.UserID)
			if err == nil {
				var user models.User
				err = c.UDB.FindOne(context.Background(), bson.M{"_id": userObjID}).Decode(&user)
				if err == nil {
					userDetails = map[string]interface{}{
						"id":       user.ID,
						"username": user.Details.Username,
						"email":    user.Details.Email,
					}
				}
			}
		}

		populatedFirearm := map[string]interface{}{
			"_id":     firearm.ID,
			"firearm": firearm.Details,
			"user":    userDetails,
			"__v":     firearm.Version,
		}
		populatedFirearms = append(populatedFirearms, populatedFirearm)
	}

	totalPages := int((totalFirearms + int64(limit) - 1) / int64(limit))
	hasNextPage := page < totalPages
	hasPrevPage := page > 1

	response := map[string]interface{}{
		"firearms": populatedFirearms,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalFirearms,
			"hasNextPage": hasNextPage,
			"hasPrevPage": hasPrevPage,
			"limit":       limit,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// SearchCommunityMembersHandler searches for community members by callSign or username
func (c *Community) SearchCommunityMembersHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Get search query parameter
	query := r.URL.Query().Get("q")
	if query == "" {
		config.ErrorStatus("query param q is required", http.StatusBadRequest, w, fmt.Errorf("q parameter is required"))
		return
	}

	// Parse pagination parameters
	page := 1
	limit := 10 // Default limit as requested
	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
			page = p
		}
	}
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	// Cap limit at 100 to prevent abuse
	if limit > 100 {
		limit = 100
	}

	// Validate community ID
	if !primitive.IsValidObjectID(communityID) {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, fmt.Errorf("invalid community ID format"))
		return
	}

	ctx := r.Context()

	// Build the complex search filter
	// We need to find users who:
	// 1. Have the community in their communities array with status "approved"
	// 2. Match the search query in their callSign or username
	//
	// Substring match (no leading anchor) so e.g. "whit" finds "OperatorWhit"
	// as well as "Whitman" — matches user expectations from messengers like
	// Discord/Slack. Case-insensitive, regex.QuoteMeta'd to neutralize regex
	// metacharacters in user input.
	escapedQuery := regexp.QuoteMeta(query)
	searchCondition := bson.M{
		"$or": []bson.M{
			{"user.callSign": bson.M{"$regex": escapedQuery, "$options": "i"}},
			{"user.username": bson.M{"$regex": escapedQuery, "$options": "i"}},
		},
	}

	memberStatus := memberStatusFilter(r)
	andClauses := []bson.M{
		// Members of the community in the requested state, approved by default
		{
			"user.communities": bson.M{
				"$elemMatch": bson.M{
					"communityId": communityID,
					"status":      memberStatus,
				},
			},
		},
		// User must match the search query
		searchCondition,
	}

	// Optional: exclude users already in a given department so callers like
	// the mobile "Add Members" screen don't have to filter client-side and
	// shrink each page below the requested limit, and report who is waiting on
	// a join request to it.
	departmentRequests := map[string]string{}
	if excludeDeptID := r.URL.Query().Get("exclude_dept_id"); excludeDeptID != "" {
		membership := getDepartmentMembership(ctx, c.DB, communityID, excludeDeptID)
		departmentRequests = membership.Requests
		if len(membership.ApprovedIDs) > 0 {
			andClauses = append(andClauses, bson.M{
				"_id": bson.M{"$nin": membership.ApprovedIDs},
			})
		}
	}

	filter := bson.M{"$and": andClauses}

	// Count total matching users
	totalCount, err := c.UDB.CountDocuments(ctx, filter)
	if err != nil {
		config.ErrorStatus("failed to count community members", http.StatusInternalServerError, w, err)
		return
	}

	// Calculate pagination
	skip := int64((page - 1) * limit)
	totalPages := int(math.Ceil(float64(totalCount) / float64(limit)))

	// Fetch paginated results
	findOptions := options.Find().
		SetSkip(skip).
		SetLimit(int64(limit)).
		SetSort(bson.M{"user.name": 1})

	cursor, err := c.UDB.Find(ctx, filter, findOptions)
	if err != nil {
		config.ErrorStatus("failed to search community members", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	var users []models.User
	if err = cursor.All(ctx, &users); err != nil {
		config.ErrorStatus("failed to decode users", http.StatusInternalServerError, w, err)
		return
	}

	// Populate user details for each member (same structure as FetchCommunityMembersHandlerV2)
	var populatedMembers []map[string]interface{}
	for _, user := range users {
		// Check if user is verified (has active premium or premium+ subscription)
		isVerified := false
		if user.Details.Subscription.Active && (user.Details.Subscription.Plan == "premium" || user.Details.Subscription.Plan == "premium_plus") {
			isVerified = true
		}

		// Create member object with required fields
		member := map[string]interface{}{
			"id":             user.ID,
			"username":       user.Details.Username,
			"profilePicture": user.Details.ProfilePicture,
			"callSign":       user.Details.CallSign,
			"isVerified":     isVerified,
		}

		populatedMembers = append(populatedMembers, member)
	}

	// Build response
	response := map[string]interface{}{
		"members": populatedMembers,
		// Who among these has a join request outstanding on the department the
		// caller asked to exclude, keyed by user id: "pending" or "denied".
		// Empty unless exclude_dept_id was given.
		"departmentRequests": departmentRequests,
		"pagination": map[string]interface{}{
			"currentPage": page,
			"totalPages":  totalPages,
			"totalCount":  totalCount,
			"hasNextPage": page < totalPages,
			"hasPrevPage": page > 1,
			"limit":       limit,
		},
		"query": query,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		config.ErrorStatus("failed to encode response", http.StatusInternalServerError, w, err)
		return
	}
}

// CreatePanicAlertHandler creates a new panic alert for a user in a community
func (c Community) CreatePanicAlertHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Parse community ID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Parse request body
	var request struct {
		UserID         string `json:"userId"`
		Username       string `json:"username"`
		CallSign       string `json:"callSign"`
		DepartmentType string `json:"departmentType"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	// Validate required fields (callSign is optional — not all users set one)
	if request.UserID == "" || request.Username == "" || request.DepartmentType == "" {
		config.ErrorStatus("userId, username, and departmentType are required", http.StatusBadRequest, w, fmt.Errorf("missing required fields"))
		return
	}

	// Reject banned users. Load the community once (also reused for the panic
	// sound URL below) and block if the acting user is on the ban list — a
	// banned user's client can otherwise keep spamming panic alerts.
	comm, cErr := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if cErr != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, cErr)
		return
	}
	if rejectIfBanned(w, r, comm, request.UserID, "triggering a panic alert") {
		return
	}

	// Generate unique alert ID
	alertID := primitive.NewObjectID().Hex()

	// Create panic alert
	panicAlert := models.PanicAlert{
		AlertID:        alertID,
		UserID:         request.UserID,
		Username:       request.Username,
		CallSign:       request.CallSign,
		DepartmentType: request.DepartmentType,
		CommunityID:    communityID,
		TriggeredAt:    primitive.NewDateTimeFromTime(time.Now()),
		Status:         "active",
		ClearedBy:      nil,
		ClearedAt:      nil,
	}

	// Ensure activePanicAlerts is initialized as an array (not null) for new communities
	initFilter := bson.M{"_id": cID, "community.activePanicAlerts": nil}
	initUpdate := bson.M{"$set": bson.M{"community.activePanicAlerts": bson.A{}}}
	_ = c.DB.UpdateOne(context.Background(), initFilter, initUpdate)

	// Add panic alert to community
	filter := bson.M{"_id": cID}
	update := bson.M{
		"$push": bson.M{
			"community.activePanicAlerts": panicAlert,
		},
		"$set": bson.M{
			"community.updatedAt": primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to create panic alert", http.StatusInternalServerError, w, err)
		return
	}

	// Resolve custom panic sound URL (community already loaded above)
	var panicSoundUrl string
	if key := comm.Details.DefaultPanicSound; key != "" {
		for _, s := range comm.Details.CustomToneSounds {
			if s.Key == key {
				panicSoundUrl = s.URL
				break
			}
		}
	}

	// Broadcast panic alert created event to all connected users
	panicData := map[string]interface{}{
		"alertId":        alertID,
		"userId":         request.UserID,
		"username":       request.Username,
		"callSign":       request.CallSign,
		"departmentType": request.DepartmentType,
		"communityId":    communityID,
		"triggeredAt":    panicAlert.TriggeredAt,
		"action":         "created",
	}
	if panicSoundUrl != "" {
		panicData["panicSoundUrl"] = panicSoundUrl
	}

	zap.S().Infof("PANIC ALERT CREATED - About to broadcast socket events for alertId: %s, userId: %s", alertID, request.UserID)
	broadcastPanicAlertEvent("panic_alert_created", panicData)

	// Also emit a generic alert event in case frontend is listening for that
	broadcastPanicAlertEvent("alert", map[string]interface{}{
		"type":           "panic",
		"action":         "created",
		"alertId":        alertID,
		"userId":         request.UserID,
		"username":       request.Username,
		"callSign":       request.CallSign,
		"departmentType": request.DepartmentType,
		"communityId":    communityID,
		"triggeredAt":    panicAlert.TriggeredAt,
	})
	zap.S().Infof("PANIC ALERT CREATED - Socket events broadcast completed for alertId: %s", alertID)

	// Send push notifications to non-civilian community members (async to avoid blocking response)
	go c.sendPanicPushNotifications(cID, communityID, request.UserID, request.Username, request.CallSign, "created", alertID)

	// Notify Node.js server to broadcast via Socket.IO (for web dashboard updates from mobile)
	go c.notifyNodeServerPanic("panic_created", panicData)

	// Response
	response := map[string]interface{}{
		"success": true,
		"alertId": alertID,
		"message": "Panic alert created successfully",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// GetPanicAlertsHandler retrieves panic alerts for a community
func (c Community) GetPanicAlertsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Parse community ID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Get status filter from query parameter
	status := r.URL.Query().Get("status")

	// Get community
	filter := bson.M{"_id": cID}
	community, err := c.DB.FindOne(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to get community", http.StatusNotFound, w, err)
		return
	}

	// Filter alerts by status if specified
	var filteredAlerts []models.PanicAlert
	for _, alert := range community.Details.ActivePanicAlerts {
		if status == "" || alert.Status == status {
			filteredAlerts = append(filteredAlerts, alert)
		}
	}

	// Response
	response := map[string]interface{}{
		"success": true,
		"alerts":  filteredAlerts,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// ClearPanicAlertHandler clears a specific panic alert
func (c Community) ClearPanicAlertHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]
	alertID := vars["alertId"]

	// Parse community ID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Parse request body
	var request struct {
		ClearedBy string `json:"clearedBy"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if request.ClearedBy == "" {
		config.ErrorStatus("clearedBy is required", http.StatusBadRequest, w, fmt.Errorf("clearedBy is required"))
		return
	}

	// Get the userId from the alert before clearing it
	var alertUserId string
	filter := bson.M{"_id": cID, "community.activePanicAlerts.alertId": alertID}
	community, err := c.DB.FindOne(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to find panic alert", http.StatusNotFound, w, err)
		return
	}

	// Find the alert and get its userId
	for _, alert := range community.Details.ActivePanicAlerts {
		if alert.AlertID == alertID {
			alertUserId = alert.UserID
			break
		}
	}

	// Update the specific panic alert
	update := bson.M{
		"$set": bson.M{
			"community.activePanicAlerts.$.status":    "cleared",
			"community.activePanicAlerts.$.clearedBy": request.ClearedBy,
			"community.activePanicAlerts.$.clearedAt": primitive.NewDateTimeFromTime(time.Now()),
			"community.updatedAt":                     primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to clear panic alert", http.StatusInternalServerError, w, err)
		return
	}

	// Broadcast panic alert cleared event to all connected users
	clearData := map[string]interface{}{
		"userId":      alertUserId,
		"communityId": communityID,
		"clearedBy":   request.ClearedBy,
		"action":      "cleared",
	}

	zap.S().Infof("PANIC ALERT CLEARED - About to broadcast socket events for alertId: %s, userId: %s", alertID, alertUserId)
	broadcastPanicAlertEvent("panic_button_cleared", clearData)

	// Also emit a generic alert event in case frontend is listening for that
	broadcastPanicAlertEvent("alert", map[string]interface{}{
		"type":        "panic",
		"action":      "cleared",
		"userId":      alertUserId,
		"communityId": communityID,
		"clearedBy":   request.ClearedBy,
	})
	zap.S().Infof("PANIC ALERT CLEARED - Socket events broadcast completed for alertId: %s", alertID)

	// Send push notifications for panic cleared (async) — skip the user who cleared it
	go c.sendPanicPushNotifications(cID, communityID, request.ClearedBy, "", "", "cleared", alertID)

	// Notify Node.js server to broadcast via Socket.IO (for web dashboard updates from mobile)
	clearData["alertId"] = alertID
	go c.notifyNodeServerPanic("panic_cleared", clearData)

	// Response
	response := map[string]interface{}{
		"success": true,
		"message": "Panic alert cleared successfully",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// ClearUserPanicAlertsHandler clears all panic alerts for a specific user
func (c Community) ClearUserPanicAlertsHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]
	userID := vars["userId"]

	// Parse community ID
	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Parse request body
	var request struct {
		ClearedBy string `json:"clearedBy"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if request.ClearedBy == "" {
		config.ErrorStatus("clearedBy is required", http.StatusBadRequest, w, fmt.Errorf("clearedBy is required"))
		return
	}

	// Get community to find user's active alerts
	filter := bson.M{"_id": cID}
	community, err := c.DB.FindOne(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to get community", http.StatusNotFound, w, err)
		return
	}

	// Find and update all active alerts for this user
	now := primitive.NewDateTimeFromTime(time.Now())
	for i, alert := range community.Details.ActivePanicAlerts {
		if alert.UserID == userID && alert.Status == "active" {
			community.Details.ActivePanicAlerts[i].Status = "cleared"
			community.Details.ActivePanicAlerts[i].ClearedBy = &request.ClearedBy
			community.Details.ActivePanicAlerts[i].ClearedAt = &now
		}
	}

	// Update community with cleared alerts
	update := bson.M{
		"$set": bson.M{
			"community.activePanicAlerts": community.Details.ActivePanicAlerts,
			"community.updatedAt":         primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to clear user panic alerts", http.StatusInternalServerError, w, err)
		return
	}

	// Broadcast panic alerts cleared event to all connected users
	clearData := map[string]interface{}{
		"userId":      userID,
		"communityId": communityID,
		"clearedBy":   request.ClearedBy,
		"action":      "cleared",
	}

	zap.S().Infof("USER PANIC ALERTS CLEARED - About to broadcast socket events for userId: %s", userID)
	broadcastPanicAlertEvent("panic_button_cleared", clearData)

	// Also emit a generic alert event in case frontend is listening for that
	broadcastPanicAlertEvent("alert", map[string]interface{}{
		"type":        "panic",
		"action":      "cleared",
		"userId":      userID,
		"communityId": communityID,
		"clearedBy":   request.ClearedBy,
	})
	zap.S().Infof("USER PANIC ALERTS CLEARED - Socket events broadcast completed for userId: %s", userID)

	// Send push notifications for panic cleared (async) — skip the user who cleared it
	go c.sendPanicPushNotifications(cID, communityID, request.ClearedBy, "", "", "cleared", "")

	// Notify Node.js server to broadcast via Socket.IO (for web dashboard updates from mobile)
	go c.notifyNodeServerPanic("panic_cleared", clearData)

	// Response
	response := map[string]interface{}{
		"success": true,
		"message": "User panic alerts cleared successfully",
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// TestPanicSocketHandler tests socket emissions for panic alerts
func (c Community) TestPanicSocketHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	// Parse community ID
	_, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	// Test socket emission
	testData := map[string]interface{}{
		"alertId":        "test-alert-123",
		"userId":         "test-user-456",
		"username":       "TestUser",
		"callSign":       "TEST01",
		"departmentType": "police",
		"communityId":    communityID,
		"action":         "test",
	}

	zap.S().Infof("TEST PANIC SOCKET - Broadcasting test socket events for community: %s", communityID)

	// Emit test events
	broadcastPanicAlertEvent("panic_alert_created", testData)
	broadcastPanicAlertEvent("alert", map[string]interface{}{
		"type":           "panic",
		"action":         "test",
		"alertId":        "test-alert-123",
		"userId":         "test-user-456",
		"username":       "TestUser",
		"callSign":       "TEST01",
		"departmentType": "police",
		"communityId":    communityID,
	})

	zap.S().Infof("TEST PANIC SOCKET - Test socket events broadcast completed for community: %s", communityID)

	// Response
	response := map[string]interface{}{
		"success": true,
		"message": "Test panic socket events sent",
		"data":    testData,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// CommunityLeaderboardHandler returns leaderboard stats for communities with pagination
// Query parameters:
//   - timeframe: "weekly", "monthly", or "allTime" (required)
//   - statType: "members", "activity", or "growth" (required)
//   - page: page number (default: 0, 0-based)
//   - limit: results per page (default: 10, max: 50)
func (c Community) CommunityLeaderboardHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Parse and validate query parameters - trim whitespace to catch empty strings
	timeframe := strings.TrimSpace(r.URL.Query().Get("timeframe"))
	statType := strings.TrimSpace(r.URL.Query().Get("statType"))

	// Check for missing required parameters - must be checked first before any processing
	var missingParams []string
	if timeframe == "" {
		missingParams = append(missingParams, "timeframe")
	}
	if statType == "" {
		missingParams = append(missingParams, "statType")
	}

	if len(missingParams) > 0 {
		errorMessage := fmt.Sprintf("Missing required query parameters: %s. Required parameters: timeframe (weekly|monthly|allTime), statType (members|activity|growth)",
			strings.Join(missingParams, ", "))

		errorResponse := map[string]interface{}{
			"success": false,
			"error": map[string]interface{}{
				"message": errorMessage,
				"code":    "MISSING_REQUIRED_PARAMETERS",
				"required": map[string]interface{}{
					"timeframe": "weekly | monthly | allTime",
					"statType":  "members | activity | growth",
				},
				"docs": "/swagger.yaml#/paths/~1api~1v2~1communities~1leaderboard",
			},
		}

		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(errorResponse); err != nil {
			zap.S().With(err).Error("Failed to encode leaderboard error response")
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		return
	}

	// Validate timeframe
	if timeframe != "weekly" && timeframe != "monthly" && timeframe != "allTime" {
		errorResponse := map[string]interface{}{
			"success": false,
			"error": map[string]interface{}{
				"message": fmt.Sprintf("Invalid timeframe value: '%s'. Must be one of: weekly, monthly, allTime", timeframe),
				"code":    "INVALID_TIMEFRAME",
				"allowed": []string{"weekly", "monthly", "allTime"},
				"docs":    "/swagger.yaml#/paths/~1api~1v2~1communities~1leaderboard",
			},
		}

		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(errorResponse)
		return
	}

	// Validate statType
	if statType != "members" && statType != "activity" && statType != "growth" {
		errorResponse := map[string]interface{}{
			"success": false,
			"error": map[string]interface{}{
				"message": fmt.Sprintf("Invalid statType value: '%s'. Must be one of: members, activity, growth", statType),
				"code":    "INVALID_STAT_TYPE",
				"allowed": []string{"members", "activity", "growth"},
				"docs":    "/swagger.yaml#/paths/~1api~1v2~1communities~1leaderboard",
			},
		}

		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(errorResponse)
		return
	}

	// NOTE: optimized members leaderboard moved after pagination/ctx initialization

	// Parse pagination parameters
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 0 {
		page = 0
	}

	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50 // Cap at 50
	}

	// Use request context with timeout for proper trace tracking and timeout handling
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	
	now := time.Now()

	// Calculate time ranges based on timeframe
	var currentStart, currentEnd, previousStart, previousEnd time.Time

	switch timeframe {
	case "weekly":
		currentEnd = now
		currentStart = now.AddDate(0, 0, -7)
		previousEnd = currentStart
		previousStart = previousEnd.AddDate(0, 0, -7)
	case "monthly":
		currentEnd = now
		currentStart = now.AddDate(0, 0, -30)
		previousEnd = currentStart
		previousStart = previousEnd.AddDate(0, 0, -30)
	case "allTime":
		currentEnd = now
		currentStart = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		previousEnd = currentStart
		previousStart = currentStart
	}

	// Fast path for statType=members using indexed aggregation + in-memory cache (top 10 only)
	if statType == "members" {
		// Only cache first page (page=0) and limit up to 10
		if page == 0 && limit <= 10 {
			cacheKey := fmt.Sprintf("leaderboard:%s:%s:%d", timeframe, statType, limit)
			leaderboardCacheMu.RLock()
			entry, ok := leaderboardCache[cacheKey]
			leaderboardCacheMu.RUnlock()
			if ok && time.Now().Before(entry.ExpiresAt) {
				response := map[string]interface{}{
					"success": true,
					"data":    entry.Data,
					"pagination": map[string]interface{}{
						"page":        page,
						"limit":       limit,
						"totalCount":  entry.TotalCount,
						"totalPages":  int(math.Ceil(float64(entry.TotalCount) / float64(limit))),
						"hasNextPage": entry.TotalCount > int64(limit),
						"hasPrevPage": false,
					},
				}
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(response)
				return
			}
		}

		// Rank by LIVE approved-member count from the users collection rather
		// than the denormalized community.membersCount. Stored counts drift
		// (sometimes severely — observed gaps in the thousands), so sorting on
		// them buries actually-large communities under ghost rankings. The
		// users collection is the source of truth.
		//
		// Pipeline: pre-filter users with at least one approved community,
		// unwind, group by communityId with $sum=1, lookup community metadata
		// scoped to public+non-pending, sort by live count, then $facet for
		// {rows, total} in one round trip. Cached top-10 for 24h hides the
		// cost; cache resets on process restart (deploy).
		approvedMatch := bson.M{"user.communities": bson.M{"$elemMatch": bson.M{"status": "approved"}}}
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: approvedMatch}},
			{{Key: "$unwind", Value: "$user.communities"}},
			{{Key: "$match", Value: bson.M{"user.communities.status": "approved"}}},
			{{Key: "$group", Value: bson.M{
				"_id":   "$user.communities.communityId",
				"count": bson.M{"$sum": 1},
			}}},
			{{Key: "$lookup", Value: bson.M{
				"from": "communities",
				"let":  bson.M{"cidStr": "$_id"},
				"pipeline": bson.A{
					bson.M{"$match": bson.M{"$expr": bson.M{"$eq": bson.A{
						"$_id",
						bson.M{"$convert": bson.M{
							"input":   "$$cidStr",
							"to":      "objectId",
							"onError": nil,
						}},
					}}}},
					bson.M{"$match": excludeDelistedCommunities(bson.M{
						"community.visibility":       "public",
						"community.pendingDeletionAt": nil,
					})},
					bson.M{"$project": bson.M{
						"name":      "$community.name",
						"imageLink": "$community.imageLink",
						"plan":      "$community.subscription.plan",
					}},
				},
				"as": "community",
			}}},
			{{Key: "$match", Value: bson.M{"community.0": bson.M{"$exists": true}}}},
			{{Key: "$unwind", Value: "$community"}},
			{{Key: "$sort", Value: bson.D{{Key: "count", Value: -1}, {Key: "_id", Value: 1}}}},
			{{Key: "$facet", Value: bson.M{
				"rows": bson.A{
					bson.M{"$skip": int64(page * limit)},
					bson.M{"$limit": int64(limit)},
				},
				"total": bson.A{
					bson.M{"$count": "total"},
				},
			}}},
		}

		cur, err := c.UDB.Aggregate(ctx, pipeline)
		if err != nil {
			config.ErrorStatus("failed to fetch leaderboard", http.StatusInternalServerError, w, err)
			return
		}
		defer cur.Close(ctx)

		var facetResults []struct {
			Rows []struct {
				ID        string `bson:"_id"`
				Count     int    `bson:"count"`
				Community struct {
					ID        primitive.ObjectID `bson:"_id"`
					Name      string             `bson:"name"`
					ImageLink string             `bson:"imageLink"`
					Plan      string             `bson:"plan"`
				} `bson:"community"`
			} `bson:"rows"`
			Total []struct {
				Total int64 `bson:"total"`
			} `bson:"total"`
		}
		if err := cur.All(ctx, &facetResults); err != nil {
			config.ErrorStatus("failed to decode leaderboard", http.StatusInternalServerError, w, err)
			return
		}

		var docs []struct {
			ID           primitive.ObjectID
			Name         string
			ImageLink    string
			MembersCount int
			Plan         string
		}
		var totalCount int64
		if len(facetResults) > 0 {
			for _, r := range facetResults[0].Rows {
				docs = append(docs, struct {
					ID           primitive.ObjectID
					Name         string
					ImageLink    string
					MembersCount int
					Plan         string
				}{
					ID:           r.Community.ID,
					Name:         r.Community.Name,
					ImageLink:    r.Community.ImageLink,
					MembersCount: r.Count,
					Plan:         r.Community.Plan,
				})
			}
			if len(facetResults[0].Total) > 0 {
				totalCount = facetResults[0].Total[0].Total
			}
		}

		// Build response data with placeholders for non-members stats to avoid heavy computation
		responseData := make([]map[string]interface{}, 0, len(docs))
		for _, d := range docs {
			item := map[string]interface{}{
				"_id":  d.ID.Hex(),
				"name": d.Name,
				"imageLink": func() interface{} {
					if d.ImageLink == "" {
						return nil
					}
					return d.ImageLink
				}(),
				"membersCount":     d.MembersCount,
				"onlineCount":      0,
				"activityScore":    0,
				"growthPercentage": 0.0,
				"subscription": map[string]interface{}{
					"plan": func() interface{} {
						if d.Plan == "" {
							return nil
						}
						return d.Plan
					}(),
				},
			}
			responseData = append(responseData, item)
		}

		// Write-through cache only for first page (top 10) to keep it fresh daily
		if page == 0 && limit <= 10 {
			cacheKey := fmt.Sprintf("leaderboard:%s:%s:%d", timeframe, statType, limit)
			leaderboardCacheMu.Lock()
			leaderboardCache[cacheKey] = leaderboardCacheEntry{
				Data:       responseData,
				TotalCount: totalCount,
				ExpiresAt:  time.Now().Add(24 * time.Hour),
			}
			leaderboardCacheMu.Unlock()
		}

		response := map[string]interface{}{
			"success": true,
			"data":    responseData,
			"pagination": map[string]interface{}{
				"page":        page,
				"limit":       limit,
				"totalCount":  totalCount,
				"totalPages":  int(math.Ceil(float64(totalCount) / float64(limit))),
				"hasNextPage": (int64((page+1)*limit) < totalCount),
				"hasPrevPage": page > 0,
			},
		}

		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(response)
		return
	}

	// Fetch all communities (we'll sort and paginate after calculating stats)
	// PERFORMANCE NOTE: This fetches ALL public communities, then does 3-4 CountDocuments per community
	// This is an N+1 query problem that can be very slow with many communities.
	// TODO: Optimize using aggregation pipelines to calculate stats in bulk
	filter := excludeDelistedCommunities(bson.M{"community.visibility": "public"})
	// Add limit and sort to prevent full collection scan - process top communities only for leaderboard
	findOpts := options.Find().
		SetLimit(500). // Process max 500 communities to prevent timeout
		SetSort(bson.M{"community.membersCount": -1}) // Prioritize larger communities
	cursor, err := c.DB.Find(ctx, filter, findOpts)
	if err != nil {
		config.ErrorStatus("failed to fetch communities", http.StatusInternalServerError, w, err)
		return
	}
	defer cursor.Close(ctx)

	// Iterate through cursor and handle decoding errors gracefully
	// Some communities may have data type mismatches, so we skip those rather than failing
	var communities []models.Community
	for cursor.Next(ctx) {
		var comm models.Community
		// Use DecodeCurrent to decode individual documents (cursor.Decode() calls All() which won't work here)
		cursorPtr := &cursor
		if err := cursorPtr.DecodeCurrent(&comm); err != nil {
			// Log the error but continue processing other communities
			zap.S().With(err).Warnf("Failed to decode community, skipping: %v", err)
			continue
		}
		communities = append(communities, comm)
	}

	// Check for cursor iteration errors
	if err := cursor.Err(); err != nil {
		zap.S().With(err).Error("Error iterating communities cursor")
		config.ErrorStatus("failed to iterate communities", http.StatusInternalServerError, w, err)
		return
	}

	// Access collections for stats calculation
	callsCollection := c.DBHelper.Collection("calls")
	reportsCollection := c.DBHelper.Collection("reports")

	// Self-heal displayed membersCount with live counts before computing
	// stats. Sort key for activity/growth statTypes is unaffected (it's the
	// activity/growth score, not member count) — this only ensures the number
	// rendered in the response column reflects reality.
	slowPathIDs := make([]string, 0, len(communities))
	for _, comm := range communities {
		slowPathIDs = append(slowPathIDs, comm.ID.Hex())
	}
	slowPathLiveCounts := liveMemberCounts(ctx, c.UDB, slowPathIDs)

	// Calculate stats for each community
	type CommunityStats struct {
		Community     models.Community
		MembersCount  int
		OnlineCount   int
		ActivityScore float64
		GrowthPercent float64
	}

	var statsList []CommunityStats

	for _, comm := range communities {
		communityID := comm.ID.Hex()
		membersCount := comm.Details.MembersCount
		if live, ok := slowPathLiveCounts[communityID]; ok {
			membersCount = live
		}
		stats := CommunityStats{
			Community:    comm,
			MembersCount: membersCount,
		}

		// Calculate online count - users with this community who are online
		onlineFilter := bson.M{
			"user.communities": bson.M{
				"$elemMatch": bson.M{
					"communityId": communityID,
					"status":      "approved",
				},
			},
			"user.isOnline": true,
		}
		onlineCount, _ := c.UDB.CountDocuments(ctx, onlineFilter)
		stats.OnlineCount = int(onlineCount)

		// Calculate activity score (calls + reports in current period)
		if timeframe != "allTime" {
			// Count calls in current period
			callFilter := bson.M{
				"call.communityID": communityID,
				"call.createdAt": bson.M{
					"$gte": currentStart,
					"$lte": currentEnd,
				},
			}
			callCount, _ := callsCollection.CountDocuments(ctx, callFilter)

			// Count reports in current period
			reportFilter := bson.M{
				"report.communityID": communityID,
				"report.createdAt": bson.M{
					"$gte": currentStart,
					"$lte": currentEnd,
				},
			}
			reportCount, _ := reportsCollection.CountDocuments(ctx, reportFilter)

			// Activity score: weighted combination of calls and reports
			// Calls worth more than reports for activity
			stats.ActivityScore = float64(callCount)*1.5 + float64(reportCount)*1.0 + float64(stats.OnlineCount)*0.5
		} else {
			// For allTime, use all calls/reports
			callFilter := bson.M{"call.communityID": communityID}
			callCount, _ := callsCollection.CountDocuments(ctx, callFilter)
			reportFilter := bson.M{"report.communityID": communityID}
			reportCount, _ := reportsCollection.CountDocuments(ctx, reportFilter)
			stats.ActivityScore = float64(callCount)*1.5 + float64(reportCount)*1.0 + float64(stats.OnlineCount)*0.5
		}

		// Calculate growth percentage
		if timeframe != "allTime" {
			// Count members/calls/reports in previous period
			var previousActivity float64

			prevCallFilter := bson.M{
				"call.communityID": communityID,
				"call.createdAt": bson.M{
					"$gte": previousStart,
					"$lt":  previousEnd,
				},
			}
			prevCallCount, _ := callsCollection.CountDocuments(ctx, prevCallFilter)

			prevReportFilter := bson.M{
				"report.communityID": communityID,
				"report.createdAt": bson.M{
					"$gte": previousStart,
					"$lt":  previousEnd,
				},
			}
			prevReportCount, _ := reportsCollection.CountDocuments(ctx, prevReportFilter)

			previousActivity = float64(prevCallCount)*1.5 + float64(prevReportCount)*1.0

			// Calculate growth percentage
			currentActivity := stats.ActivityScore
			if previousActivity > 0 {
				stats.GrowthPercent = ((currentActivity - previousActivity) / previousActivity) * 100
			} else if currentActivity > 0 {
				stats.GrowthPercent = 100.0 // 100% growth from 0
			}
		} else {
			// For allTime, growth is based on member count growth over last 30 days vs previous 30 days
			// This is simplified - in a real implementation, you'd track when users joined
			// For now, we'll use 0 growth for allTime
			stats.GrowthPercent = 0.0
		}

		statsList = append(statsList, stats)
	}

	// Sort by the requested statType
	switch statType {
	case "members":
		sort.Slice(statsList, func(i, j int) bool {
			return statsList[i].MembersCount > statsList[j].MembersCount
		})
	case "activity":
		sort.Slice(statsList, func(i, j int) bool {
			return statsList[i].ActivityScore > statsList[j].ActivityScore
		})
	case "growth":
		sort.Slice(statsList, func(i, j int) bool {
			return statsList[i].GrowthPercent > statsList[j].GrowthPercent
		})
	}

	// Apply pagination
	totalCount := len(statsList)
	skip := page * limit
	end := skip + limit

	if skip >= totalCount {
		// Return empty result
		response := map[string]interface{}{
			"success": true,
			"data":    []interface{}{},
			"pagination": map[string]interface{}{
				"page":        page,
				"limit":       limit,
				"totalCount":  totalCount,
				"totalPages":  int(math.Ceil(float64(totalCount) / float64(limit))),
				"hasNextPage": false,
				"hasPrevPage": page > 0,
			},
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(response)
		return
	}

	if end > totalCount {
		end = totalCount
	}

	paginatedStats := statsList[skip:end]

	// Build response data
	var responseData []map[string]interface{}
	for _, stats := range paginatedStats {
		comm := stats.Community
		item := map[string]interface{}{
			"_id":              comm.ID.Hex(),
			"name":             comm.Details.Name,
			"imageLink":        comm.Details.ImageLink,
			"membersCount":     stats.MembersCount,
			"onlineCount":      stats.OnlineCount,
			"activityScore":    stats.ActivityScore,
			"growthPercentage": stats.GrowthPercent,
			"subscription": map[string]interface{}{
				"plan": comm.Details.Subscription.Plan,
			},
		}

		// Handle null imageLink
		if item["imageLink"] == "" {
			item["imageLink"] = nil
		}

		responseData = append(responseData, item)
	}

	// Calculate pagination metadata
	totalPages := int(math.Ceil(float64(totalCount) / float64(limit)))
	if totalPages == 0 {
		totalPages = 1
	}

	response := map[string]interface{}{
		"success": true,
		"data":    responseData,
		"pagination": map[string]interface{}{
			"page":        page,
			"limit":       limit,
			"totalCount":  totalCount,
			"totalPages":  totalPages,
			"hasNextPage": page < (totalPages - 1),
			"hasPrevPage": page > 0,
		},
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

// notifyNodeServerPanic sends a webhook to the Node.js server to broadcast panic/signal100 events via Socket.IO.
// This enables real-time updates on web dashboards when events are triggered from mobile.
// Runs in a goroutine to avoid blocking the HTTP response.
func (c Community) notifyNodeServerPanic(eventType string, data map[string]interface{}) {
	nodeServerURL := os.Getenv("NODE_SERVER_WEBHOOK_URL")
	apiKey := os.Getenv("NODE_SERVER_API_KEY")

	if nodeServerURL == "" {
		// Not configured, skip silently
		return
	}

	communityId, _ := data["communityId"].(string)
	payload := map[string]interface{}{
		"event":       eventType,
		"communityId": communityId,
		"data":        data,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		zap.S().Errorf("Failed to marshal Node server webhook payload: %v", err)
		return
	}

	req, err := http.NewRequest("POST", nodeServerURL, bytes.NewBuffer(jsonData))
	if err != nil {
		zap.S().Errorf("Failed to create Node server webhook request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-API-Key", apiKey)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		zap.S().Errorf("Failed to send webhook to Node server: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		zap.S().Warnf("Node server webhook returned status %d for event %s", resp.StatusCode, eventType)
	}
}

// sendPanicPushNotifications sends Expo push notifications to non-civilian community members.
// This is designed to run in a goroutine to avoid blocking the HTTP response.
func (c Community) sendPanicPushNotifications(cID primitive.ObjectID, communityID, triggeringUserID, username, callSign, action, alertID string) {
	if c.PTDB == nil {
		zap.S().Warn("PushTokenDatabase not configured, skipping push notifications")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Fetch the community to get its members
	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		zap.S().Errorf("sendPanicPushNotifications: failed to fetch community %s: %v", communityID, err)
		return
	}

	// Collect non-civilian member user IDs (those with an active department)
	var targetUserIDs []string
	for userID, member := range community.Details.Members {
		// Skip the user who triggered the panic
		if userID == triggeringUserID {
			continue
		}
		// Non-civilian = has an active department assignment
		if member.ActiveDepartmentID != "" {
			targetUserIDs = append(targetUserIDs, userID)
		}
	}

	if len(targetUserIDs) == 0 {
		zap.S().Infof("sendPanicPushNotifications: no eligible members to notify in community %s", communityID)
		return
	}

	// Filter out users who have disabled panic alert notifications
	if c.UPDB != nil {
		var filteredIDs []string
		for _, uid := range targetUserIDs {
			var userPrefs models.UserPreferences
			if err := c.UPDB.FindOne(ctx, bson.M{"userId": uid}).Decode(&userPrefs); err == nil {
				p := userPrefs.NotificationPreferences
				// If prefs have been explicitly set, check them
				if p.AllNotifications || p.Friends || p.CommunityJoins || p.DepartmentJoins || p.PanicAlerts || p.General {
					if !p.AllNotifications || !p.PanicAlerts {
						continue // User opted out
					}
				}
			}
			// Default (no prefs doc or all-zero = never configured) = send
			filteredIDs = append(filteredIDs, uid)
		}
		targetUserIDs = filteredIDs
	}

	if len(targetUserIDs) == 0 {
		zap.S().Infof("sendPanicPushNotifications: all eligible members opted out of panic alerts in community %s", communityID)
		return
	}

	// Fetch push tokens for these users
	tokens, err := c.PTDB.Find(ctx, bson.M{"userId": bson.M{"$in": targetUserIDs}})
	if err != nil {
		zap.S().Errorf("sendPanicPushNotifications: failed to fetch push tokens: %v", err)
		return
	}

	if len(tokens) == 0 {
		zap.S().Infof("sendPanicPushNotifications: no push tokens found for %d eligible members", len(targetUserIDs))
		return
	}

	// Collect token strings
	var pushTokens []string
	for _, pt := range tokens {
		pushTokens = append(pushTokens, pt.Token)
	}

	// Build notification content
	var title, body string
	data := map[string]interface{}{
		"type":        "panic_alert",
		"action":      action,
		"communityId": communityID,
		"alertId":     alertID,
	}

	communityName := community.Details.Name

	// Look up the triggering user's active department name from community members
	deptName := ""
	if member, ok := community.Details.Members[triggeringUserID]; ok {
		deptName = member.ActiveDepartmentName
	}

	if action == "created" {
		title = "PANIC ALERT — " + communityName
		if deptName != "" {
			body = fmt.Sprintf("%s (%s) triggered a panic in %s!", username, callSign, deptName)
		} else {
			body = fmt.Sprintf("%s (%s) triggered a panic!", username, callSign)
		}
		data["userId"] = triggeringUserID
		data["username"] = username
		data["callSign"] = callSign
	} else {
		title = "Panic Cleared — " + communityName
		body = "A panic alert has been cleared."
	}

	// Send push notifications
	zap.S().Infof("sendPanicPushNotifications: sending %s notification to %d tokens for community %s", action, len(pushTokens), communityID)
	if err := SendExpoPushNotifications(pushTokens, title, body, data); err != nil {
		zap.S().Errorf("sendPanicPushNotifications: failed to send push notifications: %v", err)
	}
}

// GetSignal100Handler retrieves the current Signal 100 status for a community
func (c Community) GetSignal100Handler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	filter := bson.M{"_id": cID}
	community, err := c.DB.FindOne(context.Background(), filter)
	if err != nil {
		config.ErrorStatus("failed to get community", http.StatusNotFound, w, err)
		return
	}

	// If the new signal100 struct hasn't been populated yet but the old boolean is set,
	// construct a response from the boolean for backward compat
	signal100 := community.Details.Signal100
	if !signal100.Active && community.Details.ActiveSignal100 {
		signal100.Active = true
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(signal100)
}

// ActivateSignal100Handler activates Signal 100 for a community
func (c Community) ActivateSignal100Handler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	var request struct {
		UserID         string `json:"userId"`
		Username       string `json:"username"`
		CallSign       string `json:"callSign"`
		DepartmentName string `json:"departmentName"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if request.UserID == "" || request.Username == "" {
		config.ErrorStatus("userId and username are required", http.StatusBadRequest, w, fmt.Errorf("missing required fields"))
		return
	}

	// Load the community up front so we can (a) reject banned users and (b)
	// dedupe. Without the ban check a banned user's client can keep activating
	// Signal 100.
	existing, fetchErr := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if fetchErr != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, fetchErr)
		return
	}
	if rejectIfBanned(w, r, existing, request.UserID, "activating signal 100") {
		return
	}

	// Check if signal 100 is already active to avoid duplicate push notifications.
	// The website POSTs to this endpoint AND emits a socket event that also calls
	// this endpoint, so we need to guard against sending notifications twice.
	wasAlreadyActive := existing.Details.Signal100.Active || existing.Details.ActiveSignal100

	now := time.Now().UTC().Format(time.RFC3339)

	signal100 := models.Signal100Data{
		Active:                true,
		ActivatedByUserId:     request.UserID,
		ActivatedByUsername:   request.Username,
		ActivatedByCallSign:   request.CallSign,
		ActivatedByDepartment: request.DepartmentName,
		ActivatedAt:           now,
		// Clear the cleared-by fields when activating
		ClearedByUserId:   "",
		ClearedByUsername: "",
		ClearedByCallSign: "",
		ClearedAt:         "",
	}

	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.signal100":        signal100,
			"community.activeSignal100":  true,
			"community.updatedAt":        primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to activate Signal 100", http.StatusInternalServerError, w, err)
		return
	}

	// Resolve custom signal 100 sound URL (if community has one configured)
	var signal100SoundUrl string
	if comm, cErr := c.DB.FindOne(context.Background(), bson.M{"_id": cID}); cErr == nil {
		if key := comm.Details.DefaultSignal100Sound; key != "" {
			for _, s := range comm.Details.CustomToneSounds {
				if s.Key == key {
					signal100SoundUrl = s.URL
					break
				}
			}
		}
	}

	// Broadcast via WebSocket
	broadcastData := map[string]interface{}{
		"type":                  "signal_100",
		"action":                "activated",
		"communityId":           communityID,
		"activatedByUserId":     request.UserID,
		"activatedByUsername":   request.Username,
		"activatedByCallSign":   request.CallSign,
		"activatedByDepartment": request.DepartmentName,
		"activatedAt":           now,
	}
	if signal100SoundUrl != "" {
		broadcastData["signal100SoundUrl"] = signal100SoundUrl
	}
	broadcastPanicAlertEvent("signal_100_activated", broadcastData)

	zap.S().Infof("SIGNAL 100 ACTIVATED - community: %s, by: %s (%s)", communityID, request.Username, request.CallSign)

	// Only send push notifications and Node.js webhook if signal 100 was not
	// already active. This prevents duplicate notifications when the endpoint
	// is called multiple times for the same activation (e.g. website calls the
	// API directly and also emits a socket event that triggers a second call).
	if !wasAlreadyActive {
		// Send push notifications (async)
		go c.sendSignal100PushNotifications(cID, communityID, request.UserID, request.Username, request.CallSign, "activated")

		// Notify Node.js server to broadcast via Socket.IO (for web dashboard updates from mobile)
		nodeData := map[string]interface{}{
			"communityId":    communityID,
			"userId":         request.UserID,
			"username":       request.Username,
			"callSign":       request.CallSign,
			"departmentType": request.DepartmentName,
		}
		if signal100SoundUrl != "" {
			nodeData["signal100SoundUrl"] = signal100SoundUrl
		}
		go c.notifyNodeServerPanic("signal_100_activated", nodeData)
	} else {
		zap.S().Infof("SIGNAL 100 already active - skipping duplicate push notifications for community: %s", communityID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(signal100)
}

// ClearSignal100Handler clears Signal 100 for a community
func (c Community) ClearSignal100Handler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	communityID := vars["communityId"]

	cID, err := primitive.ObjectIDFromHex(communityID)
	if err != nil {
		config.ErrorStatus("invalid community ID", http.StatusBadRequest, w, err)
		return
	}

	var request struct {
		ClearedByUserId   string `json:"clearedByUserId"`
		ClearedByUsername string `json:"clearedByUsername"`
		ClearedByCallSign string `json:"clearedByCallSign"`
	}

	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		config.ErrorStatus("failed to decode request body", http.StatusBadRequest, w, err)
		return
	}

	if request.ClearedByUserId == "" || request.ClearedByUsername == "" {
		config.ErrorStatus("clearedByUserId and clearedByUsername are required", http.StatusBadRequest, w, fmt.Errorf("missing required fields"))
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// Fetch current signal100 data to preserve activation info and check if already cleared
	community, err := c.DB.FindOne(context.Background(), bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("failed to get community", http.StatusNotFound, w, err)
		return
	}

	wasActive := community.Details.Signal100.Active || community.Details.ActiveSignal100

	signal100 := community.Details.Signal100
	signal100.Active = false
	signal100.ClearedByUserId = request.ClearedByUserId
	signal100.ClearedByUsername = request.ClearedByUsername
	signal100.ClearedByCallSign = request.ClearedByCallSign
	signal100.ClearedAt = now

	filter := bson.M{"_id": cID}
	update := bson.M{
		"$set": bson.M{
			"community.signal100":        signal100,
			"community.activeSignal100":  false,
			"community.updatedAt":        primitive.NewDateTimeFromTime(time.Now()),
		},
	}

	err = c.DB.UpdateOne(context.Background(), filter, update)
	if err != nil {
		config.ErrorStatus("failed to clear Signal 100", http.StatusInternalServerError, w, err)
		return
	}

	// Broadcast via WebSocket
	broadcastData := map[string]interface{}{
		"type":              "signal_100",
		"action":            "cleared",
		"communityId":       communityID,
		"clearedByUserId":   request.ClearedByUserId,
		"clearedByUsername": request.ClearedByUsername,
		"clearedByCallSign": request.ClearedByCallSign,
		"clearedAt":         now,
	}
	broadcastPanicAlertEvent("signal_100_cleared", broadcastData)

	zap.S().Infof("SIGNAL 100 CLEARED - community: %s, by: %s (%s)", communityID, request.ClearedByUsername, request.ClearedByCallSign)

	// Only send push notifications if signal 100 was actually active.
	// Prevents duplicate "cleared" notifications from multiple callers.
	if wasActive {
		// Send push notifications (async)
		go c.sendSignal100PushNotifications(cID, communityID, request.ClearedByUserId, request.ClearedByUsername, request.ClearedByCallSign, "cleared")

		// Notify Node.js server to broadcast via Socket.IO (for web dashboard updates from mobile)
		go c.notifyNodeServerPanic("signal_100_cleared", map[string]interface{}{
			"communityId": communityID,
			"userId":      request.ClearedByUserId,
			"username":    request.ClearedByUsername,
			"callSign":    request.ClearedByCallSign,
		})
	} else {
		zap.S().Infof("SIGNAL 100 already inactive - skipping duplicate clear notifications for community: %s", communityID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(signal100)
}

// sendSignal100PushNotifications sends push notifications for Signal 100 events
func (c Community) sendSignal100PushNotifications(cID primitive.ObjectID, communityID, userId, username, callSign, action string) {
	if c.PTDB == nil {
		zap.S().Warn("PushTokenDatabase not configured, skipping Signal 100 push notifications")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	community, err := c.DB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		zap.S().Errorf("sendSignal100PushNotifications: failed to fetch community %s: %v", communityID, err)
		return
	}

	// Collect non-civilian member user IDs (exclude the triggering user)
	var targetUserIDs []string
	for userID, member := range community.Details.Members {
		if userID == userId {
			continue
		}
		if member.ActiveDepartmentID != "" {
			targetUserIDs = append(targetUserIDs, userID)
		}
	}

	if len(targetUserIDs) == 0 {
		return
	}

	// Filter out users who have disabled panic alert notifications
	if c.UPDB != nil {
		var filteredIDs []string
		for _, uid := range targetUserIDs {
			var userPrefs models.UserPreferences
			if err := c.UPDB.FindOne(ctx, bson.M{"userId": uid}).Decode(&userPrefs); err == nil {
				p := userPrefs.NotificationPreferences
				if p.AllNotifications || p.Friends || p.CommunityJoins || p.DepartmentJoins || p.PanicAlerts || p.General {
					if !p.AllNotifications || !p.PanicAlerts {
						continue
					}
				}
			}
			filteredIDs = append(filteredIDs, uid)
		}
		targetUserIDs = filteredIDs
	}

	if len(targetUserIDs) == 0 {
		return
	}

	tokens, err := c.PTDB.Find(ctx, bson.M{"userId": bson.M{"$in": targetUserIDs}})
	if err != nil {
		zap.S().Errorf("sendSignal100PushNotifications: failed to fetch push tokens: %v", err)
		return
	}

	if len(tokens) == 0 {
		return
	}

	var pushTokens []string
	for _, pt := range tokens {
		pushTokens = append(pushTokens, pt.Token)
	}

	var title, body string
	data := map[string]interface{}{
		"type":        "signal_100",
		"action":      action,
		"communityId": communityID,
	}

	communityName := community.Details.Name

	if action == "activated" {
		title = "SIGNAL 100 — " + communityName
		body = fmt.Sprintf("Signal 100 activated by %s (%s) — Hold all but emergency traffic", callSign, username)
	} else {
		title = "Signal 100 Cleared — " + communityName
		body = fmt.Sprintf("Signal 100 cleared by %s (%s)", callSign, username)
	}

	zap.S().Infof("sendSignal100PushNotifications: sending %s notification to %d tokens for community %s", action, len(pushTokens), communityID)
	if err := SendExpoPushNotifications(pushTokens, title, body, data); err != nil {
		zap.S().Errorf("sendSignal100PushNotifications: failed to send push notifications: %v", err)
	}
}
