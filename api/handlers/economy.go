package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.uber.org/zap"

	"github.com/linesmerrill/police-cad-api/api"
	"github.com/linesmerrill/police-cad-api/api/shiftpush"
	"github.com/linesmerrill/police-cad-api/config"
	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
)

// Economy holds dependencies for the economy handlers (clock in/out, wallet, inbox).
type Economy struct {
	SDB    databases.ClockSessionDatabase
	IDB    databases.InboxItemDatabase
	CivDB  databases.CivilianDatabase
	CommDB databases.CommunityDatabase
	ACDB   databases.UserActiveCivilianDatabase // active-civilian pick; nil-safe — auto-pin on first clock-in is skipped when nil.
	UDB    databases.UserDatabase               // user profile reads — authoritative source for community membership (community.Members map is not).
	ALDB   databases.AuditLogDatabase           // audit trail for admin balance adjustments; nil-safe.

	// Lock-screen display of a running shift (iOS Live Activity, Android
	// notification). Both nil-safe.
	ShiftDB databases.ShiftActivityDatabase
	Shift   *shiftpush.Service
}

// ---- helpers ----

// resolveDepartmentEconomy returns the department + its session config.
// Pay is resolved separately by departmentPayRate, which needs the member's rank.
func resolveDepartmentEconomy(community *models.Community, deptID string) (dept *models.Department, payoutMode string, maxSessionMin, afkGrace int, ok bool) {
	if community == nil {
		return nil, "", 0, 0, false
	}
	for i := range community.Details.Departments {
		d := &community.Details.Departments[i]
		if d.ID.Hex() == deptID {
			dept = d
			break
		}
	}
	if dept == nil {
		return nil, "", 0, 0, false
	}
	payoutMode = dept.PayoutMode
	if payoutMode == "" {
		payoutMode = "on_heartbeat"
	}
	maxSessionMin = dept.MaxSessionMinutes
	if maxSessionMin <= 0 {
		maxSessionMin = 120
	}
	afkGrace = dept.AfkGraceSeconds
	if afkGrace <= 0 {
		afkGrace = 60
	}
	return dept, payoutMode, maxSessionMin, afkGrace, true
}

// resolveMemberRank returns the rank a member counts as holding: the one they
// were assigned, or the department's default rank when they have no usable
// assignment.
//
// "No rank assigned means the default rank" is the rule rank.go already applies
// everywhere it reads a member's rank — promotion eligibility (rank.go:1499),
// progress (rank.go:1758) and the auto-assign that persists it (rank.go:1118).
// Pay resolution was the one place that skipped it, and the members it skipped
// are not an edge case: a member only gets a rankId once something has walked
// them through the promotion flow, and members of a public department have no
// members[] entry to carry one at all.
//
// A rankId pointing at a deleted rank falls through to the default too, matching
// rank.go:1499, which keys off "no rank found" rather than "no rank recorded".
func resolveMemberRank(dept *models.Department, rankID string) *models.Rank {
	if dept == nil {
		return nil
	}
	if rankID != "" {
		for i := range dept.Ranks {
			if dept.Ranks[i].ID.Hex() == rankID {
				return &dept.Ranks[i]
			}
		}
	}
	for i := range dept.Ranks {
		if dept.Ranks[i].IsDefault {
			return &dept.Ranks[i]
		}
	}
	return nil
}

// departmentPayRate returns the hourly rate in cents a member is paid in dept,
// plus the rank id that rate was resolved from (empty when the department has no
// rank that applies). A rank pays its own rate only when one is configured;
// a rank with no rate set is paid the department base, not zero.
func departmentPayRate(dept *models.Department, rankID string) (payRate int64, resolvedRankID string) {
	if dept == nil {
		return 0, ""
	}
	rank := resolveMemberRank(dept, rankID)
	if rank == nil {
		return int64(dept.BasePayPerHour), ""
	}
	if rank.PayRatePerHour > 0 {
		return int64(rank.PayRatePerHour), rank.ID.Hex()
	}
	return int64(dept.BasePayPerHour), rank.ID.Hex()
}

// findUserMembership returns the rankId for a user in a department (LEO/EMS-style depts).
func findUserMembership(dept *models.Department, userID string) (rankID string, found bool) {
	if dept == nil {
		return "", false
	}
	for _, m := range dept.Members {
		if m.UserID == userID {
			return m.RankID, true
		}
	}
	return "", false
}


// paySession computes earnings to credit from session.LastPayoutAt (or StartedAt) up to `now`,
// capped by ClockSession.PayableUntil. Updates the session document and the civilian balance.
// Safe to call repeatedly (idempotent on the time window).
func (e Economy) paySession(ctx context.Context, sess *models.ClockSession, now time.Time, terminalStatus string) (int64, time.Time, error) {
	startCursor := sess.LastPayoutAt
	if startCursor == 0 {
		startCursor = sess.StartedAt
	}
	startT := startCursor.Time()

	// Capped to the max session window, and for AFK-tracked sessions to the
	// last heartbeat + grace — no pay for time after an AFK timeout.
	endT := sess.PayableUntil(now)

	if !endT.After(startT) {
		// Nothing to pay this tick.
		if terminalStatus != "" {
			endedAt := primitive.NewDateTimeFromTime(now)
			update := bson.M{"$set": bson.M{
				"status":    terminalStatus,
				"endedAt":   endedAt,
				"updatedAt": endedAt,
			}}
			if err := e.SDB.UpdateOne(ctx, bson.M{"_id": sess.ID}, update); err != nil {
				return 0, startT, err
			}
			e.Shift.EndSessionAsync(sess.ID.Hex())
		}
		return 0, startT, nil
	}

	durationSec := int64(endT.Sub(startT).Seconds())
	// Earnings in cents: rate (cents/hr) * seconds / 3600
	credit := sess.PayRateSnapshot * durationSec / 3600
	if credit < 0 {
		credit = 0
	}

	nowDT := primitive.NewDateTimeFromTime(now)
	endDT := primitive.NewDateTimeFromTime(endT)

	// Apply the credit to the civilian first so we can capture the
	// post-credit balance and write it onto the session as balanceAfter.
	// This makes the unified transactions feed possible without recomputing
	// a running balance from the ledger every request.
	var balanceAfter int64
	balanceAfterSet := false
	if credit > 0 && sess.CivilianID != "" {
		if civID, perr := primitive.ObjectIDFromHex(sess.CivilianID); perr == nil {
			// Grant the community's starting balance before crediting, if this
			// civilian never received it. The $inc below stamps
			// balanceInitialized: true, so without this a civilian whose first
			// ever economy event is a payout loses the starting balance for
			// good: the flag is set, and ensureBalanceInitialized never runs
			// again. New civilians get it at creation now, so this only covers
			// ones that predate that.
			e.grantStartingBalanceIfUnset(ctx, civID, sess.CommunityID)

			res := e.CivDB.FindOneAndUpdate(ctx,
				bson.M{"_id": civID},
				bson.M{
					"$inc": bson.M{"civilian.balance": credit},
					"$set": bson.M{
						"civilian.balanceInitialized": true,
						"civilian.updatedAt":          nowDT,
					},
				},
				options.FindOneAndUpdate().SetReturnDocument(options.After),
			)
			if res.Err() == nil {
				var updated models.Civilian
				if derr := res.Decode(&updated); derr == nil {
					balanceAfter = updated.Details.Balance
					balanceAfterSet = true
				}
			}
		}
	}

	sessSet := bson.M{
		"lastPayoutAt": endDT,
		"updatedAt":    nowDT,
	}
	if balanceAfterSet {
		sessSet["balanceAfter"] = balanceAfter
	}
	if terminalStatus != "" {
		sessSet["status"] = terminalStatus
		sessSet["endedAt"] = nowDT
	}
	sessUpdate := bson.M{
		"$inc": bson.M{
			"paidSeconds": durationSec,
			"earnings":    credit,
		},
		"$set": sessSet,
	}
	if err := e.SDB.UpdateOne(ctx, bson.M{"_id": sess.ID}, sessUpdate); err != nil {
		return 0, endT, err
	}
	if terminalStatus != "" {
		e.Shift.EndSessionAsync(sess.ID.Hex())
	}

	return credit, endT, nil
}

