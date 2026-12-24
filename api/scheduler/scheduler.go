package scheduler

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/linesmerrill/police-cad-api/api/shiftpush"
	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
	templates "github.com/linesmerrill/police-cad-api/templates/html"
	"github.com/robfig/cron/v3"
	"github.com/sendgrid/sendgrid-go"
	"github.com/sendgrid/sendgrid-go/helpers/mail"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.uber.org/zap"
)

// Scheduler handles periodic background jobs for the content creator program
type Scheduler struct {
	cron     *cron.Cron
	CCDB     databases.ContentCreatorDatabase
	SnapDB   databases.ContentCreatorSnapshotDatabase
	EntDB    databases.ContentCreatorEntitlementDatabase
	UDB      databases.UserDatabase
	CDB      databases.CommunityDatabase
	LockDB   databases.SchedulerLockDatabase
	DBHelper databases.DatabaseHelper
	// JobStateDB holds what a job must remember between ticks, such as a run
	// of consecutive GitHub failures. Separate from LockDB because the lock is
	// deleted when the job finishes and this has to outlive it. Nil falls back
	// to an in-memory count, which is correct on one dyno.
	JobStateDB databases.SchedulerJobStateDatabase
	// Economy
	SessionDB  databases.ClockSessionDatabase
	InboxDB    databases.InboxItemDatabase
	CivDB      databases.CivilianDatabase
	// Courts: filing citations and arrests nobody answered.
	CourtDB databases.CourtCaseDatabase
	ARDB    databases.ArrestReportDatabase
	// Discord bot liveness: the heartbeat document and its alert state.
	BotHealthDB databases.BotHealthDatabase
	// Developer API webhooks: the endpoints, the event log they read forward
	// through, the attempt log, and the grants re-checked per delivery.
	//
	// All four nil-checked at the top of the job, so a deployment without the
	// Developer API simply never registers it.
	WebhookDB         databases.DeveloperWebhookDatabase
	WebhookDeliveryDB databases.DeveloperWebhookDeliveryDatabase
	EventDB           databases.DeveloperEventDatabase
	GrantDB           databases.DeveloperGrantDatabase
	// The key and its developer account, re-read before each endpoint's run.
	// Revoking a key stops its requests on the next call and has to stop its
	// deliveries too; suspending a developer stops every key they hold.
	KeyDB        databases.DeveloperAPIKeyDatabase
	DevAccountDB databases.DeveloperAccountDatabase
	// ShiftPush updates the shift shown on members' lock screens. Nil-safe.
	ShiftPush  *shiftpush.Service
	instanceID string

	// Per-job run stats for /health/scheduler. Multiple jobs may run in
	// parallel goroutines, so all access goes through jobStatsMu.
	jobStatsMu sync.Mutex
	jobStats   map[string]*JobStat
}

// NewScheduler creates a new scheduler instance
func NewScheduler(
	ccDB databases.ContentCreatorDatabase,
	snapDB databases.ContentCreatorSnapshotDatabase,
	entDB databases.ContentCreatorEntitlementDatabase,
	uDB databases.UserDatabase,
	cDB databases.CommunityDatabase,
	lockDB databases.SchedulerLockDatabase,
	dbHelper databases.DatabaseHelper,
	sessionDB databases.ClockSessionDatabase,
	inboxDB databases.InboxItemDatabase,
	civDB databases.CivilianDatabase,
	courtDB databases.CourtCaseDatabase,
	arDB databases.ArrestReportDatabase,
	botHealthDB databases.BotHealthDatabase,
) *Scheduler {
	// Generate a unique instance ID for this pod
	instanceID := os.Getenv("DYNO") // Heroku sets this to "web.1", "web.2", etc.
	if instanceID == "" {
		instanceID = fmt.Sprintf("instance-%d", time.Now().UnixNano())
	}

	// The job-state store is derived from the same helper rather than being a
	// fourteenth parameter. Nil only in tests, which fall back to memory.
	var jobStateDB databases.SchedulerJobStateDatabase
	if dbHelper != nil {
		jobStateDB = databases.NewSchedulerJobStateDatabase(dbHelper)
	}

	return &Scheduler{
		cron:        cron.New(cron.WithLocation(time.UTC)),
		CCDB:        ccDB,
		SnapDB:      snapDB,
		EntDB:       entDB,
		UDB:         uDB,
		CDB:         cDB,
		LockDB:      lockDB,
		DBHelper:    dbHelper,
		JobStateDB:  jobStateDB,
		SessionDB:   sessionDB,
		InboxDB:     inboxDB,
		CivDB:       civDB,
		CourtDB:     courtDB,
		ARDB:        arDB,
		BotHealthDB: botHealthDB,
		instanceID:  instanceID,
		jobStats:    map[string]*JobStat{},
	}
}

