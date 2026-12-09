package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/the-it-dept/leaptel-api/leaptel"
)

// fakeOrder is the server-side representation of an order. The lifecycle is
// driven by GET /orders/{id} polls (read against the state's clock) and the
// PATCH /orders/{id}/appointment call.
type fakeOrder struct {
	OrderID    int
	ServiceID  int
	CustomerID int
	LocationID string
	ProductID  string
	// NTDType is set on Accelerate Great upgrade orders (1_PORT / 4_PORT /
	// NTD_2.5). A non-empty value forces the install-appointment flow — a
	// next-gen NTD swap or fibre connect always needs a tech onsite.
	NTDType string
	// NTDID and NTDPort are the NTD and UNI-D port the order asked for
	// (FTTP); the completed service reports them back like the real API
	// does.
	NTDID   string `json:",omitempty"`
	NTDPort string
	// LVCID is the LVC a layer 2 order asked for.
	LVCID string `json:",omitempty"`
	// SQ is the location's qualification summary when the order was placed
	// (nil: never qualified through the fake; the canned values apply).
	SQ *sqSummary `json:",omitempty"`
	// COAT="yes" marks a Change Of Access Technology (FTTC/N → FTTP fibre
	// connect) — a fibre build that also needs a tech onsite.
	COAT          string
	StartDate     string
	FinishDate    string
	AppointmentID string
	// Action distinguishes connects from service changes: "provision"
	// (default), "modify" (speed change), "esla" (service level change),
	// "cancel".
	Action string
	// ESLA is the eSLA id a connect asked for, or the one an esla modify
	// sets; the service shows its display name once the order completes.
	ESLA      string
	CreatedAt time.Time
	// AppointmentAttachedAt drives the staged post-booking progression
	// (appointment_scheduled → technician_onsite → activating → completed).
	AppointmentAttachedAt time.Time

	// Polls received so far (informational; not a change worth a write).
	Polls int

	// Outcome is what the control API chose for the order (outcome*
	// constants; "" leaves the lifecycle to the LOC parity). OutcomeReason
	// is a reject's or delay's text; DelayUntil holds the order on_hold, and
	// its stage clock restarts there.
	Outcome       string    `json:",omitempty"`
	OutcomeReason string    `json:",omitempty"`
	DelayUntil    time.Time `json:",omitzero"`

	// Final is the order's last answer once it has finished (completed,
	// rejected, closed or cancelled): later polls repeat it and change
	// nothing.
	Final *orderAnswer `json:",omitempty"`
}

// orderAnswer is an order's status, state and callbacks as a poll answers
// them.
type orderAnswer struct {
	Status    string
	State     string
	Callbacks json.RawMessage
}

// finished reports whether the order has nothing more to do.
func (o *fakeOrder) finished() bool { return o.Final != nil }

// --- timing ----------------------------------------------------------------

// orderTimes are an order's stage ends, measured from its stage clock (the
// order, the appointment's attachment, or the end of a delay).
type orderTimes struct {
	connect [3]time.Duration // accepted, provisioning, activating; completes at the last
	appt    [3]time.Duration // appointment_scheduled, technician_dispatched, activating
	modify  [2]time.Duration // accepted, provisioning; completes at the last
	cancel  [2]time.Duration // accepted, disconnecting; closes at the last
}

// fastTimes: the whole connect in 5 minutes, a plain modify in 90 seconds.
var fastTimes = orderTimes{
	connect: [3]time.Duration{60 * time.Second, 3 * time.Minute, 5 * time.Minute},
	appt:    [3]time.Duration{60 * time.Second, 3 * time.Minute, 5 * time.Minute},
	modify:  [2]time.Duration{30 * time.Second, 90 * time.Second},
	cancel:  [2]time.Duration{60 * time.Second, 2 * time.Minute},
}

// The lifecycle timings (-timing).
const (
	timingFast = "fast"
	timingDemo = "demo"
)

// times are the order's stage ends under the state's timing.
func (s *state) times(o *fakeOrder) orderTimes {
	if s.timing == timingDemo {
		return demoTimes(o.OrderID)
	}
	return fastTimes
}

