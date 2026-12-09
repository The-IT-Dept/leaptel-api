package main

import (
	"testing"
	"time"
)

// TestDemoTiming: in demo timing an even-LOC connect is provisioning at 5
// minutes and completes between 25 and 41; a reload keeps its stage times;
// fast still completes at 5 minutes.
func TestDemoTiming(t *testing.T) {
	for i, loc := range []string{"LOC000000000002", "LOC000000000004", "LOC000000000006"} {
		clock := newTestClock()
		o := devOptions("")
		o.idBase = 7000000 + 17*i // a different draw each
		o.timing = timingDemo
		o.now = clock.Now
		srv, c, _ := fakeAPIWith(t, o)
		lo := connect(t, c, loc)
		start := clock.Now()
		clock.Add(5 * time.Minute)
		if got, _, _ := c.GetOrder(lo.OrderID); got.State != "provisioning" {
			t.Fatalf("%s at 5 min: %s", loc, got.State)
		}
		ends := demoTimes(lo.OrderID).connect
		if ends[2] < 25*time.Minute || ends[2] > 40*time.Minute {
			t.Fatalf("connect takes %v", ends[2])
		}

		// A reload keeps the order's times.
		srv.state.flush()
		o.stateFile = srv.state.stateFile
		_, c2, _ := fakeAPIWith(t, o)
		for clock.Now().Sub(start) < 25*time.Minute {
			if got, _, _ := c2.GetOrder(lo.OrderID); got.Status == "completed" {
				t.Fatalf("%s completed at %v", loc, clock.Now().Sub(start))
			}
			clock.Add(time.Minute)
		}
		var doneAt time.Duration
		for clock.Now().Sub(start) <= 41*time.Minute {
			if got, _, _ := c2.GetOrder(lo.OrderID); got.Status == "completed" {
				doneAt = clock.Now().Sub(start)
				break
			}
			clock.Add(30 * time.Second)
		}
		if doneAt == 0 || doneAt < ends[2] || doneAt > ends[2]+30*time.Second {
			t.Fatalf("%s completed at %v, its time is %v", loc, doneAt, ends[2])
		}
	}

	clock := newTestClock()
	o := devOptions("")
	o.now = clock.Now
	_, c, _ := fakeAPIWith(t, o)
	lo := connect(t, c, "LOC000000000002")
	clock.Add(5 * time.Minute)
	if got, _, _ := c.GetOrder(lo.OrderID); got.Status != "completed" {
		t.Fatalf("fast at 5 min: %+v", got)
	}
}
