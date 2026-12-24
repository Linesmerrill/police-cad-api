// Package shiftpush keeps the lock-screen display of a running shift current
// while the app is suspended: the iOS Live Activity through APNs, the Android
// ongoing notification through Expo.
//
// Its own package because both the economy handlers (a shift ends) and the
// scheduler (the regular tick, the stale-session sweep) use it, and handlers
// already imports scheduler.
package shiftpush

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.uber.org/zap"

	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
)

const (
	// PlatformIOS and PlatformAndroid are the values of ShiftActivity.Platform.
	PlatformIOS     = "ios"
	PlatformAndroid = "android"

	apnsWorkers = 16
	endTimeout  = 20 * time.Second
	// staleAfter is how long an Earned figure may stand without a newer one.
	// Past it the widget hides the figure instead of showing an old total.
	staleAfter = 5 * time.Minute
	updateTTL  = time.Minute

	// TickEvery is how often Tick runs. iPhones hear from every one: ours are
	// low-priority pushes, which Apple does not limit in number, and the phone
	// works out the total itself in between. Android is refreshed once a
	// minute, because FCM holds back normal-priority messages sent more often.
	TickEvery = 30 * time.Second
	// An end is worth delivering late: the phone may be off right now.
	endTTL = 8 * time.Hour

	// appleEpoch is 2001-01-01 UTC in Unix seconds. ActivityKit decodes a
	// Date in content-state with Swift's default strategy, which counts
	// seconds from there, not from 1970.
	appleEpoch = 978307200
)

// Service pushes to the devices showing a shift. A nil *Service does nothing,
// so handlers built without one keep working.
type Service struct {
	Activities databases.ShiftActivityDatabase
	Sessions   databases.ClockSessionDatabase
	// Where a unit's ten-code and assigned call come from. Without them the
	// display leaves both out.
	Communities databases.CommunityDatabase
	Calls       databases.CallDatabase

	apns *apnsClient // nil when the APNS_* config vars are not set
	expo *expoClient
	now  func() time.Time
}

// New builds the service, reading the APNs credentials from the environment.
// Bad credentials turn iOS pushes off and are logged; they never stop the API.
func New(activities databases.ShiftActivityDatabase, sessions databases.ClockSessionDatabase,
	communities databases.CommunityDatabase, calls databases.CallDatabase) *Service {
	apns, err := newAPNSFromEnv()
	if err != nil {
		zap.S().Errorw("live activity pushes to iOS are off", "error", err)
		apns = nil
	}
	return &Service{Activities: activities, Sessions: sessions, Communities: communities, Calls: calls,
		apns: apns, expo: newExpoClient(), now: time.Now}
}

// CanUpdate reports whether a device on this platform will get updates. The
// app shows Earned on the lock screen only when it will.
func (s *Service) CanUpdate(platform string) bool {
	if s == nil {
		return false
	}
	return platform == PlatformAndroid || (platform == PlatformIOS && s.apns != nil)
}

type contentState struct {
	DepartmentName string   `json:"departmentName"`
	CommunityName  string   `json:"communityName,omitempty"`
	StatusLabel    string   `json:"statusLabel"`
	StartedAt      float64  `json:"startedAt"`
	EndsAt         *float64 `json:"endsAt,omitempty"`
	RateText       string   `json:"rateText"`
	EarnedText     string   `json:"earnedText,omitempty"`
	// The numbers behind EarnedText: EarnedCents at EarnedAt, growing at
	// RateCents an hour until EarnsUntil. The phone adds what has accrued
	// since, so an update that arrives late still shows the right total.
	EarnedCents *int64   `json:"earnedCents,omitempty"`
	RateCents   *int64   `json:"rateCents,omitempty"`
	EarnedAt    *float64 `json:"earnedAt,omitempty"`
	EarnsUntil  *float64 `json:"earnsUntil,omitempty"`
	TenCode     string   `json:"tenCode,omitempty"`
	CallLabel   string   `json:"callLabel,omitempty"`
}