// demoTimes are an order's stage ends in demo timing, drawn once from its id
// (so a restart keeps them): a connect takes 25-40 minutes, an appointment's
// install about 10 once booked, a modify 2-5, a cancel 10-20.
func demoTimes(orderID int) orderTimes {
	r := rand.New(rand.NewPCG(uint64(orderID), 0x9e3779b97f4a7c15))
	between := func(lo, hi time.Duration) time.Duration {
		return lo + time.Duration(r.Int64N(int64((hi-lo)/time.Second)+1))*time.Second
	}
	var t orderTimes
	accepted, provisioning, activating := between(time.Minute, 3*time.Minute), between(10*time.Minute, 20*time.Minute), between(10*time.Minute, 15*time.Minute)
	if total := accepted + provisioning + activating; total < 25*time.Minute {
		activating += 25*time.Minute - total
	}
	t.connect = [3]time.Duration{accepted, accepted + provisioning, accepted + provisioning + activating}
	scheduled, onsite, finishing := between(30*time.Second, 2*time.Minute), between(5*time.Minute, 8*time.Minute), between(3*time.Minute, 5*time.Minute)
	t.appt = [3]time.Duration{scheduled, scheduled + onsite, scheduled + onsite + finishing}
	modAccepted, modProvisioning := between(20*time.Second, time.Minute), between(2*time.Minute, 4*time.Minute)
	t.modify = [2]time.Duration{modAccepted, modAccepted + modProvisioning}
	t.cancel = [2]time.Duration{between(time.Minute, 3*time.Minute), between(10*time.Minute, 20*time.Minute)}
	return t
}

// --- creating orders -------------------------------------------------------

func (s *state) createOrder(p leaptel.CreateOrderParams) fakeOrder {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextOrderID++
	s.nextServiceID++
	now := s.now()

	o := &fakeOrder{
		OrderID:    s.nextOrderID,
		ServiceID:  s.nextServiceID,
		CustomerID: p.CustomerID,
		LocationID: p.LocationID,
		ProductID:  p.ProductID,
		NTDType:    p.NTDType,
		NTDID:      p.NTDID,
		NTDPort:    p.NTDPort,
		LVCID:      p.LVCID,
		COAT:       p.COAT,
		ESLA:       p.ESLA,
		StartDate:  stamp(now),
		CreatedAt:  now.UTC(),
	}
	if sum, ok := s.sqByLOC[p.LocationID]; ok {
		o.SQ = &sum
	}
	s.orders[o.OrderID] = o

	// Provision a backing service row in "provisioning" state. Filled out
	// fully when the order completes. The realm is cosmetic fake data —
	// the real API derives it from the RSP account, not the order.
	username := strings.ToLower(strings.ReplaceAll(p.ContactFirstName+p.ContactLastName, " ", "")) +
		"@theitdept.au"
	s.services[o.ServiceID] = &leaptel.Service{
		ServiceID:        o.ServiceID,
		CustomerID:       o.CustomerID,
		State:            "provisioning",
		Identifier:       p.LocationID,
		ServiceAddress:   strings.TrimSpace(p.ContactAddress + ", " + p.ContactSuburb + " " + p.ContactState + " " + p.ContactPostcode),
		AccessTechnology: "FTTP",
		ProductID:        p.ProductID,
		ServiceGroup:     "data",
		PPPoEUsername:    username,
		StartDate:        o.StartDate,
		NbnESLA:          eslaDisplayName(eslaStandard),
	}
	s.markDirty()
	return *o
}

// createModifyOrder raises a speed-change order against an existing service.
// A non-empty replacementNTD makes it an NTD swap, which needs a tech onsite
// (appointment flow) — a plain speed change doesn't. Returns false when the
// service doesn't exist.
func (s *state) createModifyOrder(serviceID int, productID, replacementNTD string) (fakeOrder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return fakeOrder{}, false
	}
	s.nextOrderID++
	now := s.now()
	o := &fakeOrder{
		OrderID:    s.nextOrderID,
		ServiceID:  serviceID,
		CustomerID: svc.CustomerID,
		LocationID: svc.Identifier,
		ProductID:  productID,
		NTDType:    replacementNTD,
		Action:     "modify",
		StartDate:  stamp(now),
		CreatedAt:  now.UTC(),
	}
	s.orders[o.OrderID] = o
	s.markDirty()
	return *o, true
}

