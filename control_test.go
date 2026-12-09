package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

const testControlToken = "control-test-token"

// controlFake is a fake with both listeners on test servers. It returns the
// server, an API client, the API base URL and the control base URL.
func controlFake(t *testing.T, o options) (*fakeServer, *leaptel.Client, string, string) {
	t.Helper()
	if o.stateFile == "" {
		o.stateFile = t.TempDir() + "/state.json"
	}
	srv := newFakeServerWith(o)
	pub := httptest.NewServer(srv.publicRouter())
	ctl := httptest.NewServer(srv.controlRouter(testControlToken))
	t.Cleanup(pub.Close)
	t.Cleanup(ctl.Close)
	return srv, leaptel.NewClient(pub.URL+"/api/v1/wholesaler", "u", "p"), pub.URL + "/api/v1/wholesaler", ctl.URL
}

// ctl calls the control listener with the token (or another Authorization).
func ctl(t *testing.T, method, url, auth, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, url, rd)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func ctlOK(t *testing.T, method, url, body string) (int, []byte) {
	t.Helper()
	return ctl(t, method, url, "Bearer "+testControlToken, body)
}

func liveOrder(t *testing.T, c *leaptel.Client, clock *testClock, loc string) *leaptel.CreateOrderResponse {
	t.Helper()
	lo := connect(t, c, loc)
	clock.Add(time.Hour)
	if got, _, err := c.GetOrder(lo.OrderID); err != nil || got.Status != "completed" {
		t.Fatalf("connect: %+v %v", got, err)
	}
	return lo
}

// TestControlAuth: every control route needs the token; none is on the API
// listener; -dev=false hides the dev routes there.
func TestControlAuth(t *testing.T) {
	o := devOptions("")
	o.dev = false
	_, _, api, control := controlFake(t, o)
	for _, auth := range []string{"", "Bearer wrong", "Basic dTpw", testControlToken} {
		if st, b := ctl(t, http.MethodGet, control+"/_control/health", auth, ""); st != http.StatusUnauthorized || !strings.Contains(string(b), `"unauthorized"`) {
			t.Fatalf("auth %q: %d %s", auth, st, b)
		}
	}
	if st, b := ctlOK(t, http.MethodGet, control+"/_control/health", ""); st != http.StatusOK {
		t.Fatalf("with the token: %d %s", st, b)
	}
	base := strings.TrimSuffix(api, "/api/v1/wholesaler")
	for _, path := range []string{base + "/_control/health", api + "/_control/health"} {
		if st, _, b := get(t, path); st != http.StatusNotFound {
			t.Fatalf("%s on the API listener: %d %s", path, st, b)
		}
	}
	for _, path := range []string{"/services/3001/cease", "/services/3001/set-esla", "/services/3001/set-assurance-scenario",
		"/outages", "/services/3001/outages"} {
		if st, _, b := call(t, http.MethodPost, api+path, "u", `{}`); st != http.StatusNotFound && st != http.StatusMethodNotAllowed {
			t.Fatalf("-dev=false: POST %s: %d %s", path, st, b)
		}
	}
}