// EndActiveSessionsForCivilian finalizes every active clock-in session attached
// to the given civilian: pays out accrued earnings up to now and marks the
// session ended. Returns the number of sessions that were ended.
//
// Call this before any operation that would orphan the session — most notably
// deleting the civilian. Without it, the active session keeps accruing
// time/earnings forever on the server while the client has no way to clock
// out (the civilian it points at is gone). Idempotent: if no sessions match,
// returns (0, nil) without error.
func (e Economy) EndActiveSessionsForCivilian(ctx context.Context, civilianID string) (int, error) {
	if civilianID == "" {
		return 0, nil
	}
	sessions, err := e.SDB.Find(ctx, bson.M{"civilianId": civilianID, "status": "active"})
	if err != nil {
		return 0, fmt.Errorf("list active sessions: %w", err)
	}
	if len(sessions) == 0 {
		return 0, nil
	}
	now := time.Now()
	ended := 0
	for i := range sessions {
		if _, _, perr := e.paySession(ctx, &sessions[i], now, "ended"); perr != nil {
			// Log and keep going — a single failure shouldn't block the
			// caller from finishing destructive work like a delete.
			zap.S().Warnw("failed to end active session before civilian cleanup",
				"sessionId", sessions[i].ID.Hex(),
				"civilianId", civilianID,
				"error", perr)
			continue
		}
		ended++
	}
	return ended, nil
}

// ensureBalanceInitialized lazy-backfills a civilian's balance from the community default
// on the first economy-aware read.
func (e Economy) ensureBalanceInitialized(ctx context.Context, civ *models.Civilian, community *models.Community) {
	if civ == nil || community == nil {
		return
	}
	if civ.Details.BalanceInitialized {
		return
	}
	start := community.Details.Economy.DefaultStartingBalance
	now := primitive.NewDateTimeFromTime(time.Now())
	_ = e.CivDB.UpdateOne(ctx, bson.M{"_id": civ.ID}, bson.M{
		"$set": bson.M{
			"civilian.balance":            start,
			"civilian.balanceInitialized": true,
			"civilian.updatedAt":          now,
		},
	})
	civ.Details.Balance = start
	civ.Details.BalanceInitialized = true
}

// grantStartingBalanceIfUnset gives a civilian their community's starting
// balance if and only if they have never been initialized, then marks them
// initialized. The filter carries that condition so the write is a no-op for
// anyone already initialized, which makes it safe to call on every payout and
// safe against two payouts racing.
//
// Distinct from ensureBalanceInitialized, which $sets the balance outright:
// that is correct on a read path but would overwrite a credit being applied in
// the same breath, so this one $incs instead.
func (e Economy) grantStartingBalanceIfUnset(ctx context.Context, civID primitive.ObjectID, communityHex string) {
	if e.CommDB == nil || strings.TrimSpace(communityHex) == "" {
		return
	}
	commID, err := primitive.ObjectIDFromHex(communityHex)
	if err != nil {
		return
	}
	community, err := e.CommDB.FindOne(ctx, bson.M{"_id": commID})
	if err != nil || community == nil || !community.Details.Economy.Enabled {
		return
	}
	start := community.Details.Economy.DefaultStartingBalance
	if start <= 0 {
		return
	}
	_ = e.CivDB.UpdateOne(ctx,
		bson.M{"_id": civID, "civilian.balanceInitialized": bson.M{"$ne": true}},
		bson.M{"$inc": bson.M{"civilian.balance": start},
			"$set": bson.M{"civilian.balanceInitialized": true}},
	)
}

// ---- handlers ----

// clockInRequest is the body for POST /api/v2/economy/clock-in.
type clockInRequest struct {
	CommunityID  string `json:"communityId"`
	DepartmentID string `json:"departmentId"`
	CivilianID   string `json:"civilianId,omitempty"`
	// Source names the client starting the shift: "discord" from the bot,
	// "mobile" from the app. Only a hint; resolveClockSource decides.
	Source string `json:"source,omitempty"`
}

// resolveClockSource returns the session source to record for a clock-in.
// Both non-website sources exempt the shift from the AFK timeout, so each is
// decided by a credential the caller holds, never by the body alone:
//
//   - "discord" needs the server-to-server secret, which only our own servers
//     (the bot, the website backend) hold.
//   - A caller signed in with a bearer token, without that secret, is the
//     mobile app: it is the only client that logs in through /auth/token (the
//     website sends ?userId= and no token). Because this reads nothing from
//     the body, app builds already in the stores, which send no source, are
//     covered too.
//
// Anything else is an ordinary website shift that keeps the AFK rules.
func resolveClockSource(r *http.Request, requested string) string {
	trustedServer := HasValidGatewaySecret(r)
	if requested == models.ClockSourceDiscord {
		if trustedServer {
			return models.ClockSourceDiscord
		}
		zap.S().Warnw("clock-in requested discord source without gateway secret",
			"userAgent", r.UserAgent())
	}
	// Server-to-server callers (the bot, the website backend) are never the
	// app, whatever bearer token they carry.
	if !trustedServer && api.GetAuthenticatedUserIDFromContext(r.Context()) != "" {
		return models.ClockSourceMobile
	}
	return ""
}

// validateClockInCivilian checks that the civilian a shift is being started
// for exists and belongs to the user. Returns a client-facing message and
// status when it does not, or ("", 0) when the clock-in may proceed.
func (e Economy) validateClockInCivilian(ctx context.Context, civilianID, userID string) (string, int) {
	if civilianID == "" {
		return "", 0
	}
	civOID, err := primitive.ObjectIDFromHex(civilianID)
	if err != nil {
		return "invalid civilianId", http.StatusBadRequest
	}
	civ, err := e.CivDB.FindOne(ctx, bson.M{"_id": civOID})
	if errors.Is(err, mongo.ErrNoDocuments) || (err == nil && civ == nil) {
		return "civilian not found; it may have been deleted. Pick another civilian to clock in", http.StatusNotFound
	}
	if err != nil {
		zap.S().Errorw("failed to look up civilian for clock-in", "civilianId", civilianID, "error", err)
		return "failed to look up civilian", http.StatusInternalServerError
	}
	if civ.Details.UserID != userID {
		return "that civilian does not belong to you", http.StatusForbidden
	}
	return "", 0
}