const shiftPushJobName = "refreshShiftActivities"

// WithShiftPush wires the lock-screen shift updates and registers their job:
// one dyno at a time.
func (s *Scheduler) WithShiftPush(svc *shiftpush.Service) *Scheduler {
	s.ShiftPush = svc
	if svc != nil {
		s.AddJob(shiftPushJobName, "@every "+shiftpush.TickEvery.String(), func() {
			s.RunLocked(shiftPushJobName, "shift_activity_refresh", 55*time.Second, svc.Tick)
		})
	}
	return s
}

// WithDeveloperWebhooks wires the stores the webhook delivery job needs.
//
// A setter rather than four more parameters on NewScheduler, which already
// takes thirteen. Called from main after construction; leaving it uncalled
// means the job never registers, which is what a deployment without the
// Developer API wants.
func (s *Scheduler) WithDeveloperWebhooks(
	webhookDB databases.DeveloperWebhookDatabase,
	deliveryDB databases.DeveloperWebhookDeliveryDatabase,
	eventDB databases.DeveloperEventDatabase,
	grantDB databases.DeveloperGrantDatabase,
	keyDB databases.DeveloperAPIKeyDatabase,
	accountDB databases.DeveloperAccountDatabase,
) *Scheduler {
	s.WebhookDB = webhookDB
	s.WebhookDeliveryDB = deliveryDB
	s.EventDB = eventDB
	s.GrantDB = grantDB
	s.KeyDB = keyDB
	s.DevAccountDB = accountDB
	return s
}

