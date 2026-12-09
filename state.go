package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

// state is the in-memory store for the fake. One mutex guards everything.
//
// When stateFile is non-empty the store is written to that path (atomic
// rename) by runSaver, at most once a tick and only after a change, so fake
// state survives restarts (the caller's database remembers ids across fake
// reboots; without persistence the fake 404s on orders the caller still
// thinks exist).
type state struct {
	mu        sync.Mutex
	stateFile string
	// now is the clock every lifecycle reads (tests move it).
	now func() time.Time
	// strict: an unknown order id is a 404, never lazily created.
	strict bool
	// timing is the lifecycle's pace: timingFast or timingDemo.
	timing string
	// outageIDFloor: allocated outage ids are above it.
	outageIDFloor int

	// dirty says the store changed since the last write; lastErr is the last
	// write's failure (nil after a good one); writes counts good writes.
	dirty   bool
	lastErr error
	writes  int
	// saveMu serialises writes of the file (the saver and the shutdown flush).
	saveMu sync.Mutex

	nextCustomerID    int
	nextOrderID       int
	nextServiceID     int
	nextTestID        int
	nextAppointmentID int
	nextOutageID      int // the last outage id allocated

	customers     map[int]leaptel.Customer
	orders        map[int]*fakeOrder
	services      map[int]*leaptel.Service
	appointments  map[string]*fakeAppt
	assuranceRuns map[int]*fakeAssuranceRun
	outages       map[int]json.RawMessage // records added in dev or through the control API
	fixtures      map[int]fakeOutage      // the fixture records served (empty with -outage-fixtures=false)
	outageLinks   map[int][]int           // service id -> outage ids attached in dev
	scenarios     map[int]string          // service id -> assurance scenario set in dev (none: green)
	sqByLOC       map[string]sqSummary    // location -> its last qualification's summary (sq.go)

	// upstreamDay and upstreamToday are the upstream calls made on a Sydney
	// date, kept so a restart doesn't reset the day's cap.
	upstreamDay   string
	upstreamToday int
}

// Today's counters, used when no id base is given: the first customer is
// 1001, the first order 2001, and so on.
const (
	devCustomerBase    = 1000
	devOrderBase       = 2000
	devServiceBase     = 3000
	devTestBase        = 4000
	devAppointmentBase = 5000
)

// assuranceRunsKeptFor is how long a test run stays in the state file.
const assuranceRunsKeptFor = 30 * 24 * time.Hour

// newState is an empty store. With idBase > 0 every counter starts at it (the
// first id handed out is idBase+1); otherwise at today's dev bases.
func newState(idBase int) *state {
	s := &state{
		now:               time.Now,
		nextCustomerID:    devCustomerBase,
		nextOrderID:       devOrderBase,
		nextServiceID:     devServiceBase,
		nextTestID:        devTestBase,
		nextAppointmentID: devAppointmentBase,
		customers:         map[int]leaptel.Customer{},
		orders:            map[int]*fakeOrder{},
		services:          map[int]*leaptel.Service{},
		appointments:      map[string]*fakeAppt{},
		assuranceRuns:     map[int]*fakeAssuranceRun{},
		outages:           map[int]json.RawMessage{},
		outageLinks:       map[int][]int{},
		scenarios:         map[int]string{},
		sqByLOC:           map[string]sqSummary{},
		fixtures:          map[int]fakeOutage{},
	}
	if idBase > 0 {
		s.nextCustomerID, s.nextOrderID, s.nextServiceID, s.nextTestID, s.nextAppointmentID =
			idBase, idBase, idBase, idBase, idBase
	}
	return s
}

