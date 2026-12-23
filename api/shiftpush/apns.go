package shiftpush

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// TestFlight and App Store builds both use the production host.
	apnsHost = "https://api.push.apple.com"
	// Live Activity pushes go to the app's bundle ID plus this suffix.
	apnsTopic = "com.linesmerrill.policecadapp.push-type.liveactivity"
	// Apple rejects a provider token older than an hour and throttles ones
	// refreshed more often than every 20 minutes.
	apnsTokenLife = 45 * time.Minute
)

var (
	// errTokenGone means the address no longer works: the activity ended or
	// the app was removed. The caller forgets the device.
	errTokenGone = errors.New("push token is no longer valid")
	// errCredentials means the provider rejected us, not the device, so every
	// push is failing and someone has to fix the configuration.
	errCredentials = errors.New("push credentials rejected")
)

type apnsClient struct {
	keyID, teamID string
	key           *ecdsa.PrivateKey
	host          string
	http          *http.Client

	mu       sync.Mutex
	token    string
	issuedAt time.Time
}

// newAPNSFromEnv reads APNS_KEY_ID, APNS_TEAM_ID and APNS_PRIVATE_KEY (the
// .p8 file's contents). Returns nil, nil when none is set: iOS pushes are off.
func newAPNSFromEnv() (*apnsClient, error) {
	keyID := strings.TrimSpace(os.Getenv("APNS_KEY_ID"))
	teamID := strings.TrimSpace(os.Getenv("APNS_TEAM_ID"))
	raw := strings.TrimSpace(os.Getenv("APNS_PRIVATE_KEY"))
	if keyID == "" && teamID == "" && raw == "" {
		return nil, nil
	}
	if keyID == "" || teamID == "" || raw == "" {
		return nil, errors.New("APNS_KEY_ID, APNS_TEAM_ID and APNS_PRIVATE_KEY must all be set")
	}
	key, err := parseAPNSKey(raw)
	if err != nil {
		return nil, err
	}
	return &apnsClient{
		keyID: keyID, teamID: teamID, key: key, host: apnsHost,
		http: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func parseAPNSKey(raw string) (*ecdsa.PrivateKey, error) {
	// Some shells and dashboards store the newlines as a literal \n.
	block, _ := pem.Decode([]byte(strings.ReplaceAll(raw, `\n`, "\n")))
	if block == nil {
		return nil, errors.New("APNS_PRIVATE_KEY is not a PEM key; paste the whole .p8 file, BEGIN and END lines included")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Not wrapped: nothing about the key's contents belongs in a log.
		return nil, errors.New("APNS_PRIVATE_KEY could not be parsed")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("APNS_PRIVATE_KEY is not an ECDSA key")
	}
	return key, nil
}

func (c *apnsClient) providerToken(now time.Time) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && now.Sub(c.issuedAt) < apnsTokenLife {
		return c.token, nil
	}
	t := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"iss": c.teamID, "iat": now.Unix()})
	t.Header["kid"] = c.keyID
	signed, err := t.SignedString(c.key)
	if err != nil {
		return "", fmt.Errorf("sign APNs token: %w", err)
	}
	c.token, c.issuedAt = signed, now
	return signed, nil
}

// push sends one Live Activity payload. Priority 5 does not count against
// Apple's per-activity budget, so the minute-by-minute updates use it; 10 is
// for the end, which should land at once.
func (c *apnsClient) push(ctx context.Context, deviceToken string, payload interface{}, priority int, expires time.Time) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	bearer, err := c.providerToken(time.Now())
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.host+"/3/device/"+deviceToken, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+bearer)
	req.Header.Set("apns-topic", apnsTopic)
	req.Header.Set("apns-push-type", "liveactivity")
	req.Header.Set("apns-priority", strconv.Itoa(priority))
	req.Header.Set("apns-expiration", strconv.FormatInt(expires.Unix(), 10))

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("APNs unreachable: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	var fail struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&fail)
	switch {
	case resp.StatusCode == http.StatusGone,
		fail.Reason == "BadDeviceToken",
		fail.Reason == "DeviceTokenNotForTopic":
		return errTokenGone
	case resp.StatusCode == http.StatusForbidden:
		c.mu.Lock()
		c.token = "" // sign a new one next time, in case ours merely aged out
		c.mu.Unlock()
		return fmt.Errorf("%w: APNs %d %s", errCredentials, resp.StatusCode, fail.Reason)
	}
	return fmt.Errorf("APNs %d %s", resp.StatusCode, fail.Reason)
}
