package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

// TestCancelLifecycle: a cancel answers with an order id (what the caller
// tracks), the order walks to closed with ServiceDisconnected then
// OrderCompleted, and only then is the service cancelled. A second cancel in
// flight answers the same order; a cancelled service can't be cancelled
// again; an unknown one is a 404.
func TestCancelLifecycle(t *testing.T) {
	clock := newTestClock()
	o := devOptions("")
	o.now = clock.Now
	_, c, base := fakeAPIWith(t, o)
	lo := connect(t, c, "LOC000000000002")
	clock.Add(10 * time.Minute)
	if got, _, err := c.GetOrder(lo.OrderID); err != nil || got.Status != "completed" {
		t.Fatalf("connect: %+v %v", got, err)
	}

	co, raw, err := c.CancelService(lo.ServiceID)
	if err != nil || co.OrderID == 0 || co.Action != "cancel" {
		t.Fatalf("cancel: %+v %s %v", co, raw, err)
	}
	if again, _, err := c.CancelService(lo.ServiceID); err != nil || again.OrderID != co.OrderID {
		t.Fatalf("a second cancel in flight: %+v %v", again, err)
	}
	if got, _, _ := c.GetOrder(co.OrderID); got.Status != "accepted" {
		t.Fatalf("just placed: %+v", got)
	}
	if ls, _ := c.GetService(lo.ServiceID); ls.State != "active" {
		t.Fatalf("the service while the cancel is accepted: %s", ls.State)
	}
	clock.Add(90 * time.Second)
	got, _, _ := c.GetOrder(co.OrderID)
	if got.Status == "closed" || !strings.Contains(string(got.NBNCallbacks), "ServiceDisconnected") {
		t.Fatalf("disconnecting: %+v %s", got, got.NBNCallbacks)
	}
	clock.Add(time.Minute)
	got, _, _ = c.GetOrder(co.OrderID)
	var cbs []map[string]string
	if err := json.Unmarshal(got.NBNCallbacks, &cbs); err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, cb := range cbs {
		notes = append(notes, cb["event_notification_type"])
	}
	if got.Status != "closed" || strings.Join(notes, ",") != "OrderAccepted,ServiceDisconnected,OrderCompleted" {
		t.Fatalf("closed: %+v %v", got, notes)
	}
	if ls, _ := c.GetService(lo.ServiceID); ls.State != "cancelled" || ls.FinishDate == "" {
		t.Fatalf("the service after the cancel: %+v", ls)
	}

	// A cancelled service: 422. An unknown one: 404.
	if st, _, b := call(t, http.MethodPost, base+"/services/"+strconv.Itoa(lo.ServiceID)+"/cancel", "u", ""); st != http.StatusUnprocessableEntity {
		t.Fatalf("cancel a cancelled service: %d %s", st, b)
	}
	if st, _, b := call(t, http.MethodPost, base+"/services/999999/cancel", "u", ""); st != http.StatusNotFound {
		t.Fatalf("cancel an unknown service: %d %s", st, b)
	}

	// The cancel body is the client's CancelOrder.
	var decoded leaptel.CancelOrder
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.OrderID == 0 {
		t.Fatalf("body %s: %+v %v", raw, decoded, err)
	}
}