// The nbn callback reasons a plain modify reports at accepted, in progress
// and completed: a speed change's, and a service level change's.
var (
	modifyReasons = [3]string{"NBN has accepted the speed change", "NBN is moving the AVC to the new speed tier",
		"Speed change complete; service is on the new tier"}
	eslaReasons = [3]string{"NBN has accepted the service level change", "NBN is applying the new service level",
		"Service level change complete"}
)

// callback is a one-entry nbn_callbacks array.
func callback(note, status, reason string) json.RawMessage {
	b, _ := json.Marshal([]map[string]string{{"event_note": note, "status": status, "reason": reason}})
	return b
}

// errESLARefused is why the fake turns a service level change away: the
// service isn't active, or another change on it hasn't finished.
type errESLARefused string

func (e errESLARefused) Error() string { return string(e) }

// modifyInFlight reports whether a plain modify (speed or service level) on
// the service is still running. Connects, cancels and NTD swaps don't count.
// Caller holds s.mu.
func (s *state) modifyInFlight(serviceID int) bool {
	for _, o := range s.orders {
		if o.ServiceID != serviceID || o.NTDType != "" || (o.Action != "modify" && o.Action != "esla") {
			continue
		}
		if !o.finished() && o.FinishDate == "" && s.now().Sub(o.clockFrom(o.CreatedAt)) < s.times(o).modify[1] {
			return true
		}
	}
	return false
}

// createESLAOrder raises a service level change against an existing service:
// it progresses like a plain speed change and, on completion, sets the
// service's nbn_esla. Returns false when the service doesn't exist, and an
// errESLARefused when the service isn't active or a change is in flight.
func (s *state) createESLAOrder(serviceID int, level string) (fakeOrder, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return fakeOrder{}, false, nil
	}
	if svc.State != "active" {
		return fakeOrder{}, true, errESLARefused("service is not active")
	}
	if s.modifyInFlight(serviceID) {
		return fakeOrder{}, true, errESLARefused("service has an order in progress")
	}
	s.nextOrderID++
	now := s.now()
	o := &fakeOrder{
		OrderID:    s.nextOrderID,
		ServiceID:  serviceID,
		CustomerID: svc.CustomerID,
		LocationID: svc.Identifier,
		ProductID:  svc.ProductID,
		Action:     "esla",
		ESLA:       level,
		StartDate:  stamp(now),
		CreatedAt:  now.UTC(),
	}
	s.orders[o.OrderID] = o
	s.markDirty()
	return *o, true, nil
}

// setESLA sets a service's nbn_esla directly (dev-only): a change made in
// the upstream's portal, or an eSLA a plan modify dropped.
func (s *state) setESLA(serviceID int, level string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return false
	}
	svc.NbnESLA = eslaDisplayName(level)
	s.markDirty()
	return true
}

// errCancelRefused: the service is already gone.
var errCancelRefused = errESLARefused("service is not active")

// createCancelOrder raises a cancel order for a service, as the real API
// does: the order walks accepted, then nbn's ServiceDisconnected, then
// closed with OrderCompleted, and only then is the service cancelled. A
// cancel already in flight is answered with that order. A connect still in
// flight on the service is cancelled with it. False: no such service; an
// errCancelRefused: the service is already cancelled or ceased.
func (s *state) createCancelOrder(serviceID int) (fakeOrder, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return fakeOrder{}, false, nil
	}
	for _, o := range s.orders {
		if o.ServiceID == serviceID && o.Action == "cancel" && !o.finished() {
			return *o, true, nil
		}
	}
	if svc.State == "cancelled" || svc.State == "ceased" {
		return fakeOrder{}, true, errCancelRefused
	}
	for _, o := range s.orders {
		if o.ServiceID == serviceID && (o.Action == "" || o.Action == "provision") && !o.finished() {
			s.finish(o, orderAnswer{"cancelled", "cancelled",
				callback("ORDER_CANCELLED", "cancelled", "The order was cancelled by a cancel of the service")})
		}
	}
	s.nextOrderID++
	now := s.now()
	o := &fakeOrder{
		OrderID:    s.nextOrderID,
		ServiceID:  serviceID,
		CustomerID: svc.CustomerID,
		LocationID: svc.Identifier,
		ProductID:  svc.ProductID,
		Action:     "cancel",
		StartDate:  stamp(now),
		CreatedAt:  now.UTC(),
	}
	s.orders[o.OrderID] = o
	s.markDirty()
	return *o, true, nil
}