// Start begins the scheduler with all registered jobs
func (s *Scheduler) Start() {
	// Process grace period expirations and send reminders daily at 3 AM UTC
	const gracePeriodSchedule = "0 3 * * *"
	if _, err := s.cron.AddFunc(gracePeriodSchedule, s.processGracePeriods); err != nil {
		zap.S().Errorw("failed to register grace period job", "error", err)
	} else {
		s.registerJob("processGracePeriods", gracePeriodSchedule)
	}

	// Check for creators who need grace period warnings every 3 days at 2 AM UTC
	// This catches creators whose follower counts may have dropped
	const checkCreatorsSchedule = "0 2 */3 * *"
	if _, err := s.cron.AddFunc(checkCreatorsSchedule, s.checkAllCreators); err != nil {
		zap.S().Errorw("failed to register creator check job", "error", err)
	} else {
		s.registerJob("checkAllCreators", checkCreatorsSchedule)
	}

	// Developer API webhooks: hand queued events to their endpoints every
	// minute. Registers only when the stores are wired, so a deployment
	// without the Developer API never runs it.
	if s.WebhookDB != nil && s.EventDB != nil {
		const webhookSchedule = "@every 1m"
		if _, err := s.cron.AddFunc(webhookSchedule, s.deliverDeveloperWebhooks); err != nil {
			zap.S().Errorw("failed to register developer webhook delivery", "error", err)
		} else {
			s.registerJob("deliverDeveloperWebhooks", webhookSchedule)
		}
	}

	// Economy: sweep stale clock sessions every minute (only registers if DB present)
	if s.SessionDB != nil {
		const staleSessionSchedule = "@every 1m"
		if _, err := s.cron.AddFunc(staleSessionSchedule, s.staleSessionSweep); err != nil {
			zap.S().Errorw("failed to register stale session sweep", "error", err)
		} else {
			s.registerJob("staleSessionSweep", staleSessionSchedule)
		}
	}
	// Economy: flip overdue inbox items to delinquent every 5 minutes
	if s.InboxDB != nil {
		const inboxDelinquencySchedule = "@every 5m"
		if _, err := s.cron.AddFunc(inboxDelinquencySchedule, s.inboxDelinquencyTick); err != nil {
			zap.S().Errorw("failed to register inbox delinquency tick", "error", err)
		} else {
			s.registerJob("inboxDelinquencyTick", inboxDelinquencySchedule)
		}
	}

	// Courts: file unanswered citations and arrests so a judge can see them.
	// Hourly is plenty — the window is measured in days.
	if s.CourtDB != nil && s.CivDB != nil && s.CDB != nil {
		const courtFTRSchedule = "0 * * * *"
		if _, err := s.cron.AddFunc(courtFTRSchedule, s.courtFailureToRespondSweep); err != nil {
			zap.S().Errorw("failed to register court failure-to-respond sweep", "error", err)
		} else {
			s.registerJob("courtFailureToRespondSweep", courtFTRSchedule)
		}
	}

	// Community soft-delete sweep: reminders + hard-deletes for elapsed grace periods.
	// Hourly, so the final reminder lands 23-24h before the deadline and the
	// hard-delete follows the deadline within the hour. A daily run sent the
	// "24 hours" reminder anywhere from 24h to minutes before, and deleted up
	// to a day late.
	if s.CDB != nil && s.DBHelper != nil {
		const communityPendingSchedule = "0 * * * *"
		if _, err := s.cron.AddFunc(communityPendingSchedule, s.processCommunityPendingDeletions); err != nil {
			zap.S().Errorw("failed to register community pending-deletion job", "error", err)
		} else {
			s.registerJob("processCommunityPendingDeletions", communityPendingSchedule)
		}
	}

	// Discord bot liveness. Every minute, because the whole point is noticing
	// an outage in minutes rather than when a support ticket arrives. RunLocked
	// so that on a multi-dyno deploy only one instance does the work.
	if s.BotHealthDB != nil && s.LockDB != nil {
		if _, err := s.cron.AddFunc(botHealthSchedule, func() {
			s.RunLocked(botHealthJobName, botHealthLockKey, botHealthJobTTL, s.checkDiscordBotHealth)
		}); err != nil {
			zap.S().Errorw("failed to register discord bot health check", "error", err)
		} else {
			s.registerJob(botHealthJobName, botHealthSchedule)
		}
	}

	// Status page: GitHub throttles the status repo's own 5-minute schedule down
	// to a handful of runs a day, so the checks are asked for from here. Only
	// registers when a dispatch token is set, so local dev and preview apps
	// never touch the real status page.
	if statusDispatchConfigured() && s.LockDB != nil {
		if _, err := s.cron.AddFunc(statusDispatchSchedule, func() {
			s.RunLocked(statusDispatchJobName, statusDispatchLockKey, statusDispatchJobTTL, s.dispatchStatusPageWorkflows)
		}); err != nil {
			zap.S().Errorw("failed to register status page dispatch", "error", err)
		} else {
			s.registerJob(statusDispatchJobName, statusDispatchSchedule)
		}
	}

	s.cron.Start()
	zap.S().Info("Content creator scheduler started")
}

// AddJob registers an extra periodic job.
//
// The scheduler is constructed from the handlers package, so a job whose work
// lives in handlers (creator application screening, which needs the application
// store and the admin email helpers) cannot be a method here without an import
// cycle. Handlers registers it through this instead.
//
// Safe before or after Start: robfig/cron accepts entries on a running cron.
func (s *Scheduler) AddJob(name, spec string, fn func()) {
	if _, err := s.cron.AddFunc(spec, fn); err != nil {
		zap.S().Errorw("failed to register job", "job", name, "schedule", spec, "error", err)
		return
	}
	s.registerJob(name, spec)
}

// InstanceID exposes the dyno identity so externally registered jobs can report
// it in cron alerts the same way built-in ones do.
func (s *Scheduler) InstanceID() string { return s.instanceID }