// ClockInHandler starts a clock session for a user against a department.
// Pay rate comes from the member's rank, falling back to the department's
// default rank when they hold no assignment, and to department.basePayPerHour
// when neither rank sets a rate.
func (e Economy) ClockInHandler(w http.ResponseWriter, r *http.Request) {
	var req clockInRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	if req.CommunityID == "" || req.DepartmentID == "" {
		config.ErrorStatus("communityId and departmentId required", http.StatusBadRequest, w, nil)
		return
	}
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	if userID == "" {
		config.ErrorStatus("missing authenticated user", http.StatusUnauthorized, w, nil)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	commID, err := primitive.ObjectIDFromHex(req.CommunityID)
	if err != nil {
		config.ErrorStatus("invalid communityId", http.StatusBadRequest, w, err)
		return
	}
	community, err := e.CommDB.FindOne(ctx, bson.M{"_id": commID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	if !community.Details.Economy.Enabled {
		config.ErrorStatus("economy is disabled for this community", http.StatusForbidden, w, nil)
		return
	}

	dept, payoutMode, maxSession, afkGrace, ok := resolveDepartmentEconomy(community, req.DepartmentID)
	if !ok {
		config.ErrorStatus("department not found", http.StatusNotFound, w, nil)
		return
	}
	if !dept.EconomyEnabled {
		config.ErrorStatus("economy is disabled for this department", http.StatusForbidden, w, nil)
		return
	}

	rankID, found := findUserMembership(dept, userID)
	// Public departments (approvalRequired=false) treat any approved community
	// member as implicitly eligible — no explicit join required. Use the
	// authoritative membership source (community owner + user.Communities
	// status=approved); the community.Members map is only populated after a
	// user sets a 10-code, so relying on it 403s legitimate members.
	if !found && !dept.ApprovalRequired {
		if e.isApprovedCommunityMember(ctx, userID, req.CommunityID, community) {
			found = true
		}
	}
	if !found {
		config.ErrorStatus("user is not a member of this department", http.StatusForbidden, w, nil)
		return
	}
	if msg, status := e.validateClockInCivilian(ctx, req.CivilianID, userID); status != 0 {
		config.InfoStatus(msg, status, w, nil)
		return
	}
	// Resolve pay from the member's rank, falling back to the department's
	// default rank when they hold no assignment — which is the normal state for
	// a public department, where nobody has a members[] entry to carry one.
	// Without that fallback every such member is paid department base pay and
	// the configured rank rates never apply to anyone.
	payRate, rankID := departmentPayRate(dept, rankID)

	// Enforce one active session per USER. The previous check scoped by
	// civilianId, which let a single user clock in N civilians at once and
	// accrue parallel earnings — clearly not the intent. A user can only
	// physically be at one job at a time, so any pre-existing active
	// session (any civilian, any community) blocks a new clock-in. The
	// client is expected to clock out the existing session first.
	if existing, _ := e.SDB.FindOne(ctx, bson.M{"status": "active", "userId": userID}); existing != nil {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(existing)
		return
	}

	nowDT := primitive.NewDateTimeFromTime(time.Now())
	sess := models.ClockSession{
		ID:                primitive.NewObjectID(),
		CommunityID:       req.CommunityID,
		DepartmentID:      dept.ID.Hex(),
		DepartmentName:    dept.Name,
		UserID:            userID,
		CivilianID:        req.CivilianID,
		RankID:            rankID,
		PayRateSnapshot:   payRate,
		PayoutMode:        payoutMode,
		Status:            "active",
		StartedAt:         nowDT,
		LastHeartbeatAt:   nowDT,
		LastPayoutAt:      nowDT,
		MaxSessionMinutes: maxSession,
		AfkGraceSeconds:   afkGrace,
		Source:            resolveClockSource(r, req.Source),
		CreatedAt:         nowDT,
		UpdatedAt:         nowDT,
	}
	if _, err := e.SDB.InsertOne(ctx, sess); err != nil {
		config.ErrorStatus("failed to create clock session", http.StatusInternalServerError, w, err)
		return
	}

	// Auto-pin: if the user hasn't picked an active civilian for this
	// community yet, pin the one they just clocked in. Makes "first time
	// you clock in is your default" the implicit behavior so users don't
	// have to discover the Set-as-active button separately. Idempotent —
	// when an active civ already exists we leave it alone (e.g. a user
	// explicitly picked Test Dude then temporarily clocks in Test Fam
	// shouldn't overwrite their pin). Best-effort — failures here don't
	// fail the clock-in itself.
	if e.ACDB != nil && req.CivilianID != "" {
		filter := bson.M{"userId": userID, "communityId": req.CommunityID}
		existing, _ := e.ACDB.FindOne(ctx, filter)
		if existing == nil || existing.CivilianID == "" {
			if uerr := e.ACDB.UpdateOne(ctx, filter, bson.M{"$set": bson.M{
				"userId":      userID,
				"communityId": req.CommunityID,
				"civilianId":  req.CivilianID,
				"updatedAt":   nowDT,
			}}, options.Update().SetUpsert(true)); uerr != nil {
				zap.S().Warnw("failed to auto-pin active civilian on clock-in",
					"userId", userID,
					"communityId", req.CommunityID,
					"civilianId", req.CivilianID,
					"error", uerr)
			}
		}
	}

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(sess)
}

// sessionIDRequest carries a session id in the body for clock-out / heartbeat.
type sessionIDRequest struct {
	SessionID string `json:"sessionId"`
}

func (e Economy) loadActiveSession(ctx context.Context, sessionID, userID string) (*models.ClockSession, error) {
	sID, err := primitive.ObjectIDFromHex(sessionID)
	if err != nil {
		return nil, fmt.Errorf("invalid sessionId: %w", err)
	}
	sess, err := e.SDB.FindOne(ctx, bson.M{"_id": sID})
	if err != nil {
		return nil, err
	}
	if sess.UserID != userID {
		return nil, fmt.Errorf("forbidden")
	}
	return sess, nil
}

// ClockOutHandler ends the session and finalizes payroll.
func (e Economy) ClockOutHandler(w http.ResponseWriter, r *http.Request) {
	var req sessionIDRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	sess, err := e.loadActiveSession(ctx, req.SessionID, userID)
	if err != nil {
		config.ErrorStatus("session not found", http.StatusNotFound, w, err)
		return
	}
	if sess.Status != "active" {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(sess)
		return
	}
	credited, _, err := e.paySession(ctx, sess, time.Now(), "ended")
	if err != nil {
		config.ErrorStatus("failed to finalize session", http.StatusInternalServerError, w, err)
		return
	}
	updated, _ := e.SDB.FindOne(ctx, bson.M{"_id": sess.ID})
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"session":         updated,
		"creditedAmount":  credited,
	})
}

// HeartbeatHandler updates lastHeartbeatAt and (for on_heartbeat payoutMode) credits accrued pay.
func (e Economy) HeartbeatHandler(w http.ResponseWriter, r *http.Request) {
	var req sessionIDRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	sess, err := e.loadActiveSession(ctx, req.SessionID, userID)
	if err != nil {
		config.ErrorStatus("session not found", http.StatusNotFound, w, err)
		return
	}
	if sess.Status != "active" {
		w.WriteHeader(http.StatusGone)
		json.NewEncoder(w).Encode(sess)
		return
	}

	now := time.Now()
	var credited int64
	if sess.PayoutMode == "on_heartbeat" {
		credited, _, err = e.paySession(ctx, sess, now, "")
		if err != nil {
			config.ErrorStatus("failed to pay session", http.StatusInternalServerError, w, err)
			return
		}
	}
	nowDT := primitive.NewDateTimeFromTime(now)
	_ = e.SDB.UpdateOne(ctx, bson.M{"_id": sess.ID}, bson.M{"$set": bson.M{
		"lastHeartbeatAt": nowDT,
		"updatedAt":       nowDT,
	}})

	// Auto-expire if past max session window.
	expiresAt := sess.StartedAt.Time().Add(time.Duration(sess.MaxSessionMinutes) * time.Minute)
	if now.After(expiresAt) {
		_, _, _ = e.paySession(ctx, sess, now, "expired")
	}

	updated, _ := e.SDB.FindOne(ctx, bson.M{"_id": sess.ID})
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"session":        updated,
		"creditedAmount": credited,
	})
}

// GetActiveSessionHandler returns the active session for ?civilianId= or ?userId=.
//
// ?civilianId=X — scoped to a specific civilian (used by /wallet).
// ?userId=X     — returns the user's active session regardless of which
//                 civilian it's attached to. Pairs with the
//                 one-active-session-per-user rule in ClockInHandler so the
//                 dept dashboard can reflect a session started against any
//                 civilian. (Previously this branch also required
//                 civilianId=="" so it only matched user-only sessions; that
//                 made it impossible to detect a civilian-scoped session
//                 from the user-side caller.)
func (e Economy) GetActiveSessionHandler(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	filter := bson.M{"status": "active"}
	if civID := r.URL.Query().Get("civilianId"); civID != "" {
		filter["civilianId"] = civID
	} else if uid := r.URL.Query().Get("userId"); uid != "" {
		filter["userId"] = uid
	} else {
		config.ErrorStatus("civilianId or userId required", http.StatusBadRequest, w, nil)
		return
	}
	sess, err := e.SDB.FindOne(ctx, filter)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("null"))
			return
		}
		config.ErrorStatus("failed to find session", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(sess)
}