// TestOutageIDsMonotonicAcrossReload: control-made outages get ids above the
// floor, monotonic across a restart, and above any id held.
func TestOutageIDsMonotonicAcrossReload(t *testing.T) {
	o := devOptions("")
	o.outageFixtures = false
	srv, _, _, control := controlFake(t, o)
	var ids []int
	for i := 0; i < 2; i++ {
		st, b := ctlOK(t, http.MethodPost, control+"/_control/outages", `{"notification_description":"x"}`)
		var got controlOutageID
		if st != http.StatusCreated || json.Unmarshal(b, &got) != nil {
			t.Fatalf("create: %d %s", st, b)
		}
		ids = append(ids, got.OutageID)
	}
	if ids[0] != 9100001 || ids[1] != 9100002 {
		t.Fatalf("ids %v", ids)
	}
	srv.state.flush()
	o.stateFile = srv.state.stateFile
	_, _, _, control2 := controlFake(t, o)
	st, b := ctlOK(t, http.MethodPost, control2+"/_control/outages", `{"notification_description":"y"}`)
	if st != http.StatusCreated || !strings.Contains(string(b), "9100003") {
		t.Fatalf("after a reload: %d %s", st, b)
	}

	// With the fixtures served and a floor below them, a new id is above
	// every fixture's.
	o2 := devOptions("")
	o2.outageIDFloor = 100
	_, _, _, control3 := controlFake(t, o2)
	top := 0
	for id := range outageFixtures() {
		top = max(top, id)
	}
	st, b = ctlOK(t, http.MethodPost, control3+"/_control/outages", `{"notification_description":"z"}`)
	if st != http.StatusCreated || !strings.Contains(string(b), fmt.Sprint(top+1)) {
		t.Fatalf("above the fixtures (top %d): %d %s", top, st, b)
	}

	// A replace keeps the id; an unknown id is a 404.
	if st, b := ctlOK(t, http.MethodPut, control+"/_control/outages/9100001", `{"notification_description":"changed","outage_id":5}`); st != http.StatusNoContent {
		t.Fatalf("replace: %d %s", st, b)
	}
	if fo, ok := srv.state.outage(9100001); !ok || !strings.Contains(string(fo.raw), "changed") || fo.id != 9100001 {
		t.Fatalf("replaced: %+v", fo)
	}
	if st, _ := ctlOK(t, http.MethodPut, control+"/_control/outages/42", `{}`); st != http.StatusNotFound {
		t.Fatalf("replace unknown: %d", st)
	}
}