// RunLocked runs fn under the same distributed lock, stats and Discord alerting
// the built-in jobs use. Externally registered jobs go through this so they
// cannot double-run across dynos or fail silently.
func (s *Scheduler) RunLocked(jobName, lockKey string, ttl time.Duration, fn func(context.Context) error) {
	s.recordStart(jobName)

	ctx, cancel := context.WithTimeout(context.Background(), ttl)
	defer cancel()

	acquired, err := s.LockDB.TryAcquireLock(ctx, lockKey, s.instanceID, ttl)
	if err != nil {
		zap.S().Errorw("failed to acquire lock", "job", jobName, "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "lock_acquire"})
		return
	}
	if !acquired {
		zap.S().Debugw("another instance holds the lock, skipping", "job", jobName)
		return
	}
	defer s.LockDB.ReleaseLock(ctx, lockKey, s.instanceID)

	if err := fn(ctx); err != nil {
		zap.S().Errorw("job failed", "job", jobName, "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "run"})
		return
	}
	s.recordSuccess(jobName)
}

// Stop gracefully stops the scheduler
func (s *Scheduler) Stop() {
	ctx := s.cron.Stop()
	<-ctx.Done()
	zap.S().Info("Content creator scheduler stopped")
}

// processGracePeriods handles grace period expirations and sends reminder emails
func (s *Scheduler) processGracePeriods() {
	const jobName = "processGracePeriods"
	s.recordStart(jobName)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Try to acquire distributed lock (10 minute TTL)
	acquired, err := s.LockDB.TryAcquireLock(ctx, "grace_period_job", s.instanceID, 10*time.Minute)
	if err != nil {
		zap.S().Errorw("failed to acquire lock for grace period job", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "lock_acquire"})
		return
	}
	if !acquired {
		zap.S().Debug("Grace period job already running on another instance, skipping")
		s.recordSkipped(jobName)
		return
	}
	defer s.LockDB.ReleaseLock(ctx, "grace_period_job", s.instanceID)

	now := time.Now()
	oneDayFromNow := now.Add(24 * time.Hour)

	zap.S().Infow("Running grace period processing job", "instance", s.instanceID)

	// Find creators whose grace period has expired
	expiredFilter := bson.M{
		"status":            "warned",
		"gracePeriodEndsAt": bson.M{"$lt": primitive.NewDateTimeFromTime(now)},
	}

	cursor, err := s.CCDB.Find(ctx, expiredFilter)
	if err != nil {
		zap.S().Errorw("failed to find expired grace periods", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "expired_find"})
		return
	}

	var expiredCreators []models.ContentCreator
	if err := cursor.All(ctx, &expiredCreators); err != nil {
		zap.S().Errorw("failed to decode expired creators", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "expired_decode"})
		return
	}
	cursor.Close(ctx)

	// Process each expired creator
	for _, creator := range expiredCreators {
		s.processExpiredCreator(ctx, creator)
	}

	// Find creators whose grace period ends in the next 24 hours (for reminder)
	reminderFilter := bson.M{
		"status": "warned",
		"gracePeriodEndsAt": bson.M{
			"$gt": primitive.NewDateTimeFromTime(now),
			"$lt": primitive.NewDateTimeFromTime(oneDayFromNow),
		},
		"gracePeriodNotifiedAt": nil, // Haven't sent reminder yet
	}

	cursor, err = s.CCDB.Find(ctx, reminderFilter)
	if err != nil {
		zap.S().Errorw("failed to find creators needing reminder", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "reminder_find"})
		return
	}

	var reminderCreators []models.ContentCreator
	if err := cursor.All(ctx, &reminderCreators); err != nil {
		zap.S().Errorw("failed to decode reminder creators", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "reminder_decode"})
		return
	}
	cursor.Close(ctx)

	// Send reminder emails
	for _, creator := range reminderCreators {
		s.sendReminderEmail(ctx, creator)
	}

	s.recordSuccess(jobName)
	zap.S().Infow("Grace period processing complete",
		"expiredProcessed", len(expiredCreators),
		"remindersSent", len(reminderCreators),
	)
}

