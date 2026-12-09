package main

import (
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

var avcRe = regexp.MustCompile(`^AVC9\d{11}$`)

// fttnFake is a fake whose upstream answers the FTTN fixture, on a moving
// clock.
func fttnFake(t *testing.T, stateFile string, clock *testClock) (*fakeServer, *leaptel.Client, *upstreamDouble) {
	t.Helper()
	sq, err := os.ReadFile("fixtures/sq/fttn.json")
	if err != nil {
		t.Fatal(err)
	}
	d, url := newUpstreamDouble(t)
	d.sq = sq
	o := devOptions(stateFile)
	o.now = clock.Now
	o.upstream = upstreamConfig{BaseURL: url, SQTTL: 24 * time.Hour}
	srv, c, _ := fakeAPIWith(t, o)
	return srv, c, d
}

// complete walks a connect at loc to completion and returns its service.
func complete(t *testing.T, c *leaptel.Client, clock *testClock, loc string) *leaptel.Service {
	t.Helper()
	lo := connect(t, c, loc)
	clock.Add(time.Hour)
	if got, _, err := c.GetOrder(lo.OrderID); err != nil || got.Status != "completed" {
		t.Fatalf("connect at %s: %+v %v", loc, got, err)
	}
	ls, err := c.GetService(lo.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	return ls
}

const fttnLOC = "LOC000000000012"

func checkFTTN(t *testing.T, ls *leaptel.Service) {
	t.Helper()
	if ls.AccessTechnology != "FTTN" || ls.POI.POIIdentifier != "2SMP" || ls.POI.CSAIdentifier != "CSA000000000012" ||
		ls.CopperPairID != "CPI000000000012" || ls.AccessType != "NCAS" || ls.PlanSpeed != "100/40" {
		t.Fatalf("not from the qualification: %+v", ls)
	}
	if !avcRe.MatchString(ls.AVCID) {
		t.Fatalf("AVC %q", ls.AVCID)
	}
}

// TestCompletionFromSQ: a service completes with the technology and POI its
// location's qualification gave.
func TestCompletionFromSQ(t *testing.T) {
	clock := newTestClock()
	_, c, _ := fttnFake(t, "", clock)
	if _, err := c.ServiceQualification(fttnLOC); err != nil {
		t.Fatal(err)
	}
	checkFTTN(t, complete(t, c, clock, fttnLOC))
}

// TestCompletionAfterReloadAndTTL: the summary outlives the call cache and a
// restart.
func TestCompletionAfterReloadAndTTL(t *testing.T) {
	clock := newTestClock()
	srv, c, _ := fttnFake(t, "", clock)
	if _, err := c.ServiceQualification(fttnLOC); err != nil {
		t.Fatal(err)
	}
	clock.Add(48 * time.Hour)
	if _, ok := srv.up.cachedSQ(fttnLOC); ok {
		t.Fatal("the call cache outlived its TTL")
	}
	srv.state.flush()
	_, c2, d2 := fttnFake(t, srv.state.stateFile, clock)
	checkFTTN(t, complete(t, c2, clock, fttnLOC))
	if d2.total() != 0 {
		t.Fatalf("the reloaded fake called the upstream: %v", d2.calls)
	}
}

// TestCTagUniquePerLVC: 200 services on one LVC get 200 distinct C-tags in
// 2-4094.
func TestCTagUniquePerLVC(t *testing.T) {
	clock := newTestClock()
	_, c, _ := fakeAPIWith(t, options{now: clock.Now})
	var ids []int
	for i := 0; i < 200; i++ {
		lo, _, err := c.CreateOrder(leaptel.CreateOrderParams{CustomerID: 1, Carrier: "nbn", LocationID: "LOC000000000002",
			PlanID: 3538, OrderType: "data", ConnectionType: "new", Layer2: "yes", LVCID: "LVC000000000021", LVCCTag: "0"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, lo.OrderID)
	}
	clock.Add(time.Hour)
	seen := map[string]bool{}
	for _, id := range ids {
		o, _, err := c.GetOrder(id)
		if err != nil || o.Status != "completed" {
			t.Fatalf("order %d: %+v %v", id, o, err)
		}
		ls, err := c.GetService(o.ServiceID)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(ls.Layer2Details.LVCCTag)
		if err != nil || n < 2 || n > 4094 || ls.Layer2Details.LVCID != "LVC000000000021" {
			t.Fatalf("service %d: %+v", o.ServiceID, ls.Layer2Details)
		}
		if seen[ls.Layer2Details.LVCCTag] {
			t.Fatalf("C-tag %s twice", ls.Layer2Details.LVCCTag)
		}
		seen[ls.Layer2Details.LVCCTag] = true
	}
}

// TestCompletionWithoutSQ: a location never qualified through the fake gets
// the canned values, with the synthetic AVC.
func TestCompletionWithoutSQ(t *testing.T) {
	clock := newTestClock()
	_, c, _ := fakeAPIWith(t, options{now: clock.Now})
	ls := complete(t, c, clock, "LOC000000000002")
	if ls.AccessTechnology != "FTTP" || ls.POI.POIIdentifier != "POI001" || !avcRe.MatchString(ls.AVCID) ||
		ls.Layer2Details.LVCID != defaultLVC || ls.NTDID == "" {
		t.Fatalf("canned: %+v", ls)
	}
}