// GetLastClosedSessionHandler returns the user's most recently closed session
// (ended, expired or abandoned), or null when they have none. Lets a client
// that finds no active shift explain why — e.g. the bot's /clock-out telling a
// user their shift was closed by the AFK sweep and what it paid.
//
//	GET /api/v2/economy/session/last-closed?userId=X
func (e Economy) GetLastClosedSessionHandler(w http.ResponseWriter, r *http.Request) {
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	// User ids are ObjectID hex. Parse and re-serialize so only a canonical
	// id, never raw request text, reaches the query.
	userOID, err := primitive.ObjectIDFromHex(userID)
	if err != nil {
		config.InfoStatus("valid userId required", http.StatusBadRequest, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{
		"userId": userOID.Hex(),
		"status": bson.M{"$in": []string{"ended", "expired", "abandoned"}},
	}
	opts := options.FindOne().SetSort(bson.D{{Key: "endedAt", Value: -1}})
	sess, err := e.SDB.FindOne(ctx, filter, opts)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("null"))
			return
		}
		config.ErrorStatus("failed to find session", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(sess)
}

// ListSessionsByCivilianHandler returns paginated shift history for a
// civilian. Newest-first, ended sessions only (active sessions are still
// running and surfaced through GetActiveSession).
//
//   GET /api/v2/economy/sessions/civilian/{civilianId}?page=1&limit=20
//
// Response: { data: []ClockSession, totalCount, page, limit }
func (e Economy) ListSessionsByCivilianHandler(w http.ResponseWriter, r *http.Request) {
	civilianID := mux.Vars(r)["civilianId"]
	if civilianID == "" {
		config.ErrorStatus("civilianId required", http.StatusBadRequest, w, nil)
		return
	}
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 && v <= 100 {
			limit = v
		}
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{
		"civilianId": civilianID,
		"status":     bson.M{"$in": []string{"ended", "expired", "abandoned"}},
	}
	totalCount, _ := e.SDB.CountDocuments(ctx, filter)

	skip := int64((page - 1) * limit)
	lim := int64(limit)
	opts := options.Find().
		SetSort(bson.D{{Key: "startedAt", Value: -1}}).
		SetSkip(skip).
		SetLimit(lim)
	sessions, err := e.SDB.Find(ctx, filter, opts)
	if err != nil {
		config.ErrorStatus("failed to list sessions", http.StatusInternalServerError, w, err)
		return
	}
	if sessions == nil {
		sessions = []models.ClockSession{}
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"data":       sessions,
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

// Transaction is a unified ledger entry surfaced by ListTransactionsHandler.
// Shifts and paid inbox items both contribute rows; future systems (shop
// purchases, judicial verdicts, admin grants) can extend the union by adding
// new ref types without changing the wire shape.
type Transaction struct {
	Type              string             `json:"type"`               // "shift" | "fine" | "fee" | "verdict" | "payroll" | "other"
	Direction         string             `json:"direction"`          // "credit" | "debit"
	Amount            int64              `json:"amount"`             // unsigned cents
	BalanceAfter      int64              `json:"balanceAfter"`       // 0 if unknown (legacy row)
	BalanceAfterKnown bool               `json:"balanceAfterKnown"`  // explicit so 0 isn't ambiguous
	Title             string             `json:"title"`
	Subtitle          string             `json:"subtitle,omitempty"`
	OccurredAt        primitive.DateTime `json:"occurredAt"`
	RefType           string             `json:"refType"` // "clockSession" | "inboxItem"
	RefID             string             `json:"refId"`
	// Shift-specific extras (omitted for non-shift rows).
	DepartmentName string `json:"departmentName,omitempty"`
	PaidSeconds    int64  `json:"paidSeconds,omitempty"`
	Status         string `json:"status,omitempty"`
}

// ListTransactionsHandler returns a unified, newest-first feed of every
// balance-affecting event for a civilian: ended clock sessions (credits) and
// paid inbox items (debits). Pagination merges both collections in memory —
// safe because each side is bounded to skip+limit before merge.
//
//	GET /api/v2/economy/transactions/civilian/{civilianId}?page=1&limit=20
//
// Response: { data: []Transaction, totalCount, page, limit }
func (e Economy) ListTransactionsHandler(w http.ResponseWriter, r *http.Request) {
	civilianID := mux.Vars(r)["civilianId"]
	if civilianID == "" {
		config.ErrorStatus("civilianId required", http.StatusBadRequest, w, nil)
		return
	}
	page, limit := 1, 20
	if p := r.URL.Query().Get("page"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			page = v
		}
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 && v <= 100 {
			limit = v
		}
	}
	skip := (page - 1) * limit
	window := int64(skip + limit)

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	shiftFilter := bson.M{
		"civilianId": civilianID,
		"status":     bson.M{"$in": []string{"ended", "expired", "abandoned"}},
	}
	inboxFilter := bson.M{
		"civilianId": civilianID,
		"status":     "paid",
	}

	shiftTotal, _ := e.SDB.CountDocuments(ctx, shiftFilter)
	inboxTotal, _ := e.IDB.CountDocuments(ctx, inboxFilter)
	totalCount := shiftTotal + inboxTotal

	shifts, err := e.SDB.Find(ctx, shiftFilter,
		options.Find().SetSort(bson.D{{Key: "endedAt", Value: -1}}).SetLimit(window))
	if err != nil {
		config.ErrorStatus("failed to list shift transactions", http.StatusInternalServerError, w, err)
		return
	}
	inboxItems, err := e.IDB.Find(ctx, inboxFilter,
		options.Find().SetSort(bson.D{{Key: "paidAt", Value: -1}}).SetLimit(window))
	if err != nil {
		config.ErrorStatus("failed to list inbox transactions", http.StatusInternalServerError, w, err)
		return
	}

	merged := make([]Transaction, 0, len(shifts)+len(inboxItems))
	for i := range shifts {
		s := &shifts[i]
		occurredAt := s.EndedAt
		if occurredAt == 0 {
			occurredAt = s.UpdatedAt
		}
		merged = append(merged, Transaction{
			Type:              "shift",
			Direction:         "credit",
			Amount:            s.Earnings,
			BalanceAfter:      s.BalanceAfter,
			BalanceAfterKnown: s.BalanceAfter != 0,
			Title:             s.DepartmentName,
			Subtitle:          s.Status,
			OccurredAt:        occurredAt,
			RefType:           "clockSession",
			RefID:             s.ID.Hex(),
			DepartmentName:    s.DepartmentName,
			PaidSeconds:       s.PaidSeconds,
			Status:            s.Status,
		})
	}
	for i := range inboxItems {
		it := &inboxItems[i]
		occurredAt := it.PaidAt
		if occurredAt == 0 {
			occurredAt = it.UpdatedAt
		}
		txType := it.Type
		if txType == "" {
			txType = "other"
		}
		// InboxItem.Amount is signed: positive = owed (debit on pay),
		// negative = credit on pay (payroll, refund). Normalize to an
		// unsigned amount + an explicit direction so the UI can render
		// the +/- sign without re-checking the sign convention.
		direction := "debit"
		amt := it.Amount
		if amt < 0 {
			direction = "credit"
			amt = -amt
		}
		merged = append(merged, Transaction{
			Type:              txType,
			Direction:         direction,
			Amount:            amt,
			BalanceAfter:      it.BalanceAfter,
			BalanceAfterKnown: it.BalanceAfter != 0,
			Title:             it.Title,
			Subtitle:          it.Source,
			OccurredAt:        occurredAt,
			RefType:           "inboxItem",
			RefID:             it.ID.Hex(),
		})
	}

	// Newest-first by occurredAt; tie-break on RefID to make pagination stable.
	sortTransactionsDesc(merged)

	start := skip
	if start > len(merged) {
		start = len(merged)
	}
	end := start + limit
	if end > len(merged) {
		end = len(merged)
	}
	pageData := merged[start:end]
	if pageData == nil {
		pageData = []Transaction{}
	}

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"data":       pageData,
		"totalCount": totalCount,
		"page":       page,
		"limit":      limit,
	})
}

func sortTransactionsDesc(txns []Transaction) {
	// Simple insertion sort — pages are tiny (≤ limit*2, capped at 200).
	for i := 1; i < len(txns); i++ {
		for j := i; j > 0; j-- {
			a, b := txns[j-1], txns[j]
			if a.OccurredAt > b.OccurredAt {
				break
			}
			if a.OccurredAt == b.OccurredAt && a.RefID > b.RefID {
				break
			}
			txns[j-1], txns[j] = b, a
		}
	}
}

