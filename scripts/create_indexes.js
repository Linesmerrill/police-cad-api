// MongoDB Index Creation Script
// Run this in MongoDB Atlas → Your Cluster → "Browse Collections" → "Shell" tab
// OR connect via mongosh and run: mongosh "YOUR_CONNECTION_STRING" < create_indexes.js

// Helper function to safely create index (skips if index with same key pattern exists)
function createIndexSafe(collection, key, options) {
  const keyStr = JSON.stringify(key);

  // getIndexes() throws "ns does not exist" on collections that haven't been
  // created yet. Treat that as "no existing indexes, just create it" — Mongo
  // will implicitly create the collection on createIndex().
  let indexes = [];
  try {
    indexes = collection.getIndexes();
  } catch (e) {
    if (!(e.message && e.message.includes("ns does not exist"))) {
      print(`❌ Error reading indexes for ${options.name || 'unnamed'}: ${e.message}`);
      return;
    }
  }

  // Consider an index present if the key pattern matches OR the name matches.
  // The name check is essential for TEXT indexes: Mongo rewrites their key to an
  // internal { _fts: "text", _ftsx: 1 } (the real fields move into `weights`), so
  // the key pattern we pass never matches getIndexes(). Without the name check
  // every run re-issues createIndex for text indexes — a harmless no-op that
  // misleadingly prints "Created".
  const existingIdx = indexes.find(idx =>
    JSON.stringify(idx.key) === keyStr || (options.name && idx.name === options.name)
  );

  if (existingIdx) {
    print(`⚠️  Index already exists: ${existingIdx.name} (skipping ${options.name || 'unnamed'})`);
    return;
  }

  try {
    collection.createIndex(key, options);
    print(`✓ Created index: ${options.name || 'unnamed'}`);
  } catch (e) {
    if (e.code === 85 || e.message.includes("already exists") || e.message.includes("IndexOptionsConflict")) {
      print(`⚠️  Index already exists (different name): ${options.name || 'unnamed'} - skipping`);
    } else if (e.code === 11000 || e.message.includes("duplicate key")) {
      print(`⚠️  Cannot create unique index ${options.name || 'unnamed'}: duplicate keys found in collection`);
      print(`   This means there are duplicate values in the collection.`);
      print(`   You may need to clean up duplicates or make the index non-unique.`);
      // Don't throw - continue with other indexes
    } else {
      print(`❌ Error creating index ${options.name || 'unnamed'}: ${e.message}`);
      // Don't throw - continue with other indexes
    }
  }
}

// CRITICAL: User Email Index (Case-Insensitive)
// This is used in authentication on EVERY request - most critical index
// DONE
createIndexSafe(
  db.users,
  { "user.email": 1 }, 
  { 
    name: "user_email_idx",
    collation: { locale: "en", strength: 2 },  // Case-insensitive
    background: true  // Don't block operations while building
  }
);

// HIGH PRIORITY: User Communities Index
// DONE
createIndexSafe(
  db.users,
  { "user.communities.communityId": 1, "user.communities.status": 1 }, 
  {
    name: "user_communities_idx",
    background: true
  }
);

