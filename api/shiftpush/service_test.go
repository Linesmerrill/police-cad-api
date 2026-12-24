package shiftpush

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/linesmerrill/police-cad-api/databases"
	"github.com/linesmerrill/police-cad-api/models"
)

type fakeActivities struct {
	mu      sync.Mutex
	rows    []models.ShiftActivity
	deleted []primitive.ObjectID
}

func (f *fakeActivities) Find(_ context.Context, filter interface{}, _ ...*options.FindOptions) ([]models.ShiftActivity, error) {
	want, scoped := filter.(bson.M)["sessionId"]
	var out []models.ShiftActivity
	for _, r := range f.rows {
		if !scoped || r.SessionID == want {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeActivities) UpdateOne(context.Context, interface{}, interface{}, ...*options.UpdateOptions) error {
	return nil
}
func (f *fakeActivities) DeleteOne(_ context.Context, filter interface{}, _ ...*options.DeleteOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, filter.(bson.M)["_id"].(primitive.ObjectID))
	return nil
}

type fakeSessions struct{ rows []models.ClockSession }

func (f *fakeSessions) FindOne(context.Context, interface{}, ...*options.FindOneOptions) (*models.ClockSession, error) {
	return nil, mongo.ErrNoDocuments
}
func (f *fakeSessions) Find(context.Context, interface{}, ...*options.FindOptions) ([]models.ClockSession, error) {
	return f.rows, nil
}
func (f *fakeSessions) InsertOne(context.Context, interface{}, ...*options.InsertOneOptions) (databases.InsertOneResultHelper, error) {
	return nil, nil
}
func (f *fakeSessions) UpdateOne(context.Context, interface{}, interface{}, ...*options.UpdateOptions) error {
	return nil
}
func (f *fakeSessions) FindOneAndUpdate(context.Context, interface{}, interface{}, ...*options.FindOneAndUpdateOptions) *mongo.SingleResult {
	return nil
}
func (f *fakeSessions) CountDocuments(context.Context, interface{}, ...*options.CountOptions) (int64, error) {
	return 0, nil
}

type sent struct {
	path   string
	header http.Header
	body   string
}

type rig struct {
	svc        *Service
	activities *fakeActivities
	mu         sync.Mutex
	apns, expo []sent
	apnsStatus int
	apnsReason string
	expoReply  string // empty: ok for every message
	key        *ecdsa.PrivateKey
}

var testNow = time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)

func newRig(t *testing.T, sessions []models.ClockSession, rows ...models.ShiftActivity) *rig {
	t.Helper()
	r := &rig{apnsStatus: http.StatusOK, activities: &fakeActivities{rows: rows}}
	r.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	apns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.apns = append(r.apns, sent{q.URL.Path, q.Header, string(b)})
		w.WriteHeader(r.apnsStatus)
		if r.apnsReason != "" {
			_, _ = io.WriteString(w, `{"reason":"`+r.apnsReason+`"}`)
		}
	}))
	t.Cleanup(apns.Close)
	expo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		var msgs []json.RawMessage
		_ = json.Unmarshal(b, &msgs)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.expo = append(r.expo, sent{q.URL.Path, q.Header, string(b)})
		if r.expoReply != "" {
			_, _ = io.WriteString(w, r.expoReply)
			return
		}
		_, _ = io.WriteString(w, `{"data":[`+strings.TrimSuffix(strings.Repeat(`{"status":"ok"},`, len(msgs)), ",")+`]}`)
	}))
	t.Cleanup(expo.Close)
	r.svc = &Service{
		Activities: r.activities, Sessions: &fakeSessions{rows: sessions},
		apns: &apnsClient{keyID: "KEY", teamID: "TEAM", key: r.key, host: apns.URL, http: apns.Client()},
		expo: &expoClient{url: expo.URL, http: expo.Client()},
		now:  func() time.Time { return testNow },
	}
	return r
}

// 30 minutes into a $25/hr mobile shift: $5 credited so far, up to 18 minutes
// ago, so $5 + 18 min at $25/hr ($7.50) = $12.50.
func session(status string) models.ClockSession {
	return models.ClockSession{
		ID: primitive.NewObjectID(), UserID: "u1", Status: status, Source: models.ClockSourceMobile,
		PayRateSnapshot: 2500, Earnings: 500, PaidSeconds: 720, MaxSessionMinutes: 120,
		StartedAt:    primitive.NewDateTimeFromTime(testNow.Add(-30 * time.Minute)),
		LastPayoutAt: primitive.NewDateTimeFromTime(testNow.Add(-18 * time.Minute)),
	}
}

