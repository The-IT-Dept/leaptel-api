package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

// testClock is a clock a test moves by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeAPIWith serves the fake built from o (its state file in a temp dir
// unless o names one) on a test server.
func fakeAPIWith(t *testing.T, o options) (*fakeServer, *leaptel.Client, string) {
	t.Helper()
	if o.stateFile == "" {
		o.stateFile = filepath.Join(t.TempDir(), "state.json")
	}
	srv := newFakeServerWith(o)
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return srv, leaptel.NewClient(ts.URL, "u", "p"), ts.URL
}

// connect places a connect at loc and returns the order.
func connect(t *testing.T, c *leaptel.Client, loc string) *leaptel.CreateOrderResponse {
	t.Helper()
	lo, _, err := c.CreateOrder(leaptel.CreateOrderParams{CustomerID: 1, Carrier: "nbn", LocationID: loc,
		PlanID: 3538, OrderType: "data", ConnectionType: "new"})
	if err != nil {
		t.Fatal(err)
	}
	return lo
}

// TestSaveOnlyOnChange: polls of a finished order change nothing, so the
// saver writes the file at most once for them.
func TestSaveOnlyOnChange(t *testing.T) {
	clock := newTestClock()
	o := devOptions("")
	o.now = clock.Now
	srv, c, _ := fakeAPIWith(t, o)
	lo := connect(t, c, "LOC000000000002")
	clock.Add(10 * time.Minute)
	if got, _, err := c.GetOrder(lo.OrderID); err != nil || got.Status != "completed" {
		t.Fatalf("connect: %+v %v", got, err)
	}
	srv.state.flush() // the saver's tick
	before := srv.state.writes
	info, err := os.Stat(srv.state.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		clock.Add(time.Second)
		if got, _, err := c.GetOrder(lo.OrderID); err != nil || got.Status != "completed" {
			t.Fatalf("poll %d: %+v %v", i, got, err)
		}
		if _, err := c.GetService(lo.ServiceID); err != nil {
			t.Fatal(err)
		}
		srv.state.flush()
	}
	if n := srv.state.writes - before; n > 1 {
		t.Fatalf("50 reads of a finished order wrote the file %d times", n)
	}
	after, _ := os.Stat(srv.state.stateFile)
	if !after.ModTime().Equal(info.ModTime()) && srv.state.writes == before {
		t.Fatal("the file changed without a counted write")
	}
}

// TestIDBase: with an id base every counter starts there.
func TestIDBase(t *testing.T) {
	o := devOptions("")
	o.idBase = 7000000
	_, c, _ := fakeAPIWith(t, o)
	cust, _, err := c.CreateCustomer(leaptel.CreateCustomerParams{FirstName: "A", LastName: "B", Email: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	lo := connect(t, c, "LOC000000000002")
	if cust.CustomerID != 7000001 || lo.OrderID != 7000001 || lo.ServiceID != 7000001 {
		t.Fatalf("first ids: customer %d, order %d, service %d", cust.CustomerID, lo.OrderID, lo.ServiceID)
	}
}

// TestIDsSurviveReload: counters are part of the saved state.
func TestIDsSurviveReload(t *testing.T) {
	o := devOptions("")
	o.idBase = 7000000
	srv, c, _ := fakeAPIWith(t, o)
	for i := 0; i < 3; i++ {
		connect(t, c, "LOC000000000002")
	}
	srv.state.flush()
	o.stateFile = srv.state.stateFile
	_, c2, _ := fakeAPIWith(t, o)
	if lo := connect(t, c2, "LOC000000000002"); lo.OrderID != 7000004 || lo.ServiceID != 7000004 {
		t.Fatalf("after a reload: order %d, service %d", lo.OrderID, lo.ServiceID)
	}
}

// TestStrictUnknownOrder: strict 404s an unknown order and creates nothing;
// without strict the stub is still made.
func TestStrictUnknownOrder(t *testing.T) {
	o := devOptions("")
	o.strict = true
	srv, _, base := fakeAPIWith(t, o)
	if st, _, b := get(t, base+"/orders/999"); st != http.StatusNotFound {
		t.Fatalf("strict: %d %s", st, b)
	}
	if st, _, b := call(t, http.MethodPatch, base+"/orders/999/appointment", "u", `{"appointment_id":"APT00000001"}`); st != http.StatusNotFound {
		t.Fatalf("strict attach: %d %s", st, b)
	}
	if n := len(srv.state.orders); n != 0 {
		t.Fatalf("strict made %d orders", n)
	}

	lax, _, laxBase := fakeAPIWith(t, devOptions(""))
	if st, _, b := get(t, laxBase+"/orders/999"); st != http.StatusOK {
		t.Fatalf("lax: %d %s", st, b)
	}
	if _, ok := lax.state.orders[999]; !ok {
		t.Fatal("lax made no stub")
	}
}

// TestHealthDegradedOnSaveError: /health is 503 while saves fail.
func TestHealthDegradedOnSaveError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	o := devOptions(filepath.Join(dir, "state.json"))
	srv := newFakeServerWith(o)
	ts := httptest.NewServer(srv.publicRouter())
	defer ts.Close()
	if st, _, b := get(t, ts.URL+"/health"); st != http.StatusOK {
		t.Fatalf("before a save: %d %s", st, b)
	}
	c := leaptel.NewClient(ts.URL+"/api/v1/wholesaler", "u", "p")
	connect(t, c, "LOC000000000002")
	if srv.state.flush() {
		t.Skip("the read-only directory took a write (running as root?)")
	}
	if st, _, b := get(t, ts.URL+"/health"); st != http.StatusServiceUnavailable || !strings.Contains(string(b), `"degraded"`) {
		t.Fatalf("after a failed save: %d %s", st, b)
	}
}