// GetSessionHandler returns a single ClockSession by id. Scoped to the
// authenticated user — a session belonging to another user returns 404 (we
// don't leak existence) rather than 403. Drives the wallet's
// click-a-shift-transaction detail modal.
//
//	GET /api/v2/economy/session/{id}
func (e Economy) GetSessionHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	sessID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid session id", http.StatusBadRequest, w, err)
		return
	}
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	sess, err := e.SDB.FindOne(ctx, bson.M{"_id": sessID})
	if err != nil {
		if err == mongo.ErrNoDocuments {
			config.ErrorStatus("session not found", http.StatusNotFound, w, err)
			return
		}
		config.ErrorStatus("failed to load session", http.StatusInternalServerError, w, err)
		return
	}
	if userID != "" && sess.UserID != "" && sess.UserID != userID {
		config.ErrorStatus("session not found", http.StatusNotFound, w, nil)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(sess)
}

// GetInboxItemHandler returns a single InboxItem by id. Scoped to the
// authenticated user — same 404-on-mismatch policy as GetSessionHandler.
// Drives the wallet's click-an-inbox-transaction detail modal.
//
//	GET /api/v2/economy/inbox/{id}
func (e Economy) GetInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	itemID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid item id", http.StatusBadRequest, w, err)
		return
	}
	userID := resolveActorFromRequest(r)
	if userID == "" {
		config.InfoStatus("sign in again to view this item", http.StatusUnauthorized, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	item, err := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if err != nil || item == nil {
		config.InfoStatus("inbox item not found", http.StatusNotFound, w, err)
		return
	}
	if item.UserID != userID {
		config.InfoStatus("inbox item not found", http.StatusNotFound, w, nil)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(item)
}

// GetWalletHandler returns a civilian's wallet (balance + recent inbox items).
func (e Economy) GetWalletHandler(w http.ResponseWriter, r *http.Request) {
	civilianID := mux.Vars(r)["civilianId"]
	cID, err := primitive.ObjectIDFromHex(civilianID)
	if err != nil {
		config.ErrorStatus("invalid civilianId", http.StatusBadRequest, w, err)
		return
	}
	actorID := resolveActorFromRequest(r)
	if actorID == "" {
		config.InfoStatus("sign in again to view this wallet", http.StatusUnauthorized, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	civ, err := e.CivDB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil || civ == nil {
		config.InfoStatus("civilian not found", http.StatusNotFound, w, err)
		return
	}
	community := e.civilianCommunity(ctx, civ)
	if !canViewCivilianEconomy(civ, community, actorID) {
		config.InfoStatus("you can only view your own civilian's wallet", http.StatusForbidden, w, nil)
		return
	}
	if community != nil {
		e.ensureBalanceInitialized(ctx, civ, community)
	}

	recent, _ := e.IDB.Find(ctx, bson.M{"civilianId": civilianID}, options.Find().SetSort(bson.M{"createdAt": -1}).SetLimit(10))

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"civilianId":   civilianID,
		"balance":      civ.Details.Balance,
		"recentInbox":  recent,
	})
}

// ListInboxHandler returns paginated inbox items for one civilian
// (?civilianId=) or for all of the caller's civilians (?userId=), optionally
// narrowed by ?communityId= and ?status=.
//
// With ?civilianId=, ?userId= identifies the caller and is not a filter, so a
// community manager can read a member's civilian. Without it, ?userId= must be
// the caller.
func (e Economy) ListInboxHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	cid := q.Get("civilianId")
	uid := q.Get("userId")
	if cid == "" && uid == "" {
		config.InfoStatus("civilianId or userId required", http.StatusBadRequest, w, nil)
		return
	}
	actorID := resolveActorFromRequest(r)
	if actorID == "" {
		config.InfoStatus("sign in again to view this inbox", http.StatusUnauthorized, w, nil)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	filter := bson.M{}
	if cid != "" {
		civOID, err := primitive.ObjectIDFromHex(cid)
		if err != nil {
			config.InfoStatus("invalid civilianId", http.StatusBadRequest, w, err)
			return
		}
		civ, err := e.CivDB.FindOne(ctx, bson.M{"_id": civOID})
		if err != nil || civ == nil {
			config.InfoStatus("civilian not found", http.StatusNotFound, w, err)
			return
		}
		if !canViewCivilianEconomy(civ, e.civilianCommunity(ctx, civ), actorID) {
			config.InfoStatus("you can only view your own civilian's inbox", http.StatusForbidden, w, nil)
			return
		}
		filter["civilianId"] = cid
	} else {
		if uid != actorID {
			config.InfoStatus("you can only view your own inbox", http.StatusForbidden, w, nil)
			return
		}
		filter["userId"] = uid
	}
	if status := q.Get("status"); status != "" {
		filter["status"] = status
	}
	if commID := q.Get("communityId"); commID != "" {
		filter["communityId"] = commID
	}

	totalCount, _ := e.IDB.CountDocuments(ctx, filter)
	skip := int64((page - 1) * limit)
	items, err := e.IDB.Find(ctx, filter, options.Find().
		SetSort(bson.M{"createdAt": -1}).
		SetSkip(skip).
		SetLimit(int64(limit)),
	)
	if err != nil {
		config.ErrorStatus("failed to list inbox", http.StatusInternalServerError, w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"data":       items,
		"page":       page,
		"limit":      limit,
		"totalCount": totalCount,
	})
}

// CreateInboxItemHandler creates a new inbox item. Used by citation/judicial/admin/shop flows.
func (e Economy) CreateInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	var item models.InboxItem
	if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	if item.CommunityID == "" || item.CivilianID == "" || item.UserID == "" {
		config.ErrorStatus("communityId, civilianId, userId required", http.StatusBadRequest, w, nil)
		return
	}
	if item.Type == "" {
		item.Type = "fee"
	}
	if item.Source == "" {
		item.Source = "admin"
	}
	if item.Status == "" {
		item.Status = "pending"
	}
	if item.IssuedBy == "" {
		if uid := api.GetAuthenticatedUserIDFromContext(r.Context()); uid != "" {
			item.IssuedBy = uid
		}
	}
	now := primitive.NewDateTimeFromTime(time.Now())
	item.ID = primitive.NewObjectID()
	item.CreatedAt = now
	item.UpdatedAt = now

	// Default due date from community settings.
	if item.DueAt == 0 {
		if commID, err := primitive.ObjectIDFromHex(item.CommunityID); err == nil {
			ctx, cancel := api.WithQueryTimeout(r.Context())
			defer cancel()
			if community, cerr := e.CommDB.FindOne(ctx, bson.M{"_id": commID}); cerr == nil {
				days := community.Details.Economy.DefaultDueDays
				if days <= 0 {
					days = 14
				}
				item.DueAt = primitive.NewDateTimeFromTime(time.Now().AddDate(0, 0, days))
			}
		}
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	if _, err := e.IDB.InsertOne(ctx, item); err != nil {
		config.ErrorStatus("failed to create inbox item", http.StatusInternalServerError, w, err)
		return
	}
	go BroadcastInboxEvent("inbox.created", item.CommunityID, item)
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(item)
}

// PayInboxItemHandler debits the civilian's balance and marks the item paid.
func (e Economy) PayInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	itemID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid item id", http.StatusBadRequest, w, err)
		return
	}
	userID := resolveActorFromRequest(r)
	if userID == "" {
		config.InfoStatus("sign in again to pay this item", http.StatusUnauthorized, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	item, err := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if err != nil || item == nil {
		config.InfoStatus("inbox item not found", http.StatusNotFound, w, err)
		return
	}
	// Ownership first, so someone else's item is never echoed back, paid or not.
	if item.UserID != userID {
		config.InfoStatus("forbidden", http.StatusForbidden, w, nil)
		return
	}
	if item.Status == "paid" {
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(item)
		return
	}

	cID, err := primitive.ObjectIDFromHex(item.CivilianID)
	if err != nil {
		config.ErrorStatus("invalid civilianId on item", http.StatusBadRequest, w, err)
		return
	}
	civ, err := e.CivDB.FindOne(ctx, bson.M{"_id": cID})
	if err != nil {
		config.ErrorStatus("civilian not found", http.StatusNotFound, w, err)
		return
	}

	// Check community policy on negative balances.
	allowNegative := false
	if commID, perr := primitive.ObjectIDFromHex(item.CommunityID); perr == nil {
		if community, cerr := e.CommDB.FindOne(ctx, bson.M{"_id": commID}); cerr == nil {
			allowNegative = community.Details.Economy.AllowNegativeBalance
			e.ensureBalanceInitialized(ctx, civ, community)
		}
	}
	if !allowNegative && civ.Details.Balance < item.Amount {
		config.ErrorStatus("insufficient balance", http.StatusPaymentRequired, w, nil)
		return
	}

	now := primitive.NewDateTimeFromTime(time.Now())
	// Atomic debit so we can capture the post-debit balance and stamp it onto
	// the inbox item as balanceAfter for the transactions feed.
	res := e.CivDB.FindOneAndUpdate(ctx,
		bson.M{"_id": cID},
		bson.M{
			"$inc": bson.M{"civilian.balance": -item.Amount},
			"$set": bson.M{
				"civilian.balanceInitialized": true,
				"civilian.updatedAt":          now,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)
	if res.Err() != nil {
		config.ErrorStatus("failed to debit balance", http.StatusInternalServerError, w, res.Err())
		return
	}
	var updatedCiv models.Civilian
	var balanceAfter int64
	balanceAfterSet := false
	if derr := res.Decode(&updatedCiv); derr == nil {
		balanceAfter = updatedCiv.Details.Balance
		balanceAfterSet = true
	}

	itemSet := bson.M{
		"status":    "paid",
		"paidAt":    now,
		"updatedAt": now,
	}
	if balanceAfterSet {
		itemSet["balanceAfter"] = balanceAfter
	}
	if err := e.IDB.UpdateOne(ctx, bson.M{"_id": itemID}, bson.M{"$set": itemSet}); err != nil {
		zap.S().Errorw("debit succeeded but failed to mark inbox item paid", "error", err, "itemId", id)
	}

	updated, _ := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if updated != nil {
		go BroadcastInboxEvent("inbox.updated", updated.CommunityID, updated)
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(updated)
}

// DismissInboxItemHandler marks an inbox item dismissed. Admin-only is enforced at route level.
// When used to resolve a contested fine, sets resolution="dismissed" so the
// civilian's inbox UI can render the "Dismissed" state distinctly.
func (e Economy) DismissInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	itemID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid item id", http.StatusBadRequest, w, err)
		return
	}
	uid := api.GetAuthenticatedUserIDFromContext(r.Context())
	if uid == "" {
		uid = r.URL.Query().Get("userId")
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	existing, _ := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	now := primitive.NewDateTimeFromTime(time.Now())
	updates := bson.M{
		"status":      "dismissed",
		"dismissedAt": now,
		"dismissedBy": uid,
		"updatedAt":   now,
	}
	if existing != nil && existing.Status == "contested" {
		updates["resolvedAt"] = now
		updates["resolvedBy"] = uid
		updates["resolution"] = "dismissed"
	}
	if err := e.IDB.UpdateOne(ctx, bson.M{"_id": itemID}, bson.M{"$set": updates}); err != nil {
		config.ErrorStatus("failed to dismiss inbox item", http.StatusInternalServerError, w, err)
		return
	}
	if updated, _ := e.IDB.FindOne(ctx, bson.M{"_id": itemID}); updated != nil {
		go BroadcastInboxEvent("inbox.updated", updated.CommunityID, updated)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ContestInboxItemHandler lets the user who owns the inbox item contest a
// pending fine. Status moves to "contested", the
// original due date is preserved, and the active due date is extended by
// community.economy.contestExtensionDays (default 30).
func (e Economy) ContestInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	itemID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid item id", http.StatusBadRequest, w, err)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err.Error() != "EOF" {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}

	userID := resolveActorFromRequest(r)
	if userID == "" {
		config.InfoStatus("sign in again to contest this fine", http.StatusUnauthorized, w, nil)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	item, err := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if err != nil || item == nil {
		config.InfoStatus("inbox item not found", http.StatusNotFound, w, err)
		return
	}
	if item.UserID != userID {
		config.InfoStatus("forbidden", http.StatusForbidden, w, nil)
		return
	}
	if item.Status != "pending" && item.Status != "delinquent" {
		config.ErrorStatus("only pending fines can be contested", http.StatusBadRequest, w, fmt.Errorf("status=%s", item.Status))
		return
	}
	// Once a verdict has been entered (resolution set) the case is closed;
	// re-contesting would loop the civilian back through the judicial queue.
	if item.Resolution != "" {
		config.ErrorStatus("this fine has already been ruled on and cannot be contested again", http.StatusBadRequest, w, fmt.Errorf("resolution=%s", item.Resolution))
		return
	}

	// Resolve extension days from community settings.
	days := 30
	if commID, perr := primitive.ObjectIDFromHex(item.CommunityID); perr == nil {
		if community, cerr := e.CommDB.FindOne(ctx, bson.M{"_id": commID}); cerr == nil {
			if d := community.Details.Economy.ContestExtensionDays; d > 0 {
				days = d
			}
		}
	}

	now := primitive.NewDateTimeFromTime(time.Now())
	newDue := primitive.NewDateTimeFromTime(time.Now().AddDate(0, 0, days))
	updates := bson.M{
		"status":        "contested",
		"contestedAt":   now,
		"contestReason": body.Reason,
		"dueAt":         newDue,
		"updatedAt":     now,
	}
	// Preserve the original due date so we can show it alongside the extension.
	if item.OriginalDueAt == 0 && item.DueAt != 0 {
		updates["originalDueAt"] = item.DueAt
	}
	if err := e.IDB.UpdateOne(ctx, bson.M{"_id": itemID}, bson.M{"$set": updates}); err != nil {
		config.ErrorStatus("failed to contest inbox item", http.StatusInternalServerError, w, err)
		return
	}
	updated, _ := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if updated != nil {
		go BroadcastInboxEvent("inbox.updated", updated.CommunityID, updated)
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(updated)
}

// UpholdInboxItemHandler resolves a contested fine in favor of the issuer:
// the fine reverts to "pending" with the extended due date preserved (so the
// civilian still has time to pay after losing the contest).
func (e Economy) UpholdInboxItemHandler(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	itemID, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		config.ErrorStatus("invalid item id", http.StatusBadRequest, w, err)
		return
	}
	uid := api.GetAuthenticatedUserIDFromContext(r.Context())
	if uid == "" {
		uid = r.URL.Query().Get("userId")
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	item, err := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if err != nil || item == nil {
		config.ErrorStatus("inbox item not found", http.StatusNotFound, w, err)
		return
	}
	if item.Status != "contested" {
		config.ErrorStatus("only contested fines can be upheld", http.StatusBadRequest, w, fmt.Errorf("status=%s", item.Status))
		return
	}

	now := primitive.NewDateTimeFromTime(time.Now())
	if err := e.IDB.UpdateOne(ctx, bson.M{"_id": itemID}, bson.M{"$set": bson.M{
		"status":     "pending",
		"resolvedAt": now,
		"resolvedBy": uid,
		"resolution": "upheld",
		"updatedAt":  now,
	}}); err != nil {
		config.ErrorStatus("failed to uphold inbox item", http.StatusInternalServerError, w, err)
		return
	}
	updated, _ := e.IDB.FindOne(ctx, bson.M{"_id": itemID})
	if updated != nil {
		go BroadcastInboxEvent("inbox.updated", updated.CommunityID, updated)
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(updated)
}

// GetInboxPendingCountsHandler returns the count of "needs attention"
// (pending + delinquent + contested) inbox items per civilian for a given
// owning user, scoped to a community. Used by the dept-dashboard civilian
// grid to badge each card with the number of unhandled items.
//   GET /api/v2/economy/inbox/pending-counts?userId=X&communityId=Y
// Response: { "counts": { "<civilianId>": <number>, ... } }
func (e Economy) GetInboxPendingCountsHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	userID := q.Get("userId")
	commID := q.Get("communityId")
	if userID == "" || commID == "" {
		config.ErrorStatus("userId and communityId required", http.StatusBadRequest, w, nil)
		return
	}
	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()
	items, err := e.IDB.Find(ctx, bson.M{
		"userId":      userID,
		"communityId": commID,
		"status":      bson.M{"$in": []string{"pending", "delinquent", "contested"}},
	})
	if err != nil {
		config.ErrorStatus("failed to count inbox items", http.StatusInternalServerError, w, err)
		return
	}
	counts := map[string]int{}
	for _, it := range items {
		if it.CivilianID == "" {
			continue
		}
		counts[it.CivilianID]++
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{"counts": counts})
}

// transferRequest is the body for POST /api/v2/economy/transfer.
type transferRequest struct {
	FromCivilianID string `json:"fromCivilianId"`
	ToCivilianID   string `json:"toCivilianId"`
	AmountCents    int64  `json:"amountCents"`
	Message        string `json:"message,omitempty"`
}

// isApprovedCommunityMember validates that userID belongs to the given community.
// The authoritative source is the user profile (`user.communities[]` with
// `status == "approved"`), with a shortcut for the community owner. We
// intentionally do NOT consult `community.Details.Members` — that map is only
// populated as a side effect of setting a 10-code and is frequently missing
// owners and other legitimate members.
func (e Economy) isApprovedCommunityMember(ctx context.Context, userID, communityIDHex string, community *models.Community) bool {
	if userID == "" || communityIDHex == "" {
		return false
	}
	if community != nil && community.Details.OwnerID == userID {
		return true
	}
	if e.UDB == nil {
		return false
	}
	var user models.User
	// user._id is stored as a hex string on some docs and as an ObjectID on
	// others — match the dual-lookup pattern used elsewhere in this codebase.
	if oid, err := primitive.ObjectIDFromHex(userID); err == nil {
		if derr := e.UDB.FindOne(ctx, bson.M{"_id": oid}).Decode(&user); derr != nil {
			user = models.User{}
		}
	}
	if user.ID == "" {
		if err := e.UDB.FindOne(ctx, bson.M{"_id": userID}).Decode(&user); err != nil {
			return false
		}
	}
	for _, uc := range user.Details.Communities {
		if uc.CommunityID == communityIDHex && strings.EqualFold(uc.Status, "approved") {
			return true
		}
	}
	return false
}

// Peer-transfer limits. Message limit chosen to keep memos tweet-short so the
// UI can render them inline without truncation. Max amount caps blast radius
// of a fat-finger or compromised account.
const (
	transferMaxMessageChars = 140
	transferMinCents        = 1
	// DefaultTransferMaxCents applies when a community has not set its own
	// limit. Unchanged from when this was the only value.
	DefaultTransferMaxCents = 100_000_00 // $100,000 per transfer
	// TransferCeilingCents is the hard limit no community can raise past. The
	// point of a cap is to bound the damage of a fat finger or a stolen
	// account, so the setting moves the rail rather than removing it.
	TransferCeilingCents = 100_000_000_00 // $100,000,000 per transfer
)

// formatCents renders a cents amount as dollars for a user-facing message.
func formatCents(cents int64) string {
	return fmt.Sprintf("$%s.%02d", addThousands(cents/100), cents%100)
}

// addThousands groups a whole-dollar amount with commas.
func addThousands(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

// ResolveTransferMax returns the per-transfer cap for a community: its own
// setting when it has one, otherwise the default, clamped to the ceiling so a
// bad stored value cannot lift the rail entirely.
func ResolveTransferMax(community *models.Community) int64 {
	if community == nil {
		return DefaultTransferMaxCents
	}
	configured := community.Details.Economy.MaxTransferCents
	if configured <= 0 {
		return DefaultTransferMaxCents
	}
	if configured > TransferCeilingCents {
		return TransferCeilingCents
	}
	return configured
}

// TransferHandler moves money from one civilian to another in the same
// community. Hard-blocks negative balances regardless of community policy —
// peer transfers must never overdraft. Creates two inbox items (sender +
// recipient), both pre-marked "paid" since no settlement action is needed.
//
//	POST /api/v2/economy/transfer
//	body: { fromCivilianId, toCivilianId, amountCents, message? }
//	resp: { fromBalanceAfter, toBalanceAfter, senderInboxId, recipientInboxId }
func (e Economy) TransferHandler(w http.ResponseWriter, r *http.Request) {
	var req transferRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		config.ErrorStatus("invalid request body", http.StatusBadRequest, w, err)
		return
	}
	userID := api.GetAuthenticatedUserIDFromContext(r.Context())
	if userID == "" {
		userID = r.URL.Query().Get("userId")
	}
	if userID == "" {
		config.ErrorStatus("missing authenticated user", http.StatusUnauthorized, w, nil)
		return
	}
	if req.FromCivilianID == "" || req.ToCivilianID == "" {
		config.ErrorStatus("fromCivilianId and toCivilianId required", http.StatusBadRequest, w, nil)
		return
	}
	if req.FromCivilianID == req.ToCivilianID {
		config.ErrorStatus("cannot send money to yourself", http.StatusBadRequest, w, nil)
		return
	}
	if req.AmountCents < transferMinCents {
		config.ErrorStatus("amount must be at least 1 cent", http.StatusBadRequest, w, nil)
		return
	}
	if len(req.Message) > transferMaxMessageChars {
		config.ErrorStatus("message exceeds 140 characters", http.StatusBadRequest, w, nil)
		return
	}

	ctx, cancel := api.WithQueryTimeout(r.Context())
	defer cancel()

	fromID, err := primitive.ObjectIDFromHex(req.FromCivilianID)
	if err != nil {
		config.ErrorStatus("invalid fromCivilianId", http.StatusBadRequest, w, err)
		return
	}
	toID, err := primitive.ObjectIDFromHex(req.ToCivilianID)
	if err != nil {
		config.ErrorStatus("invalid toCivilianId", http.StatusBadRequest, w, err)
		return
	}

	fromCiv, err := e.CivDB.FindOne(ctx, bson.M{"_id": fromID})
	if err != nil {
		config.ErrorStatus("sender civilian not found", http.StatusNotFound, w, err)
		return
	}
	// Ownership: caller must own the sender civilian. Civilian.UserID is the
	// owning user; we trust the auth-context userID over anything in the body.
	if fromCiv.Details.UserID != userID {
		zap.S().Infow("transfer rejected: caller does not own sender civilian",
			"callerUserId", userID, "civilianOwnerUserId", fromCiv.Details.UserID,
			"fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID)
		config.ErrorStatus("you do not own the sender civilian", http.StatusForbidden, w, nil)
		return
	}
	toCiv, err := e.CivDB.FindOne(ctx, bson.M{"_id": toID})
	if err != nil {
		config.ErrorStatus("recipient civilian not found", http.StatusNotFound, w, err)
		return
	}

	// Same-community guard. Both civilians must have the same active
	// community AND that community must have economy enabled. Prevents
	// cross-community leaks and disabled-economy abuse.
	commIDHex := fromCiv.Details.ActiveCommunityID
	if commIDHex == "" || commIDHex != toCiv.Details.ActiveCommunityID {
		config.ErrorStatus("both civilians must be in the same active community", http.StatusBadRequest, w, nil)
		return
	}
	commID, err := primitive.ObjectIDFromHex(commIDHex)
	if err != nil {
		config.ErrorStatus("invalid community id on civilian", http.StatusBadRequest, w, err)
		return
	}
	community, err := e.CommDB.FindOne(ctx, bson.M{"_id": commID})
	if err != nil {
		config.ErrorStatus("community not found", http.StatusNotFound, w, err)
		return
	}
	// Per-transfer cap, now that we know whose rules apply. Communities running
	// property or business roleplay legitimately move sums far above the
	// default, so the limit is theirs to raise within the hard ceiling.
	if maxCents := ResolveTransferMax(community); req.AmountCents > maxCents {
		config.ErrorStatus(
			fmt.Sprintf("amount exceeds this community's per-transfer maximum of %s", formatCents(maxCents)),
			http.StatusBadRequest, w, nil)
		return
	}
	if !community.Details.Economy.Enabled {
		zap.S().Infow("transfer rejected: economy disabled",
			"communityId", commIDHex, "userId", userID,
			"fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID)
		config.ErrorStatus("economy is disabled for this community", http.StatusForbidden, w, nil)
		return
	}
	// Authoritative membership check is the user profile (community.OwnerID +
	// user.Details.Communities[approved]) — NOT community.Details.Members,
	// which is a stale, 10-code-driven map. See feedback memory
	// `community-members-map-unreliable`.
	if !e.isApprovedCommunityMember(ctx, fromCiv.Details.UserID, commIDHex, community) {
		zap.S().Infow("transfer rejected: sender not approved community member",
			"communityId", commIDHex, "senderUserId", fromCiv.Details.UserID,
			"fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID)
		config.ErrorStatus("sender is not a member of this community", http.StatusForbidden, w, nil)
		return
	}
	if !e.isApprovedCommunityMember(ctx, toCiv.Details.UserID, commIDHex, community) {
		zap.S().Infow("transfer rejected: recipient not approved community member",
			"communityId", commIDHex, "recipientUserId", toCiv.Details.UserID,
			"fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID)
		config.ErrorStatus("recipient is not a member of this community", http.StatusForbidden, w, nil)
		return
	}

	e.ensureBalanceInitialized(ctx, fromCiv, community)
	e.ensureBalanceInitialized(ctx, toCiv, community)

	// Pre-check sender balance. Hard-block regardless of community
	// AllowNegativeBalance — peer transfers must never overdraft.
	if fromCiv.Details.Balance < req.AmountCents {
		config.ErrorStatus("insufficient balance", http.StatusPaymentRequired, w, nil)
		return
	}

	now := primitive.NewDateTimeFromTime(time.Now())

	// Atomic debit on sender. The post-update doc gives us the authoritative
	// new balance and a second-line defense against concurrent debits: if
	// the post-debit balance is negative we revert with a compensating $inc
	// and surface 402 rather than silently leaving the sender underwater.
	debitRes := e.CivDB.FindOneAndUpdate(ctx,
		bson.M{"_id": fromID},
		bson.M{
			"$inc": bson.M{"civilian.balance": -req.AmountCents},
			"$set": bson.M{
				"civilian.balanceInitialized": true,
				"civilian.updatedAt":          now,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)
	if debitRes.Err() != nil {
		config.ErrorStatus("failed to debit sender", http.StatusInternalServerError, w, debitRes.Err())
		return
	}
	var debitedSender models.Civilian
	if derr := debitRes.Decode(&debitedSender); derr != nil {
		config.ErrorStatus("failed to decode sender after debit", http.StatusInternalServerError, w, derr)
		return
	}
	if debitedSender.Details.Balance < 0 {
		// Lost the race — concurrent debit got there first. Refund.
		_ = e.CivDB.UpdateOne(ctx, bson.M{"_id": fromID}, bson.M{
			"$inc": bson.M{"civilian.balance": req.AmountCents},
			"$set": bson.M{"civilian.updatedAt": now},
		})
		config.ErrorStatus("insufficient balance", http.StatusPaymentRequired, w, nil)
		return
	}

	// Credit recipient. If this fails, refund the sender so the system
	// doesn't quietly burn money.
	creditRes := e.CivDB.FindOneAndUpdate(ctx,
		bson.M{"_id": toID},
		bson.M{
			"$inc": bson.M{"civilian.balance": req.AmountCents},
			"$set": bson.M{
				"civilian.balanceInitialized": true,
				"civilian.updatedAt":          now,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	)
	if creditRes.Err() != nil {
		_ = e.CivDB.UpdateOne(ctx, bson.M{"_id": fromID}, bson.M{
			"$inc": bson.M{"civilian.balance": req.AmountCents},
			"$set": bson.M{"civilian.updatedAt": now},
		})
		config.ErrorStatus("failed to credit recipient", http.StatusInternalServerError, w, creditRes.Err())
		return
	}
	var creditedRecipient models.Civilian
	if derr := creditRes.Decode(&creditedRecipient); derr != nil {
		zap.S().Errorw("transfer: credit succeeded but decode failed", "error", derr, "toCivilianId", req.ToCivilianID)
	}

	senderBalanceAfter := debitedSender.Details.Balance
	recipientBalanceAfter := creditedRecipient.Details.Balance

	// Build display-name strings up front so each inbox item can show the
	// other party without an extra lookup at render time.
	senderName := civilianDisplayName(fromCiv)
	recipientName := civilianDisplayName(toCiv)
	memo := req.Message

	// Sender's receipt — appears in their ledger via ListTransactionsHandler
	// (which keys off status="paid"). Amount is signed positive = debit, per
	// the existing inbox convention.
	senderItem := models.InboxItem{
		ID:                     primitive.NewObjectID(),
		CommunityID:            commIDHex,
		UserID:                 fromCiv.Details.UserID,
		CivilianID:             req.FromCivilianID,
		Type:                   "transfer-sent",
		Source:                 "peer",
		Title:                  "Sent to " + recipientName,
		Body:                   memo,
		Amount:                 req.AmountCents,
		Status:                 "paid",
		IssuedBy:               fromCiv.Details.UserID,
		BalanceAfter:           senderBalanceAfter,
		CounterpartyCivilianID: req.ToCivilianID,
		CounterpartyUserID:     toCiv.Details.UserID,
		Memo:                   memo,
		PaidAt:                 now,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	// Recipient's notification — same status="paid" (no action required),
	// Amount negative = credit per the existing convention.
	recipientItem := models.InboxItem{
		ID:                     primitive.NewObjectID(),
		CommunityID:            commIDHex,
		UserID:                 toCiv.Details.UserID,
		CivilianID:             req.ToCivilianID,
		Type:                   "transfer-received",
		Source:                 "peer",
		Title:                  "Received from " + senderName,
		Body:                   memo,
		Amount:                 -req.AmountCents,
		Status:                 "paid",
		IssuedBy:               fromCiv.Details.UserID,
		BalanceAfter:           recipientBalanceAfter,
		CounterpartyCivilianID: req.FromCivilianID,
		CounterpartyUserID:     fromCiv.Details.UserID,
		Memo:                   memo,
		PaidAt:                 now,
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	if _, err := e.IDB.InsertOne(ctx, senderItem); err != nil {
		zap.S().Errorw("transfer: balances updated but failed to insert sender inbox item",
			"error", err, "fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID, "amount", req.AmountCents)
	}
	if _, err := e.IDB.InsertOne(ctx, recipientItem); err != nil {
		zap.S().Errorw("transfer: balances updated but failed to insert recipient inbox item",
			"error", err, "fromCivilianId", req.FromCivilianID, "toCivilianId", req.ToCivilianID, "amount", req.AmountCents)
	}

	go BroadcastInboxEvent("inbox.created", commIDHex, senderItem)
	go BroadcastInboxEvent("inbox.created", commIDHex, recipientItem)

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"fromBalanceAfter": senderBalanceAfter,
		"toBalanceAfter":   recipientBalanceAfter,
		"senderInboxId":    senderItem.ID.Hex(),
		"recipientInboxId": recipientItem.ID.Hex(),
		"senderName":       senderName,
		"recipientName":    recipientName,
	})
}

// civilianDisplayName returns "First Last" for a civilian, falling back to
// the legacy `Name` field (older docs store the full name there), then to
// just first or last individually, then to a generic "Civilian" so the
// caller always has something printable.
func civilianDisplayName(c *models.Civilian) string {
	if c == nil {
		return ""
	}
	first := c.Details.FirstName
	last := c.Details.LastName
	if first != "" && last != "" {
		return first + " " + last
	}
	if c.Details.Name != "" {
		return c.Details.Name
	}
	if first != "" {
		return first
	}
	if last != "" {
		return last
	}
	return "Civilian"
}