type aps struct {
	Timestamp     int64        `json:"timestamp"`
	Event         string       `json:"event"`
	ContentState  contentState `json:"content-state"`
	StaleDate     int64        `json:"stale-date,omitempty"`
	DismissalDate int64        `json:"dismissal-date,omitempty"`
}

func appleDate(t time.Time) float64 { return float64(t.UnixMilli())/1000 - appleEpoch }

func earnedText(sess *models.ClockSession, now time.Time) string {
	return "Earned " + models.FormatCents(sess.EarnedAt(now))
}

func apnsPayload(a *models.ShiftActivity, sess *models.ClockSession, d duty, end bool, now time.Time) map[string]aps {
	p := aps{
		Timestamp: now.Unix(),
		Event:     "update",
		ContentState: contentState{
			DepartmentName: a.DepartmentName,
			CommunityName:  a.CommunityName,
			StatusLabel:    a.StatusLabel,
			RateText:       a.RateText,
			StartedAt:      appleDate(a.CreatedAt.Time()),
			TenCode:        d.tenCode,
			CallLabel:      d.call,
		},
	}
	if sess != nil {
		p.ContentState.StartedAt = appleDate(sess.StartedAt.Time())
		p.ContentState.EarnedText = earnedText(sess, now)
		earned, rate := sess.EarnedAt(now), sess.PayRateSnapshot
		at, until := appleDate(now), appleDate(sess.PayStopsAt())
		p.ContentState.EarnedCents, p.ContentState.RateCents = &earned, &rate
		p.ContentState.EarnedAt, p.ContentState.EarnsUntil = &at, &until
		if sess.MaxSessionMinutes > 0 {
			ends := appleDate(sess.StartedAt.Time().Add(time.Duration(sess.MaxSessionMinutes) * time.Minute))
			p.ContentState.EndsAt = &ends
		}
	}
	if end {
		p.Event = "end"
		p.DismissalDate = now.Unix() // off the lock screen now, not in four hours
	} else {
		p.StaleDate = now.Add(staleAfter).Unix()
	}
	return map[string]aps{"aps": p}
}

func androidMessage(a *models.ShiftActivity, sess *models.ClockSession, end bool, now time.Time) expoMessage {
	m := expoMessage{
		To:       a.Token,
		Priority: "normal",
		TTL:      int(updateTTL.Seconds()),
		Data:     map[string]string{"type": "shift_activity", "event": "update", "sessionId": a.SessionID},
	}
	if end {
		m.Data["event"], m.Priority, m.TTL = "end", "high", int(endTTL.Seconds())
	} else if sess != nil {
		m.Data["earnedText"] = earnedText(sess, now)
	}
	return m
}

type job struct {
	activity models.ShiftActivity
	session  *models.ClockSession
	duty     duty
	end      bool
}

// Tick refreshes every running shift and ends any display whose shift is over,
// whichever path closed it. Returns an error only for something a person has
// to fix (the database, rejected credentials); one unreachable phone is not.
func (s *Service) Tick(ctx context.Context) error {
	activities, err := s.Activities.Find(ctx, bson.M{})
	if err != nil {
		return fmt.Errorf("list shift activities: %w", err)
	}
	if len(activities) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var ids []primitive.ObjectID
	for _, a := range activities {
		if id, err := primitive.ObjectIDFromHex(a.SessionID); err == nil && !seen[a.SessionID] {
			seen[a.SessionID] = true
			ids = append(ids, id)
		}
	}
	sessions, err := s.Sessions.Find(ctx, bson.M{"_id": bson.M{"$in": ids}})
	if err != nil {
		return fmt.Errorf("load shift sessions: %w", err)
	}
	byID := make(map[string]*models.ClockSession, len(sessions))
	for i := range sessions {
		byID[sessions[i].ID.Hex()] = &sessions[i]
	}
	jobs := make([]job, 0, len(activities))
	units := map[dutyKey]bool{}
	androidDue := time.Duration(s.now().Second())*time.Second < TickEvery
	for _, a := range activities {
		sess := byID[a.SessionID]
		end := sess == nil || sess.Status != "active"
		if a.Platform == PlatformAndroid && !end && !androidDue {
			continue
		}
		if a.Platform == PlatformIOS && !end && a.StatusLabel == onDutyLabel {
			units[dutyKey{sess.CommunityID, sess.UserID}] = true
		}
		jobs = append(jobs, job{activity: a, session: sess, end: end})
	}
	duties, err := s.loadDuty(ctx, units)
	if err != nil {
		// The timer and pay matter more: send them without the unit's status.
		zap.S().Warnw("shift updates sent without unit status", "error", err)
	}
	for i := range jobs {
		if j := &jobs[i]; !j.end && j.activity.StatusLabel == onDutyLabel {
			j.duty = duties[dutyKey{j.session.CommunityID, j.session.UserID}]
		}
	}
	return s.deliver(ctx, jobs)
}