// nbnEvent is one callback in the real API's shape (its notification type),
// with the same word as the note.
func nbnEvent(notification, status, reason string) map[string]string {
	return map[string]string{"event_notification_type": notification, "event_note": notification, "status": status, "reason": reason}
}

func callbacks(events ...map[string]string) json.RawMessage {
	b, _ := json.Marshal(events)
	return b
}

var (
	evCancelAccepted = nbnEvent("OrderAccepted", "accepted", "NBN has accepted the disconnection")
	evDisconnected   = nbnEvent("ServiceDisconnected", "in_progress", "NBN has disconnected the service")
	evCancelDone     = nbnEvent("OrderCompleted", "completed", "Disconnection complete")
)

// ceaseService simulates carrier-side churn: the service is closed out at
// the carrier without the caller asking (customer moved away, premises
// disconnected). Lets the caller exercise its reconcile job.
func (s *state) ceaseService(serviceID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[serviceID]
	if !ok {
		return false
	}
	svc.State = "ceased"
	svc.FinishDate = stamp(s.now())
	s.markDirty()
	return true
}

// --- polling ---------------------------------------------------------------

// pollOrder advances the state machine and returns the Order JSON the
// client should see. False: no such order (strict mode only; otherwise an
// unknown id is lazily created).
//
// The flow branches on the LOC ID's last digit:
//   - ODD  → appointment-required: first poll emits APPOINTMENT_REQUIRED;
//     after the customer attaches an appointment we walk a staged install
//     progression.
//   - EVEN → auto-provision: skip the appointment step entirely and walk
//     an accepted→provisioning→activating→completed progression
//     driven by time since order creation.
//
// Unknown (lazy-created) orders default to appointment-required.
func (s *state) pollOrder(orderID int) (*leaptel.Order, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	o, ok := s.lookupOrder(orderID, "poll")
	if !ok {
		return nil, false
	}
	o.Polls++

	action := o.Action
	if action == "" {
		action = "provision"
	}
	out := &leaptel.Order{
		OrderID:    o.OrderID,
		ServiceID:  o.ServiceID,
		CustomerID: o.CustomerID,
		ProductID:  o.ProductID,
		StartDate:  o.StartDate,
		FinishDate: o.FinishDate,
		Action:     action,
		NbnESLA:    eslaDisplayName(eslaStandard),
	}
	// The order reads carry the service's eSLA as nbn has it now (live).
	defer func() {
		if svc, ok := s.services[o.ServiceID]; ok && svc.NbnESLA != "" {
			out.NbnESLA = svc.NbnESLA
		}
	}()

	if !o.finished() {
		s.advance(o, action)
	}
	ans := s.answer(o, action)
	out.Status, out.State, out.NBNCallbacks = ans.Status, ans.State, ans.Callbacks
	out.FinishDate = o.FinishDate
	return out, true
}

// lookupOrder finds an order by id. Unknown ids are 404s in strict mode;
// otherwise they're lazily created: the caller's database may carry ids from
// an earlier fake run whose state was lost, and a stub beats dead-ending
// the caller with 404s. Caller holds s.mu.
func (s *state) lookupOrder(orderID int, why string) (*fakeOrder, bool) {
	if o, ok := s.orders[orderID]; ok {
		return o, true
	}
	if s.strict {
		return nil, false
	}
	slog.Warn("lazy-creating unknown order", "order_id", orderID, "on", why)
	now := s.now()
	o := &fakeOrder{
		OrderID:   orderID,
		StartDate: stamp(now),
		CreatedAt: now.UTC(),
	}
	s.orders[orderID] = o
	if orderID >= s.nextOrderID {
		s.nextOrderID = orderID
	}
	s.markDirty()
	return o, true
}