// HIGH PRIORITY: User Search Text Index
// DONE
createIndexSafe(
  db.users,
  { 
    "user.username": "text", 
    "user.callSign": "text",
    "user.name": "text"
  },
  {
    name: "user_search_text_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Community Name Text Index
// DONE
createIndexSafe(
  db.communities,
  { "community.name": "text" }, 
  {
    name: "community_name_text_idx",
    background: true
  }
);

// Removed community_visibility_idx — redundant prefix of the community_visibility_*
// compound indexes below (Atlas Performance Advisor). Dropped from prod 2026-07.

// CRITICAL: Vehicle Registered Owner Index (for /vehicles/registered-owner/{id})
// DONE
createIndexSafe(
  db.vehicles,
  { "vehicle.linkedCivilianID": 1, "vehicle.registeredOwnerID": 1 },
  {
    name: "vehicle_registered_owner_idx",
    background: true
  }
);

// CRITICAL: Vehicle User ID Index (for /vehicles/user/{id})
// DONE
createIndexSafe(
  db.vehicles,
  { "vehicle.userID": 1, "vehicle.activeCommunityID": 1 },
  {
    name: "vehicle_user_community_idx",
    background: true
  }
);

// Removed vehicle_active_community_idx — redundant prefix of the
// vehicle_activeCommunityID_{make,model,vin}_idx compounds (Atlas Performance
// Advisor). Dropped from prod 2026-07.

// CRITICAL: Civilian User ID Index (for /civilians/user/{id})
// DONE
createIndexSafe(
  db.civilians,
  { "civilian.userID": 1, "civilian.activeCommunityID": 1 },
  {
    name: "civilian_user_community_idx",
    background: true
  }
);

// CRITICAL: Civilian Pending Approvals Index (for /civilian/pending-approvals)
// Query filters by activeCommunityID + approvalStatus (pending/requested_review)
// Compound index optimizes this exact query pattern
createIndexSafe(
  db.civilians,
  { "civilian.activeCommunityID": 1, "civilian.approvalStatus": 1, "civilian.createdAt": -1 },
  {
    name: "civilian_pending_approvals_idx",
    background: true
  }
);

// Removed civilian_active_community_idx — redundant prefix of the
// civilian_pending_approvals_idx / civilian_activeCommunityID_name_idx /
// civilian_community_searchname_idx compounds (Atlas Performance Advisor).
// Dropped from prod 2026-07.

// CRITICAL: Firearm Registered Owner Index (for /firearms/registered-owner/{id})
// The query uses $or with both fields, so we need separate indexes for each
// DONE
createIndexSafe(
  db.firearms,
  { "firearm.linkedCivilianID": 1, "firearm.registeredOwnerID": 1 },
  {
    name: "firearm_registered_owner_idx",
    background: true
  }
);

// CRITICAL: Separate indexes for $or queries (MongoDB can't use compound index efficiently for $or)
// These allow MongoDB to use index intersection for $or queries
// DONE
createIndexSafe(
  db.firearms,
  { "firearm.registeredOwnerID": 1 },
  {
    name: "firearm_registered_owner_id_idx",
    background: true
  }
);
// Removed firearm_linked_civilian_id_idx — redundant prefix of the
// firearm_registered_owner_idx compound { linkedCivilianID, registeredOwnerID }
// (Atlas Performance Advisor). Dropped from prod 2026-07.

// CRITICAL: Firearm Active Community ID Index (for queries filtering by activeCommunityID)
// Needed for queries that filter by activeCommunityID
// This fixes Query Targeting alerts for firearms queries
createIndexSafe(
  db.firearms,
  { "firearm.activeCommunityID": 1 },
  {
    name: "firearm_active_community_idx",
    background: true
  }
);

// CRITICAL: Call Community ID Index (for /calls/community/{id})
// DONE
createIndexSafe(
  db.calls,
  { "call.communityID": 1, "call.status": 1 },
  {
    name: "call_community_status_idx",
    background: true
  }
);

// CRITICAL: Community Subscription Plan + Visibility Index (for elite communities queries)
// DONE
createIndexSafe(
  db.communities,
  { "community.subscription.plan": 1, "community.visibility": 1 },
  {
    name: "community_subscription_visibility_idx",
    background: true
  }
);

// Removed community_tags_idx — hidden in prod and a redundant prefix of the
// community_tags_visibility_name_idx compound below (Atlas Performance Advisor).
// Dropped from prod 2026-07.

// Removed community_tags_visibility_idx — hidden in prod and a redundant prefix
// of the community_tags_visibility_name_idx compound below (Atlas Performance
// Advisor). Dropped from prod 2026-07.

// CRITICAL: Community Tags + Visibility + Name Compound Index (for /communities/tag/{tag} with sorting)
// MongoDB was using visibility+name index and filtering tags in memory (5.4s slow!)
// This index allows MongoDB to use tag filter AND sort by name efficiently
// DONE
createIndexSafe(
  db.communities,
  { "community.tags": 1, "community.visibility": 1, "community.name": 1 },
  {
    name: "community_tags_visibility_name_idx",
    background: true
  }
);

// CRITICAL: Invite Code Index (for /community/invite/{code})
// NOTE: If this fails with duplicate key error, you need to clean up duplicate codes first:
// db.inviteCodes.aggregate([{$group: {_id: "$code", count: {$sum: 1}, docs: {$push: "$$ROOT"}}}, {$match: {count: {$gt: 1}}}])
// Then remove duplicates before creating the unique index
createIndexSafe(
  db.inviteCodes,
  { "code": 1 },
  {
    name: "invite_code_idx",
    unique: true,
    background: true
  }
);

// CRITICAL: Announcement Community + isActive + createdAt Index (for /community/{id}/announcements)
// DONE
createIndexSafe(
  db.announcements,
  { "community": 1, "isActive": 1, "createdAt": -1 },
  {
    name: "announcement_community_active_created_idx",
    background: true
  }
);

// CRITICAL: Community Subscription Created By Index (for /community/{user_id}/subscriptions)
// DONE
createIndexSafe(
  db.communities,
  { "community.subscriptionCreatedBy": 1 },
  {
    name: "community_subscription_created_by_idx",
    background: true
  }
);

// CRITICAL: License Civilian ID Index (for /licenses/civilian/{id})
// DONE
createIndexSafe(
  db.licenses,
  { "license.civilianID": 1 },
  {
    name: "license_civilian_id_idx",
    background: true
  }
);

// CRITICAL: Arrest Report Arrestee ID Index (for /arrest-report/arrestee/{id})
// DONE
createIndexSafe(
  db.arrestreports,
  { "arrestReport.arrestee.id": 1 },
  {
    name: "arrest_report_arrestee_id_idx",
    background: true
  }
);

// CRITICAL: Warrant Accused ID + Status Index (for /warrants/user/{id})
// Large collection (203K docs) - needs index for efficient queries
// DONE
createIndexSafe(
  db.warrants,
  { "warrant.accusedID": 1, "warrant.status": 1 },
  {
    name: "warrant_accused_id_status_idx",
    background: true
  }
);

// HIGH PRIORITY: Medical Report Civilian + Community Index (for /medical-reports/civilian/{id})
// 14.5K docs with COLLSCAN — every medical report lookup scans entire collection
// Triggers MongoDB >1000 object scan alert
createIndexSafe(
  db.medicalreports,
  { "report.civilianID": 1, "report.activeCommunityID": 1 },
  {
    name: "medical_civilian_community_idx",
    background: true
  }
);

// HIGH PRIORITY: Warrant Community + Status Index (for warrant stats + search)
// Judicial dashboard fires 4 count queries on every load filtering by activeCommunityID + status
// Also used by WarrantsSearchHandler and PendingWarrantsHandler
createIndexSafe(
  db.warrants,
  { "warrant.activeCommunityID": 1, "warrant.status": 1 },
  {
    name: "warrant_community_status_idx",
    background: true
  }
);

// CRITICAL: User IsOnline Index (for /community/{id}/online-users)
// Large collection (804K docs) - COLLSCAN found: 804,288 scanned, 12,854 returned (62.57:1 ratio, 33.4s)
createIndexSafe(
  db.users,
  { "user.isOnline": 1 },
  {
    name: "user_is_online_idx",
    background: true
  }
);

// CRITICAL: User Email Verification Token Index (for email verification queries)
// Large collection (804K docs) - COLLSCAN found: 804,288 scanned, 0 returned (Infinity ratio, 35-37s)
// Compound index includes expires for efficient token + expiration queries
createIndexSafe(
  db.users,
  { "user.emailVerificationToken": 1, "user.emailVerificationExpires": 1 },
  {
    name: "user_email_verification_token_idx",
    background: true
  }
);

// CRITICAL: Call Status Index (for queries filtering by call status)
// Medium collection (44K docs) - COLLSCAN found: 43,927 scanned, 0 returned (Infinity ratio, 4.3s)
// Note: Compound index on call.communityID + call.status exists, but single-field needed for status-only queries
createIndexSafe(
  db.calls,
  { "call.status": 1 },
  {
    name: "call_status_idx",
    background: true
  }
);

// CRITICAL: Announcement Community Index (for /community/{id}/announcements)
// Small collection (107 docs) but COLLSCAN found - ensure index exists
// Note: Compound index exists on {community, isActive, createdAt}, but verify field names match
// The query uses "announcement.community" but index might use "community" - check actual schema
createIndexSafe(
  db.announcements,
  { "announcement.community": 1, "announcement.isActive": 1, "announcement.createdAt": -1 },
  {
    name: "announcement_community_active_created_idx_v2",
    background: true
  }
);

// ============================================================================
// PERFORMANCE ADVISOR RECOMMENDED INDEXES
// Based on MongoDB Performance Advisor analysis of slow queries
// ============================================================================

// Removed user_username_id_idx — redundant prefix of the
// user_username_id_deactivated_idx compound { username, _id, isDeactivated }
// (Atlas Performance Advisor). Dropped from prod 2026-07.

// Removed user_name_id_idx — redundant prefix of the
// user_name_id_deactivated_idx compound { name, _id, isDeactivated }
// (Atlas Performance Advisor). Dropped from prod 2026-07.

// HIGH PRIORITY: User Email Index (Performance Advisor)
// Expected Impact: Can reduce up to 306.8 MB of disk reads from 9.46 queries/hour
// Avg Execution Time: 60026 ms, Avg Docs Scanned: 804243
// NOTE: This is for top-level "email" field, different from "user.email" index above
createIndexSafe(
  db.users,
  { "email": 1 },
  {
    name: "email_idx",
    background: true
  }
);

// HIGH PRIORITY: Community Visibility + Name Index (Performance Advisor)
// Expected Impact: 15.5 queries/hour
// Avg Execution Time: 15056 ms, Avg Docs Scanned: 37670
createIndexSafe(
  db.communities,
  { "community.visibility": 1, "community.name": 1 },
  {
    name: "community_visibility_name_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Community Visibility + _id Index (Performance Advisor)
// Expected Impact: 4.5 queries/hour
// Avg Execution Time: 2556 ms, Avg Docs Scanned: 3825
createIndexSafe(
  db.communities,
  { "community.visibility": 1, "_id": 1 },
  {
    name: "community_visibility_id_idx",
    background: true
  }
);

// LOW PRIORITY: Community Visibility + MembersCount Index (Performance Advisor)
// Expected Impact: 0.13 queries/hour
// Avg Execution Time: 1092 ms, Avg Docs Scanned: 3825
createIndexSafe(
  db.communities,
  { "community.visibility": 1, "community.membersCount": 1 },
  {
    name: "community_visibility_membersCount_idx",
    background: true
  }
);

// HIGH PRIORITY: Pending Verification Email Index (Performance Advisor)
// Expected Impact: 4.46 queries/hour
// Avg Execution Time: 774 ms, Avg Docs Scanned: 6214
createIndexSafe(
  db.pendingVerifications,
  { "email": 1 },
  {
    name: "email_idx",
    background: true
  }
);

// Verified email/password change flow — lookups by (userID, purpose) on every
// request-change and confirm call. Without this, every code submission scans
// the collection.
createIndexSafe(
  db.pendingVerifications,
  { "userID": 1, "purpose": 1 },
  {
    name: "pending_verifications_user_purpose_idx",
    background: true
  }
);

// TTL on expiresAt: auto-removes pending verification rows after their window.
// Sensitive-change rows (email_change/password_change) live 15 minutes; signup
// rows live 24 hours. Legacy signup rows written before signup-TTL was wired
// have no expiresAt and stay until cleaned up manually — partialFilter skips
// them so they don't get instantly deleted by the index.
// expireAfterSeconds: 0 means "delete when the stored Date value is in the
// past"; MongoDB's TTL monitor runs every ~60s, so cleanup can lag a minute.
createIndexSafe(
  db.pendingVerifications,
  { "expiresAt": 1 },
  {
    name: "pending_verifications_expires_at_ttl",
    expireAfterSeconds: 0,
    partialFilterExpression: { expiresAt: { $exists: true } },
    background: true
  }
);

// TTL on tone_logs.createdAt: tone triggers are an activity feed — the only
// reader (GetToneLogHandler) always sorts createdAt desc and caps at <=100, so
// nothing reads rows older than the recent window. Auto-remove after 30 days to
// keep this high-write collection bounded. Unlike the pendingVerifications TTL
// (expireAfterSeconds: 0 on a stored expiresAt), this deletes 30 days *after*
// the createdAt timestamp. createdAt is always written as a BSON Date, so every
// row is covered; rows missing/with a non-date createdAt are simply ignored.
createIndexSafe(
  db.tone_logs,
  { "createdAt": 1 },
  {
    name: "tone_logs_created_at_ttl",
    expireAfterSeconds: 2592000, // 30 days
    background: true
  }
);

// Query index for the tone log feed: GetToneLogHandler filters by communityId
// and sorts createdAt desc. Without this the read scans the whole collection
// and sorts in memory. (Separate from the single-field TTL index above, which
// MongoDB requires for expiry.)
createIndexSafe(
  db.tone_logs,
  { "communityId": 1, "createdAt": -1 },
  {
    name: "tone_logs_community_createdAt_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Invite Code + Remaining Uses Index (Performance Advisor)
// Expected Impact: 0.71 queries/hour
// Avg Execution Time: 1047 ms, Avg Docs Scanned: 6680
createIndexSafe(
  db.inviteCodes,
  { "code": 1, "remainingUses": 1 },
  {
    name: "code_remainingUses_idx",
    background: true
  }
);

// LOW PRIORITY: Invite Code CommunityId + CreatedAt Index (Performance Advisor)
// Expected Impact: 0.04 queries/hour
// Avg Execution Time: 472 ms, Avg Docs Scanned: 7808
createIndexSafe(
  db.inviteCodes,
  { "communityId": 1, "createdAt": -1 },
  {
    name: "communityId_createdAt_idx",
    background: true
  }
);

// LOW PRIORITY: EMS Vehicle ActiveCommunityID + UserID Index (Performance Advisor)
// Expected Impact: 0.13 queries/hour
// Avg Execution Time: 522 ms, Avg Docs Scanned: 38803
createIndexSafe(
  db.emsvehicles,
  { "vehicle.activeCommunityID": 1, "vehicle.userID": 1 },
  {
    name: "vehicle_activeCommunityID_userID_idx",
    background: true
  }
);

// LOW PRIORITY: EMS Persona ActiveCommunityID + UserID Index (Performance Advisor)
// Expected Impact: 0.08 queries/hour
// Avg Execution Time: 6208 ms, Avg Docs Scanned: 48919
createIndexSafe(
  db.ems,
  { "persona.activeCommunityID": 1, "persona.userID": 1 },
  {
    name: "persona_activeCommunityID_userID_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Vehicle ActiveCommunityID + VIN Index (Performance Advisor)
// Expected Impact: 2.46 queries/hour
// Avg Execution Time: 1824 ms, Avg Docs Scanned: 957
createIndexSafe(
  db.vehicles,
  { "vehicle.activeCommunityID": 1, "vehicle.vin": 1 },
  {
    name: "vehicle_activeCommunityID_vin_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Vehicle ActiveCommunityID + Make Index (Performance Advisor)
// Expected Impact: 2.46 queries/hour
// Avg Execution Time: 1824 ms, Avg Docs Scanned: 957
createIndexSafe(
  db.vehicles,
  { "vehicle.activeCommunityID": 1, "vehicle.make": 1 },
  {
    name: "vehicle_activeCommunityID_make_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Vehicle ActiveCommunityID + Model Index (Performance Advisor)
// Expected Impact: 2.46 queries/hour
// Avg Execution Time: 1824 ms, Avg Docs Scanned: 957
createIndexSafe(
  db.vehicles,
  { "vehicle.activeCommunityID": 1, "vehicle.model": 1 },
  {
    name: "vehicle_activeCommunityID_model_idx",
    background: true
  }
);

// MEDIUM PRIORITY: Civilian ActiveCommunityID + Name Index (Performance Advisor)
// Expected Impact: 1.04 queries/hour
// Avg Execution Time: 1197 ms, Avg Docs Scanned: 799
createIndexSafe(
  db.civilians,
  { "civilian.activeCommunityID": 1, "civilian.name": 1 },
  {
    name: "civilian_activeCommunityID_name_idx",
    background: true
  }
);

// ==========================================
// FEATURE REQUESTS
// ==========================================

// Text index for search on title + description
createIndexSafe(
  db.featureRequests,
  { title: "text", description: "text" },
  {
    name: "feature_request_text_idx",
    background: true
  }
);

// Compound index for the listing endpoint's "newest" sort and the count
// on default browse (status filter / $nin filter + sort by createdAt desc).
createIndexSafe(
  db.featureRequests,
  { status: 1, createdAt: -1 },
  {
    name: "feature_request_status_created_idx",
    background: true
  }
);

// Compound index for the "top" sort (status filter + sort by upvoteCount desc,
// tiebreak by createdAt desc).
createIndexSafe(
  db.featureRequests,
  { status: 1, upvoteCount: -1, createdAt: -1 },
  {
    name: "feature_request_status_upvotes_idx",
    background: true
  }
);

// "Recently Shipped": status=released sorted by releasedAt, then updatedAt.
createIndexSafe(
  db.featureRequests,
  { status: 1, releasedAt: -1, updatedAt: -1 },
  {
    name: "feature_request_status_released_idx",
    background: true
  }
);

// Compound unique index on votes to prevent duplicates
createIndexSafe(
  db.featureRequestVotes,
  { featureRequestId: 1, user: 1 },
  {
    name: "feature_request_vote_unique_idx",
    unique: true,
    background: true
  }
);

// ==========================================
// ADMIN USERS — used by admin-role lookups
// (e.g. on every feature-request detail load)
// ==========================================

createIndexSafe(
  db.admin_users,
  { email: 1 },
  {
    name: "admin_users_email_idx",
    unique: true,
    background: true
  }
);

// ==========================================
// ECONOMY — clock_sessions
// ==========================================

createIndexSafe(
  db.clock_sessions,
  { civilianId: 1, status: 1 },
  { name: "clock_sessions_civilian_status_idx", background: true }
);

createIndexSafe(
  db.clock_sessions,
  { userId: 1, status: 1 },
  { name: "clock_sessions_user_status_idx", background: true }
);

createIndexSafe(
  db.clock_sessions,
  { communityId: 1, status: 1 },
  { name: "clock_sessions_community_status_idx", background: true }
);

// GET /api/v2/economy/session/last-closed — a user's newest closed shift.
createIndexSafe(
  db.clock_sessions,
  { userId: 1, endedAt: -1 },
  { name: "clock_sessions_user_ended_idx", background: true }
);

// Partial unique: only one active session per civilian.
createIndexSafe(
  db.clock_sessions,
  { civilianId: 1 },
  {
    name: "clock_sessions_civilian_unique_active_idx",
    unique: true,
    background: true,
    // Partial filter operators are restricted to $eq/$exists/$gt/$gte/$lt/$lte/$type/$and/$or/$in.
    // $gt: "" matches any non-empty string and skips user-scoped sessions (which have civilianId="").
    partialFilterExpression: { status: "active", civilianId: { $gt: "" } }
  }
);

// ==========================================
// ECONOMY — shift_activities
// ==========================================

// One record per device; registering again moves it to the new shift.
createIndexSafe(
  db.shift_activities,
  { token: 1 },
  { name: "shift_activities_token_unique_idx", unique: true, background: true }
);

// Ending a shift finds its devices.
createIndexSafe(
  db.shift_activities,
  { sessionId: 1 },
  { name: "shift_activities_session_idx", background: true }
);

// Safety net only: records are deleted as their shift ends. iOS ends a Live
// Activity after 8 hours, so a day-old one is certainly dead.
createIndexSafe(
  db.shift_activities,
  { updatedAt: 1 },
  { name: "shift_activities_ttl_idx", expireAfterSeconds: 86400, background: true }
);

// ==========================================
// ECONOMY — inbox_items
// ==========================================

createIndexSafe(
  db.inbox_items,
  { userId: 1, status: 1, createdAt: -1 },
  { name: "inbox_items_user_status_created_idx", background: true }
);

createIndexSafe(
  db.inbox_items,
  { civilianId: 1, status: 1, createdAt: -1 },
  { name: "inbox_items_civilian_status_created_idx", background: true }
);

createIndexSafe(
  db.inbox_items,
  { communityId: 1, status: 1 },
  { name: "inbox_items_community_status_idx", background: true }
);

createIndexSafe(
  db.inbox_items,
  { status: 1, dueAt: 1 },
  { name: "inbox_items_status_due_idx", background: true }
);

// ==========================================
// SUBSCRIPTIONS — subscription_events
// Audit trail for every RevenueCat / Stripe / mobile-app / admin
// subscription event. Used both for forensics and as a dedupe table
// for webhook retries.
// ==========================================

createIndexSafe(
  db.subscription_events,
  { userId: 1, createdAt: -1 },
  { name: "subscription_events_user_created_idx", background: true }
);

createIndexSafe(
  db.subscription_events,
  { transactionId: 1 },
  { name: "subscription_events_transaction_idx", background: true }
);

createIndexSafe(
  db.subscription_events,
  { originalTransactionId: 1 },
  { name: "subscription_events_original_transaction_idx", background: true }
);

createIndexSafe(
  db.subscription_events,
  { userEmail: 1, createdAt: -1 },
  { name: "subscription_events_email_created_idx", background: true }
);

createIndexSafe(
  db.subscription_events,
  { provider: 1, eventType: 1, createdAt: -1 },
  { name: "subscription_events_provider_event_idx", background: true }
);

createIndexSafe(
  db.subscription_events,
  { createdAt: -1 },
  { name: "subscription_events_created_idx", background: true }
);

// Idempotency: unique per (provider, providerEventId). Sparse + partial
// so rows with empty providerEventId (mobile_app, admin) aren't
// constrained. RevenueCat and Stripe both retry on non-2xx; this index
// guarantees we only mutate state once per webhook delivery.
createIndexSafe(
  db.subscription_events,
  { provider: 1, providerEventId: 1 },
  {
    name: "subscription_events_provider_event_id_unique_idx",
    unique: true,
    background: true,
    partialFilterExpression: { providerEventId: { $exists: true, $gt: "" } }
  }
);

// Price-drop kickback script scans recently-purchased events that have not
// been credited yet. Sparse: only the small cohort of rows with
// kickbackApplied=true (or to-be-true) carries an entry.
createIndexSafe(
  db.subscription_events,
  { kickbackApplied: 1, purchasedAt: -1 },
  {
    name: "subscription_events_kickback_purchased_idx",
    background: true,
    sparse: true
  }
);

// Community soft-delete sweep: the daily cron filters by
// community.scheduledDeletionAt. Sparse so the vast majority of communities
// (which are not pending deletion) carry no index entry.
createIndexSafe(
  db.communities,
  { "community.scheduledDeletionAt": 1 },
  {
    name: "communities_scheduled_deletion_idx",
    background: true,
    sparse: true
  }
);

// RP server promotion moderation: the enforcement gate looks up a user's
// in-force bans by userId + status on every promotion post, and the admin
// console lists offenses by user. One compound index covers both.
createIndexSafe(
  db.rp_promo_offenses,
  { userId: 1, status: 1 },
  {
    name: "rp_promo_offenses_user_status_idx",
    background: true
  }
);

// Community-scoped bans are looked up by communityId on every promotion post
// (enforcement gate) and counted for the community escalation ladder.
createIndexSafe(
  db.rp_promo_offenses,
  { communityId: 1, status: 1 },
  {
    name: "rp_promo_offenses_community_status_idx",
    background: true
  }
);

// Platform "What's New" changelog: the per-user launch modal fetches active
// posts newest-first, so index active + publishedAt to serve that query.
createIndexSafe(
  db.changelogPosts,
  { active: 1, publishedAt: -1 },
  {
    name: "changelog_active_published_idx",
    background: true
  }
);

// ---------------------------------------------------------------------------
// Atlas Performance Advisor recommendations (2026-07-01 incident).
// The users collection (~800K-1.4M docs) was being FULL-SCANNED by user
// lookup/search queries (email equality, name/username regex, admin search),
// reading multiple GB/query and saturating the M20's IOPS -> site-wide latency
// spike (even trivial writes hit ~1s). These indexes turn those scans into
// seeks. Keep this in sync with what's accepted in Atlas -> Performance Advisor.
// NOTE: the user name/username/email lookups are ALSO getting a code-side fix
// (collation-aware email lookup + $text/anchored search) so several of the
// overlapping user indexes below can be pruned once that ships.
// ---------------------------------------------------------------------------

// User lookup by username + email (login/create/check-user, admin user search).
// Advisor: up to 6.8 GB disk reads/execution eliminated.
createIndexSafe(
  db.users,
  { "user.username": 1, "user.email": 1 },
  { name: "user_username_email_idx", background: true }
);

// Paginated user search filtered by active status (username / name shapes).
// Advisor: ~1.4M docs scanned -> seek; 774 MB / 652 MB reads eliminated.
createIndexSafe(
  db.users,
  { "user.username": 1, "_id": 1, "user.isDeactivated": 1 },
  { name: "user_username_id_deactivated_idx", background: true }
);
createIndexSafe(
  db.users,
  { "user.name": 1, "_id": 1, "user.isDeactivated": 1 },
  { name: "user_name_id_deactivated_idx", background: true }
);

// Additional user search shapes surfaced by the Advisor (name+email,
// username+name, callSign+name).
createIndexSafe(
  db.users,
  { "user.name": 1, "user.email": 1 },
  { name: "user_name_email_idx", background: true }
);
createIndexSafe(
  db.users,
  { "user.username": 1, "user.name": 1 },
  { name: "user_username_name_idx", background: true }
);
createIndexSafe(
  db.users,
  { "user.callSign": 1, "user.name": 1 },
  { name: "user_callsign_name_idx", background: true }
);

// Admin community search & pending-deletion listing sort/filter by name +
// pendingDeletionAt + visibility (Advisor: 5.75 q/hr with in-memory sort).
createIndexSafe(
  db.communities,
  { "community.pendingDeletionAt": 1, "community.visibility": 1 },
  { name: "community_pending_visibility_idx", background: true }
);
createIndexSafe(
  db.communities,
  { "community.name": 1, "community.pendingDeletionAt": 1, "community.visibility": 1 },
  { name: "community_name_pending_visibility_idx", background: true }
);

// Communities owned by a user: the owned-communities list, its paging sort and
// the owned-community cap check on every create all filter on this field and
// there was no index for it, so each one scanned the collection. The createdAt
// leg serves the newest-first sort the list pages by.
createIndexSafe(
  db.communities,
  { "community.ownerID": 1, "community.createdAt": -1 },
  { name: "community_owner_created_idx", background: true }
);

// RP promo duplicate detection looks up communities by a posted invite URL.
createIndexSafe(
  db.communities,
  { "community.rpPromotion.history.data.inviteUrl": 1, "_id": 1 },
  { name: "community_rppromo_invite_url_idx", background: true }
);

// Licenses queried by activeCommunityID (Advisor: ~404K docs scanned).
createIndexSafe(
  db.licenses,
  { "license.activeCommunityID": 1 },
  { name: "license_active_community_idx", background: true }
);

// Audit log community view sorts by createdAt desc within a community.
createIndexSafe(
  db.audit_logs,
  { communityId: 1, createdAt: -1 },
  { name: "audit_logs_community_created_idx", background: true }
);

// The V1 sign-in heal checks whether a player left or was kicked from their
// old community before re-adding them (healV1Membership / leftOrKicked).
createIndexSafe(
  db.audit_logs,
  { communityId: 1, targetId: 1, action: 1 },
  { name: "audit_logs_community_target_action_idx", background: true }
);

// Medical reports queried by community + reporting EMS.
createIndexSafe(
  db.medicalreports,
  { "report.activeCommunityID": 1, "report.reportingEmsID": 1 },
  { name: "medicalreports_community_ems_idx", background: true }
);

// Civilian search-by-name within a community.
createIndexSafe(
  db.civilians,
  { "civilian.activeCommunityID": 1, "civilian.searchName": 1 },
  { name: "civilian_community_searchname_idx", background: true }
);

// Officer metrics: the "arrests made" count filters arrestreports by
// activeCommunityID + departmentId + officerID (rank.go runMetrics). No existing
// index covered it, so it was a full ~29k-doc collection scan per officer-stats
// load. (Atlas Performance Advisor suggestion.)
createIndexSafe(
  db.arrestreports,
  { "arrestReport.activeCommunityID": 1, "arrestReport.departmentId": 1, "arrestReport.officerID": 1 },
  { name: "arrestreports_community_dept_officer_idx", background: true }
);

// Platform-wide launch countdowns are looked up by slug when seeding or
// correcting a date by hand. Unique so a second seed run updates the existing
// record instead of quietly creating a duplicate that both surfaces would show.
createIndexSafe(
  db.countdowns,
  { slug: 1 },
  { name: "countdowns_slug_unique_idx", unique: true, background: true }
);

// Internal promotions, looked up by slug when seeding or switching one off by
// hand. Unique for the same reason as countdowns: a second seed run must update
// the existing record rather than quietly create a duplicate that every surface
// would then show twice.
createIndexSafe(
  db.housePromos,
  { slug: 1 },
  { name: "housePromos_slug_unique_idx", unique: true, background: true }
);

// Moderation queue. The console's default order is severity then oldest
// first, which is the whole point of the queue: a child-safety report must
// never end up on page three, which is how the first sixteen months of them
// went unread.
createIndexSafe(
  db.reports,
  { severityRank: 1, createdAt: 1 },
  { name: "reports_severity_created_idx", background: true }
);

// Every report against one target, for the repeat-offender count shown on each
// queue row and the history on the detail page.
createIndexSafe(
  db.reports,
  { itemId: 1 },
  { name: "reports_item_idx", background: true }
);

// The reporter's own history, which is how coordinated reporting becomes
// visible.
createIndexSafe(
  db.reports,
  { reportedById: 1 },
  { name: "reports_reporter_idx", background: true }
);

// The status rail counts.
createIndexSafe(
  db.reports,
  { status: 1 },
  { name: "reports_status_idx", background: true }
);

// Moderation offenses, counted per target to work out the next rung of the
// ladder. Scope is in the key because a user ladder and a community ladder are
// counted separately.
createIndexSafe(
  db.content_offenses,
  { scope: 1, userId: 1, status: 1 },
  { name: "content_offenses_user_idx", background: true }
);

createIndexSafe(
  db.content_offenses,
  { scope: 1, communityId: 1, status: 1 },
  { name: "content_offenses_community_idx", background: true }
);

// Communities under a moderation delisting are excluded from every discovery
// surface, so the exclusion is on the hot path of browse and search.
createIndexSafe(
  db.communities,
  { "community.listingSuspension.until": 1 },
  { name: "communities_listing_suspension_idx", background: true }
);

// Reports pointing at one piece of content: used to show a target's report
// history on the content itself, and to find every report about a comment when
// it is taken down.
createIndexSafe(
  db.reports,
  { "target.kind": 1, "target.id": 1 },
  { name: "reports_target_idx", background: true }
);

// Finance tab (owner-only). Tag names and merchant rules are unique, so a
// double-click cannot create two "Steam" tags or two rules for one merchant.
// The transaction list filters by date and tag, and rules match on merchant.
createIndexSafe(
  db.finance_tags,
  { name_key: 1 },
  { name: "finance_tags_name_key_unique", unique: true, background: true }
);
createIndexSafe(
  db.finance_tag_rules,
  { merchant_key: 1 },
  { name: "finance_tag_rules_merchant_key_unique", unique: true, background: true }
);
createIndexSafe(
  db.bank_transactions,
  { date: -1, transaction_id: -1 },
  { name: "bank_transactions_date_idx", background: true }
);
createIndexSafe(
  db.bank_transactions,
  { merchant_key: 1, tag_id: 1 },
  { name: "bank_transactions_merchant_tag_idx", background: true }
);

// The content creator program looks up a creator's live entitlements on every
// dashboard load, and the community-promotion transfer claims the active one
// with a guarded FindOneAndUpdate on exactly this key. NOT unique: the
// one-active-community-entitlement rule is enforced by that atomic claim, and a
// unique index would also have to account for every revoked historical row, so
// it could fail to build on existing data.
createIndexSafe(
  db.content_creator_entitlements,
  { contentCreatorId: 1, targetType: 1, active: 1 },
  { name: "cc_entitlements_creator_target_active_idx", background: true }
);

// Every creator-facing content creator endpoint resolves the caller's own
// creator document by this pair: the profile update, the follower sync, and the
// per-platform resync and re-verify handlers. It is the hot path on the creator
// dashboard and was an unindexed collection scan.
createIndexSafe(
  db.content_creators,
  { userId: 1, status: 1 },
  { name: "cc_creators_user_status_idx", background: true }
);

// ---------------------------------------------------------------------------
// Developer API (docs/DEVELOPER_API.md)
// ---------------------------------------------------------------------------

// The hot path. Every third-party request looks a key up by the SHA-256 of what
// it presented, so this index is on the critical path of the whole surface.
// Unique because two keys hashing the same would mean a collision in SHA-256,
// and if that ever happened we would want the insert to fail loudly.
createIndexSafe(
  db.developer_api_keys,
  { keyHash: 1 },
  { name: "dev_api_keys_hash_idx", unique: true, background: true }
);

// The developer's own key list, and the plan's key-count check on creation.
createIndexSafe(
  db.developer_api_keys,
  { developerId: 1, status: 1 },
  { name: "dev_api_keys_developer_status_idx", background: true }
);

// One developer account per LPC user.
createIndexSafe(
  db.developer_accounts,
  { userId: 1 },
  { name: "dev_accounts_user_idx", unique: true, background: true }
);

// Checked on every request that names a community: is this key allowed in here.
createIndexSafe(
  db.developer_community_grants,
  { keyId: 1, communityId: 1 },
  { name: "dev_grants_key_community_idx", unique: true, background: true }
);

// The community owner's view: every key with access to my community.
createIndexSafe(
  db.developer_community_grants,
  { communityId: 1, status: 1 },
  { name: "dev_grants_community_status_idx", background: true }
);

// The usage dashboard's range query. Reads and writes of a single day go by
// _id, which needs no index.
createIndexSafe(
  db.developer_api_usage,
  { keyId: 1, day: 1 },
  { name: "dev_usage_key_day_idx", background: true }
);

// Usage rows keep 400 days so the dashboard can show a year, then expire.
createIndexSafe(
  db.developer_api_usage,
  { expiresAt: 1 },
  { name: "dev_usage_ttl_idx", expireAfterSeconds: 0, background: true }
);

// The per-minute burst counters. Written and read by _id; this index only
// exists so Mongo sweeps them. Without it the collection would grow by one
// document per key per active minute, forever.
createIndexSafe(
  db.developer_api_rate,
  { expiresAt: 1 },
  { name: "dev_rate_ttl_idx", expireAfterSeconds: 0, background: true }
);

// The identity map. Unique is load-bearing, not just an optimisation: it is
// what makes a player upsert idempotent, and what settles two mods racing on
// the same player (one insert wins, the loser re-reads the winner's row).
createIndexSafe(
  db.player_identities,
  { provider: 1, identifier: 1 },
  { name: "player_identities_provider_identifier_idx", unique: true, background: true }
);

// "Which players did this developer create", for support and for cleaning up
// after a misbehaving key.
createIndexSafe(
  db.player_identities,
  { createdByKeyId: 1 },
  { name: "player_identities_key_idx", background: true }
);

// Every LPC user's identities, for the claim flow and the account page.
createIndexSafe(
  db.player_identities,
  { userId: 1 },
  { name: "player_identities_user_idx", background: true }
);

// Claim codes are looked up by hash when a player redeems one.
createIndexSafe(
  db.developer_claim_codes,
  { codeHash: 1 },
  { name: "dev_claim_codes_hash_idx", unique: true, background: true }
);

// A claim code that is never used disappears on its own.
createIndexSafe(
  db.developer_claim_codes,
  { expiresAt: 1 },
  { name: "dev_claim_codes_ttl_idx", expireAfterSeconds: 0, background: true }
);

// The lookup that makes every dispatch write idempotent. A game server
// reconnecting and replaying its queue resolves each incident by its own id,
// so this runs on every call it sends.
//
// Not unique: the fields are absent on every call made through the website,
// and a unique index over a sparse triple would collide on all of them.
// Uniqueness is enforced in the handler, which is also where a duplicate turns
// into an update rather than an error.
createIndexSafe(
  db.calls,
  { "call.communityID": 1, "call.source": 1, "call.externalId": 1 },
  { name: "calls_community_source_external_idx", background: true }
);

print("\n=== All indexes (including Performance Advisor recommendations) processed ===");


// ---- Sign in with Google and Apple ----

// The identity key. Unique on (provider, subject) is what makes "one provider
// account signs into one LPC account" a property of the data: two concurrent
// sign-ups for the same Google account cannot both create an account, and the
// loser re-reads the winner's row.
//
// Subject, never email. People change their Google address, Apple hands out a
// different relay address per app, and two providers can report the same
// address for different people.
createIndexSafe(
  db.auth_identities,
  { provider: 1, subject: 1 },
  { name: "auth_identities_provider_subject_idx", unique: true, background: true }
);

// "How can this account be signed into" — read on every settings page load and
// by the guard that refuses to remove the last sign-in method.
createIndexSafe(
  db.auth_identities,
  { userId: 1 },
  { name: "auth_identities_user_idx", background: true }
);

// ---- Developer API phase 3: report drafts, warrant requests, NPCs ----

// A draft is addressed by the integration's own id, and this index is what
// makes the upsert idempotent rather than merely usually-idempotent: two
// retries racing cannot both insert, so a reconnect and queue replay cannot
// put a second draft in a reviewer's queue.
createIndexSafe(
  db.developer_report_drafts,
  { communityId: 1, sourceName: 1, externalId: 1 },
  { name: "dev_report_drafts_external_idx", unique: true, background: true }
);

// A key reading back its own drafts, newest first. _id is in the key so the
// sort is a total order: a paged list sorted only by createdAt repeats and
// omits rows when several drafts share a timestamp, which a game server
// writing in bursts produces constantly.
createIndexSafe(
  db.developer_report_drafts,
  { communityId: 1, "source.keyId": 1, createdAt: -1, _id: -1 },
  { name: "dev_report_drafts_key_recent_idx", background: true }
);

// The reviewer's queue on the website: what is still waiting in my community.
createIndexSafe(
  db.developer_report_drafts,
  { communityId: 1, status: 1, createdAt: -1 },
  { name: "dev_report_drafts_status_idx", background: true }
);

// A warrant requested through a key, by the integration's own id. Not unique:
// the warrants collection holds every warrant a community has ever had and
// almost none of them carry these fields, so a unique index would collide on
// the missing-value key. Idempotency here is enforced by the handler's lookup;
// the index is what makes that lookup one seek instead of a collection scan.
createIndexSafe(
  db.warrants,
  { "warrant.activeCommunityID": 1, "warrant.source": 1, "warrant.externalId": 1 },
  { name: "warrants_external_ref_idx", background: true, sparse: true }
);

// "Is there a warrant out for this person" — the question a game server asks
// on every stop, and the one that was a scan before this index.
createIndexSafe(
  db.warrants,
  { "warrant.activeCommunityID": 1, "warrant.accusedID": 1, "warrant.status": 1 },
  { name: "warrants_community_accused_status_idx", background: true }
);

// Finding a key's simulated records to remove them. Sparse because only the
// rows a Developer API key created carry a source at all, which on any real
// community is a small fraction of the collection.
["civilians", "vehicles", "firearms"].forEach(function (name) {
  var wrapper = name.slice(0, -1);
  var spec = {};
  spec[wrapper + ".source.keyId"] = 1;
  spec[wrapper + ".source.synthetic"] = 1;
  createIndexSafe(db[name], spec, {
    name: name + "_dev_source_synthetic_idx",
    background: true,
    sparse: true,
  });
});

// ---- Developer API phase 3b: activity, events, webhooks ----

// The key's own feed, and the console's view of it. Newest first, with _id in
// the key so the sort is a total order — a paged feed sorted only by a
// timestamp repeats and omits rows when several requests land in the same
// millisecond, which on a game server's tick is constantly.
createIndexSafe(
  db.developer_api_activity,
  { keyId: 1, at: -1, _id: -1 },
  { name: "dev_activity_key_recent_idx", background: true }
);

// "What did my key do in that community", and the outcome filter that answers
// "show me what was refused".
createIndexSafe(
  db.developer_api_activity,
  { keyId: 1, communityId: 1, at: -1 },
  { name: "dev_activity_key_community_idx", background: true }
);
createIndexSafe(
  db.developer_api_activity,
  { keyId: 1, outcome: 1, at: -1 },
  { name: "dev_activity_key_outcome_idx", background: true }
);

// Looking one row up by the request id a developer quoted in a ticket. This is
// the whole reason the id is on every response.
createIndexSafe(
  db.developer_api_activity,
  { requestId: 1 },
  { name: "dev_activity_request_idx", background: true }
);

// The published 30-day retention. Enforced by Mongo rather than by a job: a
// retention window that depends on a cron running is one that quietly stops
// being true the first time the cron is wedged.
createIndexSafe(
  db.developer_api_activity,
  { expiresAt: 1 },
  { name: "dev_activity_ttl_idx", expireAfterSeconds: 0, background: true }
);

// The change feed. Exactly the shape both readers use — the cursor endpoint
// and the webhook worker — which is "this community, _id greater than this one,
// in _id order". The type is in the key so a filtered subscription is still one
// index scan rather than a scan plus a filter.
createIndexSafe(
  db.developer_api_events,
  { communityId: 1, _id: 1 },
  { name: "dev_events_community_cursor_idx", background: true }
);
createIndexSafe(
  db.developer_api_events,
  { communityId: 1, type: 1, _id: 1 },
  { name: "dev_events_community_type_cursor_idx", background: true }
);

// Seven days, published. Shorter than the activity feed on purpose: a cursor
// staler than this means the client should re-read current state rather than
// replay a week, and the docs say so.
createIndexSafe(
  db.developer_api_events,
  { expiresAt: 1 },
  { name: "dev_events_ttl_idx", expireAfterSeconds: 0, background: true }
);

// The delivery worker's own sweep: every active endpoint, once a minute.
createIndexSafe(
  db.developer_webhooks,
  { status: 1 },
  { name: "dev_webhooks_status_idx", background: true }
);

// The console's list, and the per-key limit check on create.
createIndexSafe(
  db.developer_webhooks,
  { keyId: 1, createdAt: 1 },
  { name: "dev_webhooks_key_idx", background: true }
);

// "Why is my endpoint not receiving anything" — the attempt log, newest first.
createIndexSafe(
  db.developer_webhook_deliveries,
  { webhookId: 1, at: -1, _id: -1 },
  { name: "dev_webhook_deliveries_recent_idx", background: true }
);
createIndexSafe(
  db.developer_webhook_deliveries,
  { expiresAt: 1 },
  { name: "dev_webhook_deliveries_ttl_idx", expireAfterSeconds: 0, background: true }
);
