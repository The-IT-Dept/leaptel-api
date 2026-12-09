package leaptel

// The fake upstream's control API (sandbox design §8.3): the sandbox api
// injects outage records, attaches them to services, sets a service's
// assurance scenario, ceases a service and scripts an order's outcome. It is
// a plain HTTP client on its own 10 s timeout: never through the call sink,
// the breaker or the pacer (none of it is upstream traffic). Only the
// sandbox builds one (config refuses SANDBOX_FAKE_CONTROL_* outside it).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The control API's refusals: 404 (no such outage, service or order), 409
// (an order already completed) and 422 (a body it won't take).
var (
	ErrFakeNotFound = errors.New("fake upstream: not found")
	ErrFakeConflict = errors.New("fake upstream: conflict")
	ErrFakeInvalid  = errors.New("fake upstream: invalid")
)

// FakeControl is a client of the fake upstream's control listener.
type FakeControl struct {
	base  string
	token string
	hc    *http.Client
}

// NewFakeControl is a control client on baseURL (e.g.
// http://underlay-fake-leaptel:9192) with its Bearer token.
func NewFakeControl(baseURL, token string) *FakeControl {
	return &FakeControl{base: strings.TrimRight(baseURL, "/"), token: token, hc: &http.Client{Timeout: 10 * time.Second}}
}

// OrderOutcome is what the fake does with an order: complete,
// appointment_required, reject (with Reason) or delay (by DelayMinutes).
type OrderOutcome struct {
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason"`
	DelayMinutes int    `json:"delay_minutes"`
}

// CreateOutage adds an outage record (no outage_id: the fake numbers it)
// and returns its id.
func (c *FakeControl) CreateOutage(ctx context.Context, rec json.RawMessage) (int, error) {
	var out struct {
		OutageID int `json:"outage_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/_control/outages", rec, &out); err != nil {
		return 0, err
	}
	if out.OutageID <= 0 {
		return 0, errors.New("fake upstream: POST /_control/outages: no outage_id in the reply")
	}
	return out.OutageID, nil
}

// ReplaceOutage replaces outage id's record with rec.
func (c *FakeControl) ReplaceOutage(ctx context.Context, id int, rec json.RawMessage) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/_control/outages/%d", id), rec, nil)
}

// AttachOutage lists outage outageID on upstream service aggSvc's outages.
func (c *FakeControl) AttachOutage(ctx context.Context, aggSvc, outageID int) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/_control/services/%d/outages/%d", aggSvc, outageID), nil, nil)
}

// DetachOutage takes outage outageID off upstream service aggSvc's outages.
func (c *FakeControl) DetachOutage(ctx context.Context, aggSvc, outageID int) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/_control/services/%d/outages/%d", aggSvc, outageID), nil, nil)
}

// SetAssuranceScenario sets the scenario upstream service aggSvc's
// assurance tests report.
func (c *FakeControl) SetAssuranceScenario(ctx context.Context, aggSvc int, name string) error {
	body, _ := json.Marshal(map[string]string{"scenario": name})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/_control/services/%d/assurance-scenario", aggSvc), body, nil)
}

// Cease churns upstream service aggSvc away (the upstream reports it
// ceased).
func (c *FakeControl) Cease(ctx context.Context, aggSvc int) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/_control/services/%d/cease", aggSvc), nil, nil)
}

// SetOrderOutcome scripts upstream order orderID's outcome. An order
// already completed is ErrFakeConflict.
func (c *FakeControl) SetOrderOutcome(ctx context.Context, orderID int, o OrderOutcome) error {
	body, _ := json.Marshal(o)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/_control/orders/%d/outcome", orderID), body, nil)
}

// do sends one control call. A 2xx decodes into out (when not nil); 404,
// 409 and 422 wrap ErrFakeNotFound, ErrFakeConflict and ErrFakeInvalid
// with the body's error; anything else is a plain error carrying it.
func (c *FakeControl) do(ctx context.Context, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("fake upstream: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("fake upstream: %s %s: decoding the reply: %w", method, path, err)
		}
		return nil
	}
	msg := controlError(raw)
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s %s: %s", ErrFakeNotFound, method, path, msg)
	case http.StatusConflict:
		return fmt.Errorf("%w: %s %s: %s", ErrFakeConflict, method, path, msg)
	case http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s %s: %s", ErrFakeInvalid, method, path, msg)
	}
	return fmt.Errorf("fake upstream: %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
}

// controlError is a control reply's {"error": "..."}, or its clipped body.
func controlError(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return e.Error
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