// processExpiredCreator handles a creator whose grace period has expired
func (s *Scheduler) processExpiredCreator(ctx context.Context, creator models.ContentCreator) {
	// Check if they've recovered (maxFollowers >= models.MinFollowers)
	maxFollowers := 0
	for _, p := range creator.Platforms {
		if p.FollowerCount > maxFollowers {
			maxFollowers = p.FollowerCount
		}
	}

	now := primitive.NewDateTimeFromTime(time.Now())

	if maxFollowers >= models.MinFollowers {
		// They recovered! Clear grace period and restore to active
		update := bson.M{
			"$set": bson.M{
				"status":                "active",
				"gracePeriodStartedAt":  nil,
				"gracePeriodEndsAt":     nil,
				"gracePeriodNotifiedAt": nil,
				"warningReason":         "",
				"warningMessage":        "",
				"warnedAt":              nil,
				"updatedAt":             now,
			},
		}
		err := s.CCDB.UpdateOne(ctx, bson.M{"_id": creator.ID}, update)
		if err != nil {
			zap.S().Errorw("failed to restore creator", "error", err, "creatorId", creator.ID.Hex())
			return
		}

		// Send recovery email
		if creator.UserID != nil {
			go s.sendRecoveryEmail(ctx, *creator.UserID, creator.DisplayName, maxFollowers)
		}

		zap.S().Infow("Creator recovered during grace period check",
			"creatorId", creator.ID.Hex(),
			"maxFollowers", maxFollowers,
		)
		return
	}

	// They didn't recover - remove them
	s.removeCreator(ctx, creator, fmt.Sprintf("Follower count remained below %d for 30 days", models.MinFollowers))
}

// removeCreator removes a creator from the program
func (s *Scheduler) removeCreator(ctx context.Context, creator models.ContentCreator, reason string) {
	now := primitive.NewDateTimeFromTime(time.Now())

	// Update creator status to removed
	update := bson.M{
		"$set": bson.M{
			"status":                "removed",
			"removalReason":         reason,
			"removedAt":             now,
			"gracePeriodStartedAt":  nil,
			"gracePeriodEndsAt":     nil,
			"gracePeriodNotifiedAt": nil,
			"updatedAt":             now,
		},
	}

	err := s.CCDB.UpdateOne(ctx, bson.M{"_id": creator.ID}, update)
	if err != nil {
		zap.S().Errorw("failed to remove creator", "error", err, "creatorId", creator.ID.Hex())
		return
	}

	// Revoke all active entitlements
	entitlementUpdate := bson.M{
		"$set": bson.M{
			"active":       false,
			"revokedAt":    now,
			"revokeReason": "Creator removed from program: " + reason,
			"updatedAt":    now,
		},
	}
	err = s.EntDB.UpdateMany(ctx, bson.M{
		"contentCreatorId": creator.ID,
		"active":           true,
	}, entitlementUpdate)
	if err != nil {
		zap.S().Errorw("failed to revoke entitlements", "error", err, "creatorId", creator.ID.Hex())
	}

	// Update user's subscription if they have a personal entitlement
	if creator.UserID != nil {
		userUpdate := bson.M{
			"$set": bson.M{
				"user.subscription.plan":      "",
				"user.subscription.active":    false,
				"user.subscription.id":        "",
				"user.subscription.updatedAt": now,
			},
		}
		// Only update if the subscription was from content creator program
		_, err = s.UDB.UpdateOne(ctx, bson.M{
			"_id":                  *creator.UserID,
			"user.subscription.id": "cc_program_" + creator.ID.Hex(),
		}, userUpdate)
		if err != nil {
			zap.S().Warnw("failed to update user subscription", "error", err, "userId", creator.UserID.Hex())
		}
	}

	// Update community subscription if they have a community entitlement
	communityEnt, _ := s.EntDB.FindOne(ctx, bson.M{
		"contentCreatorId": creator.ID,
		"targetType":       "community",
	})
	if communityEnt != nil {
		communityUpdate := bson.M{
			"$set": bson.M{
				"community.subscription.plan":      "",
				"community.subscription.active":    false,
				"community.subscription.id":        "",
				"community.subscription.updatedAt": now,
			},
		}
		err = s.CDB.UpdateOne(ctx, bson.M{
			"_id":                       communityEnt.TargetID,
			"community.subscription.id": "cc_program_" + creator.ID.Hex(),
		}, communityUpdate)
		if err != nil {
			zap.S().Warnw("failed to update community subscription", "error", err, "communityId", communityEnt.TargetID.Hex())
		}
	}

	// Send removal email
	if creator.UserID != nil {
		go s.sendRemovalEmail(ctx, *creator.UserID, creator.DisplayName, reason)
	}

	zap.S().Infow("Creator removed from program",
		"creatorId", creator.ID.Hex(),
		"reason", reason,
	)
}