// EndSession takes a finished shift off every device showing it. A device that
// can't be reached stays registered, and the next Tick tries again.
func (s *Service) EndSession(ctx context.Context, sessionID string) error {
	if s == nil {
		return nil
	}
	activities, err := s.Activities.Find(ctx, bson.M{"sessionId": sessionID})
	if err != nil {
		return fmt.Errorf("list shift activities: %w", err)
	}
	jobs := make([]job, 0, len(activities))
	for _, a := range activities {
		jobs = append(jobs, job{activity: a, end: true})
	}
	return s.deliver(ctx, jobs)
}

// EndSessionAsync is EndSession for request paths: a clock-out must not wait
// on, or fail because of, a push.
func (s *Service) EndSessionAsync(sessionID string) {
	if s == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), endTimeout)
		defer cancel()
		if err := s.EndSession(ctx, sessionID); err != nil {
			zap.S().Warnw("failed to end shift on lock screen; the next tick retries",
				"sessionId", sessionID, "error", err)
		}
	}()
}

func (s *Service) deliver(ctx context.Context, jobs []job) error {
	now := s.now()
	results := make([]error, len(jobs))

	var msgs []expoMessage
	var msgJobs []int
	var wg sync.WaitGroup
	slots := make(chan struct{}, apnsWorkers)
	for i := range jobs {
		j := &jobs[i]
		switch {
		case j.activity.Platform == PlatformAndroid:
			msgs = append(msgs, androidMessage(&j.activity, j.session, j.end, now))
			msgJobs = append(msgJobs, i)
		case s.apns == nil:
			// Credentials were removed after this device registered.
			if j.end {
				results[i] = errTokenGone
			}
		default:
			wg.Add(1)
			slots <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-slots }()
				priority, ttl := 5, updateTTL
				if j.end {
					priority, ttl = 10, endTTL
				}
				results[i] = s.apns.push(ctx, j.activity.Token, apnsPayload(&j.activity, j.session, j.duty, j.end, now), priority, now.Add(ttl))
			}(i)
		}
	}
	for k, err := range s.expo.send(ctx, msgs) {
		results[msgJobs[k]] = err
	}
	wg.Wait()

	var credErr error
	failed := 0
	for i, err := range results {
		if errors.Is(err, errCredentials) {
			credErr = err
		}
		if gone := errors.Is(err, errTokenGone); gone || (err == nil && jobs[i].end) {
			// Matched on the session too: an Android phone reuses its token, so
			// it may already belong to the member's next shift.
			a := jobs[i].activity
			if derr := s.Activities.DeleteOne(ctx, bson.M{"_id": a.ID, "sessionId": a.SessionID}); derr != nil {
				zap.S().Warnw("failed to forget shift activity", "sessionId", a.SessionID, "error", derr)
			}
			continue
		}
		if err != nil {
			failed++
			zap.S().Debugw("shift activity push failed", "sessionId", jobs[i].activity.SessionID,
				"platform", jobs[i].activity.Platform, "error", err)
		}
	}
	if failed > 0 {
		zap.S().Infow("some shift activity pushes failed", "failed", failed, "total", len(jobs))
	}
	return credErr
}