func device(sess models.ClockSession, platform, token string) models.ShiftActivity {
	return models.ShiftActivity{
		ID: primitive.NewObjectID(), SessionID: sess.ID.Hex(), UserID: "u1", Platform: platform, Token: token,
		DepartmentName: "Police Department", CommunityName: "Los Santos RP", StatusLabel: "On duty", RateText: "$25.00/hr",
		CreatedAt: primitive.NewDateTimeFromTime(testNow.Add(-30 * time.Minute)),
	}
}

func TestTick_UpdatesARunningShiftOnBothPlatforms(t *testing.T) {
	s := session("active")
	r := newRig(t, []models.ClockSession{s}, device(s, PlatformIOS, "abc123"), device(s, PlatformAndroid, "ExponentPushToken[x]"))
	require.NoError(t, r.svc.Tick(context.Background()))

	require.Len(t, r.apns, 1)
	got := r.apns[0]
	assert.Equal(t, "/3/device/abc123", got.path)
	assert.Equal(t, apnsTopic, got.header.Get("apns-topic"))
	assert.Equal(t, "liveactivity", got.header.Get("apns-push-type"))
	assert.Equal(t, "5", got.header.Get("apns-priority"))
	// Dates are seconds since 2001, the way ActivityKit decodes them.
	assert.JSONEq(t, `{"aps":{"timestamp":1798034400,"event":"update","stale-date":1798034700,"content-state":{
		"departmentName":"Police Department","communityName":"Los Santos RP","statusLabel":"On duty",
		"startedAt":819725400,"endsAt":819732600,"rateText":"$25.00/hr","earnedText":"Earned $12.50",
		"earnedCents":1250,"rateCents":2500,"earnedAt":819727200,"earnsUntil":819732600}}}`, got.body)

	require.Len(t, r.expo, 1)
	assert.JSONEq(t, `[{"to":"ExponentPushToken[x]","priority":"normal","ttl":60,"data":{
		"type":"shift_activity","event":"update","sessionId":"`+s.ID.Hex()+`","earnedText":"Earned $12.50"}}]`, r.expo[0].body)
	assert.Empty(t, r.activities.deleted)
}

func TestTick_AndroidOnceAMinute(t *testing.T) {
	s, done := session("active"), session("ended")
	r := newRig(t, []models.ClockSession{s, done}, device(s, PlatformIOS, "aa"),
		device(s, PlatformAndroid, "ExponentPushToken[x]"), device(done, PlatformAndroid, "ExponentPushToken[y]"))
	at := testNow.Truncate(time.Minute)
	r.svc.now = func() time.Time { return at }
	for ; at.Before(testNow.Truncate(time.Minute).Add(time.Minute)); at = at.Add(TickEvery) {
		require.NoError(t, r.svc.Tick(context.Background()))
	}
	assert.Len(t, r.apns, 2)
	updates, ends := 0, 0
	for _, req := range r.expo {
		updates += strings.Count(req.body, `"event":"update"`)
		ends += strings.Count(req.body, `"event":"end"`)
	}
	assert.Equal(t, 1, updates)
	assert.Equal(t, 2, ends, "the end of a shift never waits for the minute")
}

func TestPayloadSaysWhenPayStops(t *testing.T) {
	s := session("active")
	s.Source, s.AfkGraceSeconds = "", 300 // a website shift, last heard from two minutes ago
	s.LastHeartbeatAt = primitive.NewDateTimeFromTime(testNow.Add(-2 * time.Minute))
	a := device(s, PlatformIOS, "aa")
	got := apnsPayload(&a, &s, duty{}, false, testNow)["aps"].ContentState
	require.NotNil(t, got.EarnsUntil)
	assert.Equal(t, appleDate(testNow.Add(3*time.Minute)), *got.EarnsUntil)
}

func TestProviderTokenIsSignedAndReused(t *testing.T) {
	r := newRig(t, nil)
	first, err := r.svc.apns.providerToken(time.Now())
	require.NoError(t, err)
	tok, err := jwt.Parse(first, func(*jwt.Token) (interface{}, error) { return &r.key.PublicKey, nil }, jwt.WithValidMethods([]string{"ES256"}))
	require.NoError(t, err)
	assert.Equal(t, "KEY", tok.Header["kid"])
	iss, _ := tok.Claims.GetIssuer()
	assert.Equal(t, "TEAM", iss)

	again, _ := r.svc.apns.providerToken(time.Now().Add(30 * time.Minute))
	assert.Equal(t, first, again, "Apple throttles tokens refreshed too often")
	later, _ := r.svc.apns.providerToken(time.Now().Add(50 * time.Minute))
	assert.NotEqual(t, first, later, "Apple rejects tokens over an hour old")
}