// checkAllCreators periodically checks all active creators for low follower counts
// This catches cases where followers may have dropped since their last sync
func (s *Scheduler) checkAllCreators() {
	const jobName = "checkAllCreators"
	s.recordStart(jobName)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Try to acquire distributed lock (15 minute TTL)
	acquired, err := s.LockDB.TryAcquireLock(ctx, "check_all_creators_job", s.instanceID, 15*time.Minute)
	if err != nil {
		zap.S().Errorw("failed to acquire lock for creator check job", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "lock_acquire"})
		return
	}
	if !acquired {
		zap.S().Debug("Creator check job already running on another instance, skipping")
		s.recordSkipped(jobName)
		return
	}
	defer s.LockDB.ReleaseLock(ctx, "check_all_creators_job", s.instanceID)

	zap.S().Infow("Running periodic creator follower check", "instance", s.instanceID)

	// Find active creators who haven't been synced in the last 3 days
	// and aren't already in a grace period
	threeDaysAgo := time.Now().Add(-3 * 24 * time.Hour)
	filter := bson.M{
		"status":               "active",
		"gracePeriodStartedAt": nil,
		"$or": []bson.M{
			{"lastSyncedAt": nil},
			{"lastSyncedAt": bson.M{"$lt": primitive.NewDateTimeFromTime(threeDaysAgo)}},
		},
	}

	cursor, err := s.CCDB.Find(ctx, filter)
	if err != nil {
		zap.S().Errorw("failed to find creators for check", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "find"})
		return
	}

	var creators []models.ContentCreator
	if err := cursor.All(ctx, &creators); err != nil {
		zap.S().Errorw("failed to decode creators", "error", err)
		s.recordError(jobName, err)
		SendCronAlert(s.instanceID, jobName, err, map[string]string{"phase": "decode"})
		return
	}
	cursor.Close(ctx)

	lowFollowerCount := 0
	for _, creator := range creators {
		maxFollowers := 0
		for _, p := range creator.Platforms {
			if p.FollowerCount > maxFollowers {
				maxFollowers = p.FollowerCount
			}
		}

		// Below the program minimum: start the grace period.
		if maxFollowers < models.MinFollowers {
			s.startGracePeriod(ctx, creator, maxFollowers)
			lowFollowerCount++
		}
	}

	s.recordSuccess(jobName)
	zap.S().Infow("Periodic creator check complete",
		"creatorsChecked", len(creators),
		"lowFollowersFound", lowFollowerCount,
	)
}

// startGracePeriod initiates the grace period for a creator with low followers
func (s *Scheduler) startGracePeriod(ctx context.Context, creator models.ContentCreator, maxFollowers int) {
	now := primitive.NewDateTimeFromTime(time.Now())
	gracePeriodEnd := primitive.NewDateTimeFromTime(time.Now().Add(30 * 24 * time.Hour))
	warning := fmt.Sprintf(
		"Your highest follower count is below our minimum requirement of %d. You have 30 days to increase your followers or your creator account will be removed.",
		models.MinFollowers)

	update := bson.M{
		"$set": bson.M{
			"status":               "warned",
			"gracePeriodStartedAt": now,
			"gracePeriodEndsAt":    gracePeriodEnd,
			"warningReason":        "low_followers",
			"warningMessage":       warning,
			"warnedAt":             now,
			"updatedAt":            now,
		},
	}

	err := s.CCDB.UpdateOne(ctx, bson.M{"_id": creator.ID}, update)
	if err != nil {
		zap.S().Errorw("failed to start grace period", "error", err, "creatorId", creator.ID.Hex())
		return
	}

	// Send warning email
	if creator.UserID != nil {
		go s.sendLowFollowerWarningEmail(ctx, *creator.UserID, creator.DisplayName, maxFollowers, models.MinFollowers, 30)
	}

	zap.S().Infow("Started grace period for creator",
		"creatorId", creator.ID.Hex(),
		"maxFollowers", maxFollowers,
	)
}

// --- Email Helper Functions ---

func (s *Scheduler) sendEmail(toEmail, toName, subject, htmlContent, plainText string) error {
	from := mail.NewEmail("Lines Police CAD", "no-reply@linespolice-cad.com")
	to := mail.NewEmail(toName, toEmail)
	message := mail.NewSingleEmail(from, subject, to, plainText, htmlContent)
	client := sendgrid.NewSendClient(os.Getenv("SENDGRID_API_KEY"))
	response, err := client.Send(message)
	if err != nil {
		return err
	}
	if response.StatusCode >= 400 {
		zap.S().Errorw("sendgrid returned error status", "status", response.StatusCode, "body", response.Body)
	}
	return nil
}