// TestOutageAttachDetach: an attached record shows on the service's list and
// goes once detached.
func TestOutageAttachDetach(t *testing.T) {
	clock := newTestClock()
	o := devOptions("")
	o.dev, o.outageFixtures, o.now = false, false, clock.Now
	_, c, _, control := controlFake(t, o)
	lo := liveOrder(t, c, clock, "LOC000000000002")
	svc := lo.ServiceID
	_, b := ctlOK(t, http.MethodPost, control+"/_control/outages",
		fmt.Sprintf(`{"type_id":2,"start_time":"2026-12-10 13:00:00","scope":{"service":["%d"]}}`, svc+1))
	var made controlOutageID
	json.Unmarshal(b, &made)
	list := func() []int {
		p, err := c.ListServiceOutages(context.Background(), svc, leaptel.OutageQuery{StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		var ids []int
		for _, x := range p.Outages {
			ids = append(ids, x.OutageID)
		}
		return ids
	}
	if ids := list(); len(ids) != 0 {
		t.Fatalf("before: %v", ids)
	}
	link := fmt.Sprintf("%s/_control/services/%d/outages/%d", control, svc, made.OutageID)
	if st, b := ctlOK(t, http.MethodPost, link, ""); st != http.StatusNoContent {
		t.Fatalf("attach: %d %s", st, b)
	}
	if ids := list(); len(ids) != 1 || ids[0] != made.OutageID {
		t.Fatalf("attached: %v", ids)
	}
	if st, b := ctlOK(t, http.MethodDelete, link, ""); st != http.StatusNoContent {
		t.Fatalf("detach: %d %s", st, b)
	}
	if ids := list(); len(ids) != 0 {
		t.Fatalf("detached: %v", ids)
	}
	for _, u := range []string{
		fmt.Sprintf("%s/_control/services/%d/outages/%d", control, 999999, made.OutageID),
		fmt.Sprintf("%s/_control/services/%d/outages/%d", control, svc, 1234),
	} {
		if st, _ := ctlOK(t, http.MethodPost, u, ""); st != http.StatusNotFound {
			t.Fatalf("%s: %d", u, st)
		}
	}
}

// TestNoOutageFixtures: -outage-fixtures=false serves none of the fixture
// records; the default does.
func TestNoOutageFixtures(t *testing.T) {
	const fixtureID = 165360 // in the corpus (public_timezone "")
	if _, ok := outageFixtures()[fixtureID]; !ok {
		t.Fatalf("fixture %d isn't in the corpus", fixtureID)
	}
	q := leaptel.OutageQuery{StartDate: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	for _, served := range []bool{true, false} {
		o := devOptions("")
		o.outageFixtures = served
		_, c, _, _ := controlFake(t, o)
		p, err := c.ListOutages(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if served != (len(p.Outages) > 0) {
			t.Fatalf("served=%v: %d records", served, len(p.Outages))
		}
		got, err := c.GetOutage(context.Background(), fixtureID)
		if err != nil || served != (got != nil) {
			t.Fatalf("served=%v: GET %d: %+v %v", served, fixtureID, got, err)
		}
	}
}

// TestOrderOutcomes: the outcomes the control API can choose.
func TestOrderOutcomes(t *testing.T) {
	type check func(t *testing.T, c *leaptel.Client, clock *testClock, lo *leaptel.CreateOrderResponse)
	cases := []struct {
		name, loc, body string
		status          int
		check           check
	}{
		{"reject", "LOC000000000002", `{"outcome":"reject"}`, http.StatusNoContent,
			func(t *testing.T, c *leaptel.Client, clock *testClock, lo *leaptel.CreateOrderResponse) {
				got, _, _ := c.GetOrder(lo.OrderID)
				if got.Status != "rejected" || !strings.Contains(string(got.NBNCallbacks), `"OrderRejected"`) ||
					!strings.Contains(string(got.NBNCallbacks), defaultRejectReason) {
					t.Fatalf("rejected: %+v %s", got, got.NBNCallbacks)
				}
				if _, err := c.GetService(lo.ServiceID); err == nil {
					t.Fatal("the rejected connect's service still reads")
				}
				refs, _ := c.GetCustomerServiceRefs(1)
				for _, r := range refs {
					if r.ServiceID == lo.ServiceID {
						t.Fatal("the rejected connect's service is still listed")
					}
				}
				clock.Add(time.Hour)
				if again, _, _ := c.GetOrder(lo.OrderID); again.Status != "rejected" {
					t.Fatalf("later: %+v", again)
				}
			}},
		{"delay", "LOC000000000002", `{"outcome":"delay","delay_minutes":30}`, http.StatusNoContent,
			func(t *testing.T, c *leaptel.Client, clock *testClock, lo *leaptel.CreateOrderResponse) {
				for i := 0; i < 2; i++ { // at once, and 29 minutes in
					got, _, _ := c.GetOrder(lo.OrderID)
					if got.State != "on_hold" || !strings.Contains(string(got.NBNCallbacks), "ORDER_DELAYED") {
						t.Fatalf("delayed: %+v %s", got, got.NBNCallbacks)
					}
					clock.Add(29 * time.Minute)
				}
				// The delay ended at 30 minutes and the demo clock restarted there.
				clock.Add(-28*time.Minute + 30*time.Second) // 30m30s in
				if got, _, _ := c.GetOrder(lo.OrderID); got.State != "accepted" {
					t.Fatalf("just after the delay: %+v", got)
				}
				clock.Add(41 * time.Minute)
				if got, _, _ := c.GetOrder(lo.OrderID); got.Status != "completed" {
					t.Fatalf("after the delay and a connect: %+v", got)
				}
			}},
		{"appointment on an even LOC", "LOC000000000002", `{"outcome":"appointment_required"}`, http.StatusNoContent,
			func(t *testing.T, c *leaptel.Client, clock *testClock, lo *leaptel.CreateOrderResponse) {
				clock.Add(time.Hour)
				if got, _, _ := c.GetOrder(lo.OrderID); got.State != "appointment_required" {
					t.Fatalf("appointment: %+v", got)
				}
			}},
		{"complete on an odd LOC", "LOC000000000001", `{"outcome":"complete"}`, http.StatusNoContent,
			func(t *testing.T, c *leaptel.Client, clock *testClock, lo *leaptel.CreateOrderResponse) {
				clock.Add(time.Hour)
				if got, _, _ := c.GetOrder(lo.OrderID); got.Status != "completed" {
					t.Fatalf("complete: %+v", got)
				}
			}},
		{"bad outcome", "LOC000000000002", `{"outcome":"explode"}`, http.StatusUnprocessableEntity, nil},
		{"delay out of range", "LOC000000000002", `{"outcome":"delay","delay_minutes":10081}`, http.StatusUnprocessableEntity, nil},
		{"delay of nothing", "LOC000000000002", `{"outcome":"delay"}`, http.StatusUnprocessableEntity, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newTestClock()
			o := devOptions("")
			o.timing, o.now = timingDemo, clock.Now
			_, c, _, control := controlFake(t, o)
			lo := connect(t, c, tc.loc)
			st, b := ctlOK(t, http.MethodPut, fmt.Sprintf("%s/_control/orders/%d/outcome", control, lo.OrderID), tc.body)
			if st != tc.status {
				t.Fatalf("outcome: %d %s", st, b)
			}
			if tc.check != nil {
				tc.check(t, c, clock, lo)
			}
		})
	}

	// A finished order: 409. An unknown one: 404.
	clock := newTestClock()
	o := devOptions("")
	o.now = clock.Now
	_, c, _, control := controlFake(t, o)
	lo := liveOrder(t, c, clock, "LOC000000000002")
	if st, b := ctlOK(t, http.MethodPut, fmt.Sprintf("%s/_control/orders/%d/outcome", control, lo.OrderID), `{"outcome":"reject"}`); st != http.StatusConflict {
		t.Fatalf("a completed order: %d %s", st, b)
	}
	if st, _ := ctlOK(t, http.MethodPut, control+"/_control/orders/424242/outcome", `{"outcome":"reject"}`); st != http.StatusNotFound {
		t.Fatalf("an unknown order: %d", st)
	}
}

// TestControlAssuranceAndCease: the scenario and cease routes.
func TestControlAssuranceAndCease(t *testing.T) {
	clock := newTestClock()
	o := devOptions("")
	o.dev, o.now = false, clock.Now
	_, c, _, control := controlFake(t, o)
	lo := liveOrder(t, c, clock, "LOC000000000002")
	svc := lo.ServiceID
	scen := fmt.Sprintf("%s/_control/services/%d/assurance-scenario", control, svc)
	if st, b := ctlOK(t, http.MethodPut, scen, `{"scenario":"refused"}`); st != http.StatusNoContent {
		t.Fatalf("scenario: %d %s", st, b)
	}
	if _, _, err := c.RunAssuranceTest(svc, 1); err == nil || !strings.Contains(err.Error(), "422") {
		t.Fatalf("refused: %v", err)
	}
	if st, _ := ctlOK(t, http.MethodPut, scen, `{"scenario":"melted"}`); st != http.StatusUnprocessableEntity {
		t.Fatalf("an unknown scenario: %d", st)
	}
	if st, _ := ctlOK(t, http.MethodPut, fmt.Sprintf("%s/_control/services/999999/assurance-scenario", control), `{"scenario":"green"}`); st != http.StatusNotFound {
		t.Fatalf("an unknown service: %d", st)
	}
	if st, b := ctlOK(t, http.MethodPost, fmt.Sprintf("%s/_control/services/%d/cease", control, svc), ""); st != http.StatusNoContent {
		t.Fatalf("cease: %d %s", st, b)
	}
	if ls, _ := c.GetService(svc); ls.State != "ceased" {
		t.Fatalf("after the cease: %+v", ls)
	}
	if st, _ := ctlOK(t, http.MethodPost, control+"/_control/services/999999/cease", ""); st != http.StatusNotFound {
		t.Fatalf("cease unknown: %d", st)
	}
}

// TestControlHealth: the health answer carries every field.
func TestControlHealth(t *testing.T) {
	o := devOptions("")
	o.upstream = upstreamConfig{PerMinute: 1, Burst: 3, PerDay: 300}
	_, _, _, control := controlFake(t, o)
	st, b := ctlOK(t, http.MethodGet, control+"/_control/health", "")
	var raw map[string]any
	if st != http.StatusOK || json.Unmarshal(b, &raw) != nil {
		t.Fatalf("health: %d %s", st, b)
	}
	up, _ := raw["upstream"].(map[string]any)
	if raw["ok"] != true || up == nil || up["tokens"] != 3.0 || up["today"] != 0.0 || up["per_day"] != 300.0 {
		t.Fatalf("health: %s", b)
	}
}
