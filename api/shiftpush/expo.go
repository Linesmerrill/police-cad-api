package shiftpush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	expoURL   = "https://exp.host/--/api/v2/push/send"
	expoBatch = 100
)

type expoClient struct {
	url  string
	http *http.Client
}

// expoMessage has no title or body: Android hands a data-only message to the
// app's background task, which redraws its own notification, instead of
// showing a new one.
type expoMessage struct {
	To       string            `json:"to"`
	Data     map[string]string `json:"data"`
	Priority string            `json:"priority"`
	TTL      int               `json:"ttl"`
}

// send delivers the messages in batches and returns one error per message,
// nil where Expo accepted it.
func (c *expoClient) send(ctx context.Context, msgs []expoMessage) []error {
	errs := make([]error, len(msgs))
	for start := 0; start < len(msgs); start += expoBatch {
		end := min(start+expoBatch, len(msgs))
		copy(errs[start:end], c.sendBatch(ctx, msgs[start:end]))
	}
	return errs
}

func (c *expoClient) sendBatch(ctx context.Context, msgs []expoMessage) []error {
	errs := make([]error, len(msgs))
	all := func(err error) []error {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	body, err := json.Marshal(msgs)
	if err != nil {
		return all(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return all(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return all(fmt.Errorf("Expo push unreachable: %w", withoutURL(err)))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return all(fmt.Errorf("Expo push returned %d", resp.StatusCode))
	}
	var out struct {
		Data []struct {
			Status  string `json:"status"`
			Details struct {
				Error string `json:"error"`
			} `json:"details"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return all(fmt.Errorf("Expo push response: %w", err))
	}
	if len(out.Data) != len(msgs) {
		return all(fmt.Errorf("Expo push answered %d of %d messages", len(out.Data), len(msgs)))
	}
	for i, ticket := range out.Data {
		switch {
		case ticket.Status == "ok":
		case ticket.Details.Error == "DeviceNotRegistered":
			errs[i] = errTokenGone
		default:
			errs[i] = fmt.Errorf("Expo push rejected a message: %s", ticket.Details.Error)
		}
	}
	return errs
}

func newExpoClient() *expoClient {
	return &expoClient{url: expoURL, http: &http.Client{Timeout: 15 * time.Second}}
}

// withoutURL drops the request URL from a transport error. The APNs URL
// carries the device token, which must not reach the logs.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