// loadState returns a state primed from the given file path. If the file
// doesn't exist the state starts fresh and saves will recreate it. Pass
// an empty string to disable persistence entirely. Counters read back never
// drop below idBase.
func loadState(path string, idBase int) *state {
	s := newState(idBase)
	s.stateFile = path
	if path == "" {
		return s
	}
	snap, err := readStateFile(path)
	if err != nil {
		slog.Warn("starting fresh", "err", err)
		return s
	}
	if snap == nil {
		return s
	}
	snap.applyTo(s)
	for _, c := range []*int{&s.nextCustomerID, &s.nextOrderID, &s.nextServiceID, &s.nextTestID, &s.nextAppointmentID} {
		*c = max(*c, idBase)
	}
	slog.Info("loaded fake state",
		"path", path,
		"customers", len(s.customers),
		"orders", len(s.orders),
		"services", len(s.services),
		"appointments", len(s.appointments),
		"assurance_runs", len(s.assuranceRuns),
		"outages", len(s.outages))
	return s
}

// readStateFile reads and parses a state file. Nil and no error: no path,
// or no file yet.
func readStateFile(path string) (*stateSnapshot, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading state file %s: %w", path, err)
	}
	var snap stateSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, fmt.Errorf("parsing state file %s: %w", path, err)
	}
	return &snap, nil
}

// stateSnapshot is the on-disk representation of the in-memory store.
type stateSnapshot struct {
	NextCustomerID    int                       `json:"next_customer_id"`
	NextOrderID       int                       `json:"next_order_id"`
	NextServiceID     int                       `json:"next_service_id"`
	NextTestID        int                       `json:"next_test_id"`
	NextAppointmentID int                       `json:"next_appointment_id"`
	NextOutageID      int                       `json:"next_outage_id,omitempty"`
	Customers         map[int]leaptel.Customer  `json:"customers"`
	Orders            map[int]*fakeOrder        `json:"orders"`
	Services          map[int]*leaptel.Service  `json:"services"`
	Appointments      map[string]*fakeAppt      `json:"appointments"`
	AssuranceRuns     map[int]*fakeAssuranceRun `json:"assurance_runs"`
	Outages           map[int]json.RawMessage   `json:"outages,omitempty"`
	OutageLinks       map[int][]int             `json:"outage_links,omitempty"`
	Scenarios         map[int]string            `json:"assurance_scenarios,omitempty"`
	SQByLOC           map[string]sqSummary      `json:"sq_by_loc,omitempty"`
	UpstreamDay       string                    `json:"upstream_day,omitempty"`
	UpstreamToday     int                       `json:"upstream_today,omitempty"`
}

// applyTo copies snapshot fields into s. Missing maps become empty; a
// missing (zero) counter keeps the fresh one.
func (snap *stateSnapshot) applyTo(s *state) {
	for _, c := range []struct {
		dst *int
		v   int
	}{
		{&s.nextCustomerID, snap.NextCustomerID}, {&s.nextOrderID, snap.NextOrderID},
		{&s.nextServiceID, snap.NextServiceID}, {&s.nextTestID, snap.NextTestID},
		{&s.nextAppointmentID, snap.NextAppointmentID},
	} {
		if c.v > 0 {
			*c.dst = c.v
		}
	}
	s.nextOutageID = max(s.nextOutageID, snap.NextOutageID)
	if snap.Customers != nil {
		s.customers = snap.Customers
	}
	if snap.Orders != nil {
		s.orders = snap.Orders
	}
	if snap.Services != nil {
		s.services = snap.Services
	}
	// A state file from before eSLAs: every service is on Standard.
	for _, svc := range s.services {
		if svc.NbnESLA == "" {
			svc.NbnESLA = eslaDisplayName(eslaStandard)
		}
	}
	if snap.Appointments != nil {
		s.appointments = snap.Appointments
	}
	if snap.AssuranceRuns != nil {
		s.assuranceRuns = snap.AssuranceRuns
	}
	if snap.Outages != nil {
		s.outages = snap.Outages
	}
	if snap.OutageLinks != nil {
		s.outageLinks = snap.OutageLinks
	}
	if snap.Scenarios != nil {
		s.scenarios = snap.Scenarios
	}
	if snap.SQByLOC != nil {
		s.sqByLOC = snap.SQByLOC
	}
	s.upstreamDay, s.upstreamToday = snap.UpstreamDay, snap.UpstreamToday
}

