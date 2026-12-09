package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

// getJSON GETs url with Basic Auth and decodes the body into a value, failing
// the test on a non-200 or a body that isn't JSON. Safe from goroutines (it
// reports with Errorf).
func getJSON(t *testing.T, url string) bool {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.SetBasicAuth("u", "p")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("GET %s: %v", url, err)
		return false
	}
	defer resp.Body.Close()
	var v any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Errorf("GET %s: not JSON: %v", url, err)
		return false
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET %s: %d %v", url, resp.StatusCode, v)
		return false
	}
	return true
}

// TestConcurrentAssurancePolls: polls of a test and reads of the history at
// once neither race nor crash (the stored response map is mutated by polls;
// handlers encode copies).
func TestConcurrentAssurancePolls(t *testing.T) {
	_, c, base := fakeAPI(t)
	const svc = 3101
	res, _, err := c.RunAssuranceTest(svc, 1)
	if err != nil {
		t.Fatal(err)
	}
	testURL := fmt.Sprintf("%s/services/%d/assurance-tests/%d", base, svc, res.TestID)
	histURL := fmt.Sprintf("%s/services/%d/assurance-tests-history", base, svc)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				url := testURL
				if i%2 == 1 {
					url = histURL
				}
				if !getJSON(t, url) {
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestConcurrentServiceReads: reads of a service while its connect completes
// (polls write the service row) don't race.
func TestConcurrentServiceReads(t *testing.T) {
	srv, c, base := fakeAPI(t)
	lo, _, err := c.CreateOrder(leaptel.CreateOrderParams{CustomerID: 1, Carrier: "nbn", LocationID: "LOC000000000002",
		PlanID: 3538, OrderType: "data", ConnectionType: "new"})
	if err != nil {
		t.Fatal(err)
	}
	srv.age(lo.OrderID, 10*time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if !getJSON(t, fmt.Sprintf("%s/orders/%d", base, lo.OrderID)) {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if !getJSON(t, fmt.Sprintf("%s/services/%d", base, lo.ServiceID)) {
					return
				}
			}
		}()
	}
	wg.Wait()
	if ls, err := c.GetService(lo.ServiceID); err != nil || ls.State != "active" {
		t.Fatalf("after the connect: %+v %v", ls, err)
	}
}

// TestHistorySortAfterReload: the history is newest first after the state is
// read back from the file (test ids come back as float64).
func TestHistorySortAfterReload(t *testing.T) {
	srv, c, _ := fakeAPI(t)
	const svc = 3101
	var ids []int
	for i := 0; i < 3; i++ {
		res, _, err := c.RunAssuranceTest(svc, 1)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.TestID)
	}
	srv.state.flush()
	again := loadState(srv.state.stateFile, 0)
	hist := again.listAssuranceHistory(svc, 1, 20)
	if len(hist) != 3 {
		t.Fatalf("history: %d runs", len(hist))
	}
	for i, h := range hist {
		if got, want := jsonInt(h["test_id"]), ids[len(ids)-1-i]; got != want {
			t.Fatalf("history[%d] is test %d, want %d (newest first)", i, got, want)
		}
	}
}