// The callbacks each stage reports.
var (
	cbApptRequired = json.RawMessage(`[{"event_note":"APPOINTMENT_REQUIRED","status":"on_hold","reason":"NBN requires a technician appointment"}]`)
	cbApptBooked   = json.RawMessage(`[{"event_note":"APPOINTMENT_BOOKED","status":"scheduled","reason":"NBN appointment reserved; technician will attend on scheduled date"}]`)
	cbAccepted     = json.RawMessage(`[{"event_note":"ORDER_ACCEPTED","status":"accepted","reason":"NBN has accepted the order and queued it for provisioning"}]`)
	cbSiteVisit    = json.RawMessage(`[{"event_note":"SITE_VISIT_STARTED","status":"in_progress","reason":"NBN technician has arrived onsite and is starting the install"}]`)
	cbProvisioning = json.RawMessage(`[{"event_note":"PROVISIONING","status":"in_progress","reason":"NBN is provisioning the service on the access network"}]`)
	cbActivating   = json.RawMessage(`[{"event_note":"ACTIVATION_IN_PROGRESS","status":"in_progress","reason":"Service is being activated on the NBN access network"}]`)
	cbCompleted    = json.RawMessage(`[{"event_note":"COMPLETED","status":"completed","reason":"Order fulfilled; service is live"}]`)
)

// needsAppt says whether a connect or NTD swap waits for an appointment: as
// the control API chose, else an upgrade order (next-gen NTD swap / fibre
// connect / COAT) always does, otherwise the LOC parity decides.
func (o *fakeOrder) needsAppt() bool {
	switch o.Outcome {
	case outcomeComplete:
		return false
	case outcomeAppointment:
		return true
	}
	return needsAppointment(o.LocationID) || o.NTDType != "" || o.COAT == "yes"
}

// clockFrom is base, or the end of a delay when that's later: a delayed
// order's stage clock restarts when the delay ends.
func (o *fakeOrder) clockFrom(base time.Time) time.Time {
	if o.DelayUntil.After(base) {
		return o.DelayUntil
	}
	return base
}

// The outcomes the control API can choose for an order.
const (
	outcomeComplete    = "complete"
	outcomeAppointment = "appointment_required"
	outcomeReject      = "reject"
	outcomeDelay       = "delay"

	defaultRejectReason = "nbn rejected the order: the location isn't serviceable"
	defaultDelayReason  = "nbn has delayed the order"
	maxDelayMinutes     = 10080
)

// Why setOutcome refused.
var (
	errOutcomeFinished = errors.New("the order has already finished")
	errOutcomeInvalid  = errors.New("outcome must be complete, appointment_required, reject or delay (delay_minutes 1-10080)")
)

// setOutcome chooses an order's outcome. A reject finishes the order at once
// (a connect's service row goes with it); a delay holds it on_hold for
// delayMinutes. False: no such order.
func (s *state) setOutcome(orderID int, outcome, reason string, delayMinutes int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.orders[orderID]
	if !ok {
		return false, nil
	}
	switch outcome {
	case outcomeComplete, outcomeAppointment, outcomeReject:
	case outcomeDelay:
		if delayMinutes < 1 || delayMinutes > maxDelayMinutes {
			return true, errOutcomeInvalid
		}
	default:
		return true, errOutcomeInvalid
	}
	action := o.Action
	if action == "" {
		action = "provision"
	}
	if !o.finished() {
		s.advance(o, action) // settle an order whose time has already come
	}
	if o.finished() {
		return true, errOutcomeFinished
	}
	switch outcome {
	case outcomeReject:
		if reason == "" {
			reason = defaultRejectReason
		}
		o.Outcome, o.OutcomeReason = outcome, reason
		cbs := appendEvent(s.answer(o, action).Callbacks, nbnEvent("OrderRejected", "rejected", reason))
		s.finish(o, orderAnswer{"rejected", "rejected", cbs})
		if action == "provision" {
			delete(s.services, o.ServiceID)
		}
	case outcomeDelay:
		if reason == "" {
			reason = defaultDelayReason
		}
		o.OutcomeReason = reason
		o.DelayUntil = s.now().Add(time.Duration(delayMinutes) * time.Minute).UTC()
	default:
		o.Outcome = outcome
	}
	s.markDirty()
	return true, nil
}

// appendEvent adds ev to a callbacks array.
func appendEvent(raw json.RawMessage, ev map[string]string) json.RawMessage {
	var list []map[string]any
	_ = json.Unmarshal(raw, &list)
	item := map[string]any{}
	for k, v := range ev {
		item[k] = v
	}
	b, _ := json.Marshal(append(list, item))
	return b
}