// snapshot is the store as written. Caller holds s.mu.
func (s *state) snapshot() stateSnapshot {
	return stateSnapshot{
		NextCustomerID:    s.nextCustomerID,
		NextOrderID:       s.nextOrderID,
		NextServiceID:     s.nextServiceID,
		NextTestID:        s.nextTestID,
		NextAppointmentID: s.nextAppointmentID,
		NextOutageID:      s.nextOutageID,
		Customers:         s.customers,
		Orders:            s.orders,
		Services:          s.services,
		Appointments:      s.appointments,
		AssuranceRuns:     s.assuranceRuns,
		Outages:           s.outages,
		OutageLinks:       s.outageLinks,
		Scenarios:         s.scenarios,
		SQByLOC:           s.sqByLOC,
		UpstreamDay:       s.upstreamDay,
		UpstreamToday:     s.upstreamToday,
	}
}

// upstreamCount is the day's upstream count read back from the file.
func (s *state) upstreamCount() (day string, today int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upstreamDay, s.upstreamToday
}

// recordUpstreamCount keeps the day's upstream count (the upstream's OnCount
// hook). Counts arrive out of order under concurrency; the highest wins.
func (s *state) recordUpstreamCount(day string, today int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if day == s.upstreamDay && today <= s.upstreamToday {
		return
	}
	s.upstreamDay, s.upstreamToday = day, today
	s.markDirty()
}

// markDirty records a change for the next write. Caller holds s.mu.
func (s *state) markDirty() { s.dirty = true }

// flush writes the store when it changed since the last write, reporting
// whether it wrote. A failed write is kept for saveErr and retried at the
// next flush.
func (s *state) flush() bool {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if s.stateFile == "" || !s.dirty {
		s.mu.Unlock()
		return false
	}
	s.pruneAssuranceRuns()
	b, err := json.MarshalIndent(s.snapshot(), "", "  ")
	s.dirty = false
	path := s.stateFile
	s.mu.Unlock()

	if err == nil {
		err = writeFileAtomic(path, b)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		slog.Error("writing state file", "path", path, "err", err)
		s.lastErr = err
		s.dirty = true
		return false
	}
	s.lastErr = nil
	s.writes++
	return true
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// runSaver flushes every tick until ctx ends (the shutdown path flushes once
// more itself).
func (s *state) runSaver(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.flush()
		}
	}
}

// saveErr is the last write's failure, nil once a write succeeds.
func (s *state) saveErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// pruneAssuranceRuns drops test runs older than assuranceRunsKeptFor.
// Caller holds s.mu.
func (s *state) pruneAssuranceRuns() {
	cutoff := s.now().Add(-assuranceRunsKeptFor)
	for id, r := range s.assuranceRuns {
		if !r.StartedAt.IsZero() && r.StartedAt.Before(cutoff) {
			delete(s.assuranceRuns, id)
		}
	}
}

// stamp is how the upstream writes a date and time.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

type fakeAppt struct {
	AppointmentID string
	LocationID    string
	StartDateTime string
	EndDateTime   string
	SlotType      string
	OrderID       int // 0 if not yet attached
}

type fakeAssuranceRun struct {
	TestID     int
	ServiceID  int
	TestNumber int
	Behaviour  string // "sync" | "async"
	Polls      int
	StartedAt  time.Time
	// Response is the full response body returned to clients. We keep it
	// as map[string]any so we can faithfully echo the per-test fields
	// captured in fixtures/ (incl. ones absent from leaptel.AssuranceResult).
	Response map[string]any
}

// --- customer helpers ----------------------------------------------------

func (s *state) createCustomer(c leaptel.Customer) leaptel.Customer {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCustomerID++
	c.CustomerID = s.nextCustomerID
	if c.Active == "" {
		c.Active = "yes"
	}
	if c.BillingDay == "" {
		c.BillingDay = "1"
	}
	s.customers[c.CustomerID] = c
	s.markDirty()
	return c
}