func (s *Scheduler) getUserEmail(ctx context.Context, userID primitive.ObjectID) (email, name string) {
	var user struct {
		Details struct {
			Email    string `bson:"email"`
			Username string `bson:"username"`
		} `bson:"user"`
	}
	err := s.UDB.FindOne(ctx, bson.M{"_id": userID}).Decode(&user)
	if err != nil || user.Details.Email == "" {
		return "", ""
	}
	return user.Details.Email, user.Details.Username
}

func (s *Scheduler) sendLowFollowerWarningEmail(ctx context.Context, userID primitive.ObjectID, displayName string, currentFollowers, threshold, gracePeriodDays int) {
	email, _ := s.getUserEmail(ctx, userID)
	if email == "" {
		return
	}

	subject := "Action Required: Follower Count Below Minimum - Lines Police CAD"
	htmlContent := templates.RenderLowFollowerWarningEmail(displayName, currentFollowers, threshold, gracePeriodDays)
	plainText := "Your follower count has dropped below our minimum requirement. Please visit your dashboard to learn more."

	if err := s.sendEmail(email, displayName, subject, htmlContent, plainText); err != nil {
		zap.S().Errorw("failed to send low follower warning email", "error", err, "userId", userID.Hex())
	}
}

func (s *Scheduler) sendReminderEmail(ctx context.Context, creator models.ContentCreator) {
	if creator.UserID == nil {
		return
	}

	email, _ := s.getUserEmail(ctx, *creator.UserID)
	if email == "" {
		return
	}

	maxFollowers := 0
	for _, p := range creator.Platforms {
		if p.FollowerCount > maxFollowers {
			maxFollowers = p.FollowerCount
		}
	}

	subject := "Final Reminder: Creator Account Removal Tomorrow - Lines Police CAD"
	htmlContent := templates.RenderGracePeriodReminderEmail(creator.DisplayName, maxFollowers, models.MinFollowers)
	plainText := "This is your final reminder. Your creator account will be removed tomorrow due to low follower count."

	if err := s.sendEmail(email, creator.DisplayName, subject, htmlContent, plainText); err != nil {
		zap.S().Errorw("failed to send reminder email", "error", err, "creatorId", creator.ID.Hex())
		return
	}

	// Mark as notified
	now := primitive.NewDateTimeFromTime(time.Now())
	s.CCDB.UpdateOne(ctx, bson.M{"_id": creator.ID}, bson.M{
		"$set": bson.M{"gracePeriodNotifiedAt": now},
	})

	zap.S().Infow("Sent grace period reminder email", "creatorId", creator.ID.Hex())
}

func (s *Scheduler) sendRecoveryEmail(ctx context.Context, userID primitive.ObjectID, displayName string, currentFollowers int) {
	email, _ := s.getUserEmail(ctx, userID)
	if email == "" {
		return
	}

	subject := "Great News: Your Account is Back in Good Standing! - Lines Police CAD"
	htmlContent := templates.RenderGracePeriodRecoveryEmail(displayName, currentFollowers)
	plainText := "Your follower count is now above the minimum requirement. Your creator account is back in good standing!"

	if err := s.sendEmail(email, displayName, subject, htmlContent, plainText); err != nil {
		zap.S().Errorw("failed to send recovery email", "error", err, "userId", userID.Hex())
	}
}

func (s *Scheduler) sendRemovalEmail(ctx context.Context, userID primitive.ObjectID, displayName, reason string) {
	email, _ := s.getUserEmail(ctx, userID)
	if email == "" {
		return
	}

	subject := "Creator Program Removal Notice - Lines Police CAD"
	htmlContent := templates.RenderCreatorRemovedEmail(displayName, reason)
	plainText := "Your creator account has been removed due to: " + reason

	if err := s.sendEmail(email, displayName, subject, htmlContent, plainText); err != nil {
		zap.S().Errorw("failed to send removal email", "error", err, "userId", userID.Hex())
	}
}