// advance finishes the order when its time has come, doing the finish's side
// effects once. Caller holds s.mu; o isn't finished.
func (s *state) advance(o *fakeOrder, action string) {
	now := s.now()
	t := s.times(o)
	switch {
	case now.Before(o.DelayUntil):
		return
	case action == "cancel":
		if now.Sub(o.clockFrom(o.CreatedAt)) < t.cancel[1] {
			return
		}
		s.finish(o, orderAnswer{"closed", "closed", callbacks(evCancelAccepted, evDisconnected, evCancelDone)})
		if svc, ok := s.services[o.ServiceID]; ok {
			svc.State = "cancelled"
			svc.FinishDate = o.FinishDate
		}
	case (action == "modify" || action == "esla") && o.NTDType == "":
		if now.Sub(o.clockFrom(o.CreatedAt)) < t.modify[1] {
			return
		}
		reasons := modifyReasons
		if action == "esla" {
			reasons = eslaReasons
		}
		s.finish(o, orderAnswer{"completed", "completed", callback("COMPLETED", "completed", reasons[2])})
		if svc, ok := s.services[o.ServiceID]; ok {
			if action == "esla" {
				svc.NbnESLA = eslaDisplayName(o.ESLA) // a plan modify keeps the service's eSLA
			} else {
				svc.ProductID = o.ProductID
			}
		}
	default:
		start, ok := s.stageStart(o)
		if !ok || now.Sub(start) < s.stageEnds(o)[2] {
			return
		}
		s.finish(o, orderAnswer{"completed", "completed", cbCompleted})
		if svc, ok := s.services[o.ServiceID]; ok {
			if action == "modify" {
				// NTD swap: the service already has its identity; move it
				// to the target product on the new NTD.
				svc.State = "active"
				svc.ProductID = o.ProductID
				svc.NTDID = "NTD" + padInt(o.ServiceID, 9) + "-" + o.NTDType
				svc.FinishDate = o.FinishDate
			} else {
				s.completeService(svc, o)
			}
		}
	}
}

// finish records the order's final answer and finish date. Caller holds s.mu.
func (s *state) finish(o *fakeOrder, a orderAnswer) {
	o.FinishDate = stamp(s.now())
	o.Final = &a
	s.markDirty()
}

// stageStart is when the order's stage clock started: the appointment's
// attachment on an order that needs one (false while it waits for one), else
// the order; or the end of a delay after either. Caller holds s.mu.
func (s *state) stageStart(o *fakeOrder) (time.Time, bool) {
	if o.needsAppt() {
		if o.AppointmentID == "" {
			return time.Time{}, false
		}
		return o.clockFrom(o.AppointmentAttachedAt), true
	}
	return o.clockFrom(o.CreatedAt), true
}

// stageEnds are the connect (or NTD swap) stage ends that apply to o.
func (s *state) stageEnds(o *fakeOrder) [3]time.Duration {
	if o.needsAppt() {
		return s.times(o).appt
	}
	return s.times(o).connect
}

// answer is what a poll says about the order now. Caller holds s.mu.
func (s *state) answer(o *fakeOrder, action string) orderAnswer {
	if o.finished() {
		return *o.Final
	}
	now := s.now()
	t := s.times(o)
	if now.Before(o.DelayUntil) {
		return orderAnswer{"in_progress", "on_hold", callback("ORDER_DELAYED", "on_hold", o.OutcomeReason)}
	}
	if action == "cancel" {
		if now.Sub(o.clockFrom(o.CreatedAt)) < t.cancel[0] {
			return orderAnswer{"accepted", "accepted", callbacks(evCancelAccepted)}
		}
		return orderAnswer{"in_progress", "in_progress", callbacks(evCancelAccepted, evDisconnected)}
	}
	if (action == "modify" || action == "esla") && o.NTDType == "" {
		reasons := modifyReasons
		if action == "esla" {
			reasons = eslaReasons
		}
		if now.Sub(o.clockFrom(o.CreatedAt)) < t.modify[0] {
			return orderAnswer{"in_progress", "accepted", callback("MODIFY_ACCEPTED", "accepted", reasons[0])}
		}
		return orderAnswer{"in_progress", "provisioning", callback("MODIFY_IN_PROGRESS", "in_progress", reasons[1])}
	}

	start, ok := s.stageStart(o)
	if !ok {
		// Emit APPOINTMENT_REQUIRED so the caller asks its customer to book.
		return orderAnswer{"in_progress", "appointment_required", cbApptRequired}
	}
	ends := s.stageEnds(o)
	elapsed := now.Sub(start)
	appt := o.needsAppt()
	switch {
	case elapsed < ends[0] && appt:
		return orderAnswer{"in_progress", "appointment_scheduled", cbApptBooked}
	case elapsed < ends[0]:
		return orderAnswer{"in_progress", "accepted", cbAccepted}
	case elapsed < ends[1] && appt:
		return orderAnswer{"in_progress", "technician_dispatched", cbSiteVisit}
	case elapsed < ends[1]:
		return orderAnswer{"in_progress", "provisioning", cbProvisioning}
	default:
		return orderAnswer{"in_progress", "activating", cbActivating}
	}
}