func (s *state) listCustomers(page, perPage int) ([]leaptel.Customer, leaptel.Pagination) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]leaptel.Customer, 0, len(s.customers))
	for _, c := range s.customers {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].CustomerID > all[j].CustomerID })

	total := len(all)
	if perPage <= 0 {
		perPage = 50
	}
	if page <= 0 {
		page = 1
	}
	totalPages := (total + perPage - 1) / perPage
	if totalPages < 1 {
		totalPages = 1
	}

	start := (page - 1) * perPage
	end := start + perPage
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	pg := leaptel.Pagination{
		TotalRecords:   total,
		CurrentPage:    page,
		RecordsPerPage: perPage,
		TotalPages:     totalPages,
	}
	if page > 1 {
		prev := page - 1
		pg.PreviousPage = &prev
	}
	if page < totalPages {
		next := page + 1
		pg.NextPage = &next
	}
	return all[start:end], pg
}

func (s *state) servicesForCustomer(customerID int) []leaptel.CustomerServiceRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []leaptel.CustomerServiceRef{}
	for _, svc := range s.services {
		if svc.CustomerID != customerID {
			continue
		}
		out = append(out, leaptel.CustomerServiceRef{
			ServiceID:    svc.ServiceID,
			CustomerID:   svc.CustomerID,
			State:        svc.State,
			ServiceGroup: svc.ServiceGroup,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServiceID < out[j].ServiceID })
	return out
}

// eSLA ids the fake accepts, and the display names Leaptel's live API reports
// them by on services and orders (nbn_esla).
const eslaStandard = "standard"

var eslaNames = map[string]string{
	"standard":         "Standard",
	"enhanced-12":      "Enhanced - 12",
	"enhanced-12-24-7": "Enhanced - 12 (24/7)",
	"enhanced-8":       "Enhanced - 8",
	"enhanced-8-24-7":  "Enhanced - 8 (24/7)",
	"enhanced-6":       "Enhanced - 6",
	"enhanced-6-24-7":  "Enhanced - 6 (24/7)",
	"enhanced-4":       "Enhanced - 4",
	"enhanced-4-24-7":  "Enhanced - 4 (24/7)",
}

// validESLA reports whether id is an eSLA id Leaptel knows.
func validESLA(id string) bool { _, ok := eslaNames[id]; return ok }

// eslaDisplayName is an eSLA id's display name ("Standard" for "").
func eslaDisplayName(id string) string {
	if n, ok := eslaNames[id]; ok {
		return n
	}
	return eslaNames[eslaStandard]
}

// getService is a copy of the service, made under the lock: the caller
// encodes it while polls may be completing the order behind it.
// leaptel.Service holds only values (no slices or maps), so a plain copy is
// a deep one.
func (s *state) getService(serviceID int) (leaptel.Service, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return leaptel.Service{}, false
	}
	return *svc, true
}

// hasService reports whether the service exists.
func (s *state) hasService(serviceID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.services[serviceID]
	return ok
}

// --- appointment helpers -------------------------------------------------

func (s *state) createAppointment(locationID, start, end, slot string) *fakeAppt {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextAppointmentID++
	id := "APT" + padInt(s.nextAppointmentID, 8)
	a := &fakeAppt{
		AppointmentID: id,
		LocationID:    locationID,
		StartDateTime: start,
		EndDateTime:   end,
		SlotType:      slot,
	}
	s.appointments[id] = a
	s.markDirty()
	return a
}

// --- assurance helpers ---------------------------------------------------