func TestTick_EndsDisplaysWhoseShiftIsOver(t *testing.T) {
	done := session("ended")
	missing := session("active") // never returned by the session store
	r := newRig(t, []models.ClockSession{done},
		device(done, PlatformIOS, "aa"), device(missing, PlatformAndroid, "ExponentPushToken[x]"))
	require.NoError(t, r.svc.Tick(context.Background()))

	require.Len(t, r.apns, 1)
	assert.Contains(t, r.apns[0].body, `"event":"end"`)
	assert.Contains(t, r.apns[0].body, `"dismissal-date":1798034400`)
	assert.Equal(t, "10", r.apns[0].header.Get("apns-priority"))
	assert.Contains(t, r.expo[0].body, `"event":"end"`)
	assert.Contains(t, r.expo[0].body, `"priority":"high"`)
	assert.Len(t, r.activities.deleted, 2)
}

func TestEndSession_OnlyThatShiftsDevices(t *testing.T) {
	a, b := session("ended"), session("active")
	r := newRig(t, nil, device(a, PlatformIOS, "aa"), device(b, PlatformIOS, "bb"))
	require.NoError(t, r.svc.EndSession(context.Background(), a.ID.Hex()))
	require.Len(t, r.apns, 1)
	assert.Equal(t, "/3/device/aa", r.apns[0].path)
	assert.Equal(t, []primitive.ObjectID{r.activities.rows[0].ID}, r.activities.deleted)
}

func TestDeadTokensAreForgotten(t *testing.T) {
	s := session("active")
	r := newRig(t, []models.ClockSession{s}, device(s, PlatformIOS, "aa"), device(s, PlatformAndroid, "ExponentPushToken[x]"))
	r.apnsStatus, r.apnsReason = http.StatusGone, "Unregistered"
	r.expoReply = `{"data":[{"status":"error","details":{"error":"DeviceNotRegistered"}}]}`
	require.NoError(t, r.svc.Tick(context.Background()))
	assert.Len(t, r.activities.deleted, 2)
}

func TestAnEndThatFailsIsKeptForTheNextTick(t *testing.T) {
	s := session("ended")
	r := newRig(t, []models.ClockSession{s}, device(s, PlatformIOS, "aa"))
	r.apnsStatus = http.StatusServiceUnavailable
	require.NoError(t, r.svc.Tick(context.Background()), "one failed push is not a job failure")
	assert.Empty(t, r.activities.deleted)
}

func TestRejectedCredentialsFailTheJob(t *testing.T) {
	s := session("active")
	r := newRig(t, []models.ClockSession{s}, device(s, PlatformIOS, "aa"))
	r.apnsStatus, r.apnsReason = http.StatusForbidden, "InvalidProviderToken"
	err := r.svc.Tick(context.Background())
	assert.ErrorIs(t, err, errCredentials)
	assert.ErrorContains(t, err, "InvalidProviderToken")
	assert.Empty(t, r.activities.deleted, "the device is fine; our key is not")
}

func TestTransportErrorsDoNotLeakTheDeviceToken(t *testing.T) {
	r := newRig(t, nil)
	r.svc.apns.host = "http://127.0.0.1:1"
	err := r.svc.apns.push(context.Background(), "secretdevicetoken", map[string]string{}, 5, testNow)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secretdevicetoken")
}

func TestExpoBatchesOverTheLimit(t *testing.T) {
	r := newRig(t, nil)
	errs := r.svc.expo.send(context.Background(), make([]expoMessage, 250))
	assert.Len(t, r.expo, 3)
	assert.Len(t, errs, 250)
	for _, err := range errs {
		assert.NoError(t, err)
	}
}

func TestCredentialsFromEnv(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	p8 := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	for name, tc := range map[string]struct {
		id, team, key string
		on, bad       bool
	}{
		"unset":            {},
		"p8 file contents": {"K", "T", p8, true, false},
		"newlines escaped": {"K", "T", strings.ReplaceAll(p8, "\n", `\n`), true, false},
		"one missing":      {"K", "", p8, false, true},
		"not a key":        {"K", "T", "nonsense", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("APNS_KEY_ID", tc.id)
			t.Setenv("APNS_TEAM_ID", tc.team)
			t.Setenv("APNS_PRIVATE_KEY", tc.key)
			_, err := newAPNSFromEnv()
			assert.Equal(t, tc.bad, err != nil)
			svc := New(&fakeActivities{}, &fakeSessions{}, nil, nil)
			assert.Equal(t, tc.on, svc.CanUpdate(PlatformIOS))
			assert.True(t, svc.CanUpdate(PlatformAndroid), "Android needs no key")
		})
	}
}

func TestNilServiceDoesNothing(t *testing.T) {
	var s *Service
	assert.False(t, s.CanUpdate(PlatformIOS))
	assert.NoError(t, s.EndSession(context.Background(), "x"))
	s.EndSessionAsync("x")
}