// needsAppointment inspects the LOC ID's last digit. Odd → appointment
// required; even → auto-provision. Locations with no trailing digit (or
// an empty string — e.g. lazy-created orders) default to requiring an
// appointment so the customer magic-link flow still exercises end-to-end.
func needsAppointment(locationID string) bool {
	for i := len(locationID) - 1; i >= 0; i-- {
		ch := locationID[i]
		if ch >= '0' && ch <= '9' {
			return (ch-'0')%2 == 1
		}
	}
	return true
}

// attachAppointment books an appointment onto an order. False: no such order
// (strict mode only).
func (s *state) attachAppointment(orderID int, appointmentID string) (fakeOrder, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.lookupOrder(orderID, "attach")
	if !ok {
		return fakeOrder{}, false
	}
	o.AppointmentID = appointmentID
	o.AppointmentAttachedAt = s.now()
	if appt, ok := s.appointments[appointmentID]; ok {
		appt.OrderID = orderID
	}
	s.markDirty()
	return *o, true
}

// completeService fills out a service row once its connect completes: the
// technology, POI, CSA and NTD from the location's qualification (sq.go),
// else the canned values; synthetic AVC, NTD and PRI ids from the service id;
// a C-tag unique on its LVC. Caller holds s.mu.
func (s *state) completeService(svc *leaptel.Service, o *fakeOrder) {
	sq := cannedSQ
	if o.SQ != nil {
		sq = *o.SQ
		if sq.PlanSpeed == "" {
			sq.PlanSpeed = cannedSQ.PlanSpeed
		}
	}
	svc.State = "active"
	svc.AccessTechnology = sq.Tech
	svc.AccessType = sq.AccessType
	svc.CopperPairID = sq.CopperPairID
	svc.AVCID = fmt.Sprintf("AVC9%011d", o.ServiceID)
	svc.NTDID = firstNonEmpty(o.NTDID, sq.NTDID, fmt.Sprintf("NTD9%011d", o.ServiceID))
	svc.PortID = firstNonEmpty(o.NTDPort, sq.NTDPort, "1")
	// nbn_pri / opt_pri are the product instance ids (the upstream's
	// persistent handle for the provisioned service on the access
	// network), not QoS labels.
	svc.NBNPri = fmt.Sprintf("PRI9%011d", o.ServiceID)
	svc.OptPri = ""
	svc.WholesalePlanID = 100
	svc.RetailPlanID = 200
	svc.PlanDescription = sq.Tech + " " + sq.PlanSpeed
	svc.PlanSpeed = sq.PlanSpeed
	svc.PlanMonthlyCost = "79.00"
	svc.PPPoEPassword = "fake-dev-password"
	svc.POI.POIIdentifier = sq.POIID
	svc.POI.POIName = sq.POIName
	svc.POI.POIState = sq.POIState
	svc.POI.CSAIdentifier = sq.CSAID
	svc.POI.CSAName = sq.CSAName
	svc.POI.CSAPremises = sq.CSAPremises
	lvc := firstNonEmpty(o.LVCID, defaultLVC)
	svc.Layer2Details.LVCID = lvc
	svc.Layer2Details.LVCName = "lvc-" + strings.ToLower(lvc)
	svc.Layer2Details.LVCDescription = "LVC " + lvc
	svc.Layer2Details.LVCCTag = s.cTagFor(lvc, o.ServiceID)
	svc.FinishDate = o.FinishDate
	svc.NbnESLA = eslaDisplayName(eslaStandard)
	if o.ESLA != "" {
		svc.NbnESLA = eslaDisplayName(o.ESLA)
	}
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