// createAssuranceRun mints a new test run for the given service. Tests
// with a baked-in fixture (see fixtures/) reproduce the exact shape real
// Leaptel returns for that test_number — including the test_result blob
// the portal UI parses. Unknown test numbers fall back to a synthetic
// Service Health envelope.
//
// Every run starts request_status=pending and completes once it's been
// polled at least twice over ~6 seconds — the captured fixtures show real
// runs taking 10–20s, so instant completion would leave the prism poller
// and the live-update UI untested in dev.
func (s *state) createAssuranceRun(serviceID, testNumber int, behaviour string) (int, map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTestID++
	now := stamp(s.now())

	resp := fixtureFor(s.scenarios[serviceID], testNumber)
	if resp == nil {
		resp = syntheticAssuranceResponse(testNumber)
	}

	// Patch identifiers + envelope dates so the response looks fresh.
	resp["test_id"] = s.nextTestID
	resp["service_id"] = serviceID
	resp["test_number"] = testNumber
	resp["requested_dt"] = now
	resp["submitted_dt"] = now
	resp["completed_dt"] = ""
	resp["request_status"] = "pending"

	run := &fakeAssuranceRun{
		TestID:     s.nextTestID,
		ServiceID:  serviceID,
		TestNumber: testNumber,
		Behaviour:  behaviour,
		StartedAt:  s.now(),
		Response:   resp,
	}
	s.assuranceRuns[run.TestID] = run
	s.markDirty()
	return run.TestID, cloneJSONMap(run.Response)
}

// setScenario sets the service's assurance scenario (dev only): its runs
// from now on answer as the scenario's fixtures do.
func (s *state) setScenario(serviceID int, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == scenarioGreen {
		delete(s.scenarios, serviceID)
	} else {
		s.scenarios[serviceID] = name
	}
	s.markDirty()
}

// scenario is the service's assurance scenario: green unless set.
func (s *state) scenario(serviceID int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name, ok := s.scenarios[serviceID]; ok {
		return name
	}
	return scenarioGreen
}

// getAssuranceRun advances the run and returns a copy of its response, made
// under the lock (the stored map is mutated by later polls).
func (s *state) getAssuranceRun(testID int) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.assuranceRuns[testID]
	if !ok {
		return nil, false
	}
	run.Polls++
	// Tests complete once polled twice over ~6 seconds — long enough that
	// watchers see a run in flight, short enough not to drag in dev. A poll
	// alone isn't a change worth a write; the completion is.
	if status, _ := run.Response["request_status"].(string); status == "pending" &&
		run.Polls >= 2 && s.now().Sub(run.StartedAt) >= 6*time.Second {
		run.Response["request_status"] = "completed"
		run.Response["completed_dt"] = stamp(s.now())
		s.markDirty()
	}
	return cloneJSONMap(run.Response), true
}

func (s *state) listAssuranceHistory(serviceID, page, perPage int) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := []map[string]any{}
	for _, r := range s.assuranceRuns {
		if r.ServiceID == serviceID {
			all = append(all, cloneJSONMap(r.Response))
		}
	}
	// test_id is an int on a run made in this process and a float64 on one
	// read back from the state file.
	sort.Slice(all, func(i, j int) bool { return jsonInt(all[i]["test_id"]) > jsonInt(all[j]["test_id"]) })
	if perPage <= 0 {
		perPage = 20
	}
	if page <= 0 {
		page = 1
	}
	start := (page - 1) * perPage
	end := start + perPage
	if start > len(all) {
		start = len(all)
	}
	if end > len(all) {
		end = len(all)
	}
	return all[start:end]
}

// --- utility -------------------------------------------------------------

// cloneJSONMap deep-copies a decoded JSON object (maps and slices recursed;
// scalars are immutable).
func cloneJSONMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneJSONValue(v)
	}
	return out
}

func cloneJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return cloneJSONMap(t)
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = cloneJSONValue(x)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, x := range t {
			out[i] = cloneJSONMap(x)
		}
		return out
	default:
		return v
	}
}

// jsonInt reads a number that may be an int (set in this process) or a
// float64 or json.Number (decoded from JSON).
func jsonInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func padInt(n, width int) string {
	return fmt.Sprintf("%0*d", width, n)
}
