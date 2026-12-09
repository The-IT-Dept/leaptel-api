package main

// Completed services take their technology, POI, CSA and NTD from the
// location's last qualification through the fake, so an order completes as
// the caller's qualification showed it. The summary is kept in the state file
// with no TTL (unlike the upstream call cache, which only saves calls), so
// an order placed days after its qualification, or after a restart, still
// completes the same way. A location never qualified through the fake gets
// the canned values.

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
)

// sqSummary is what a completion takes from a qualification.
type sqSummary struct {
	Tech         string    `json:"tech"`        // service_type: FTTP, FTTN, ...
	AccessType   string    `json:"access_type"` // NFAS, NCAS, ...
	POIID        string    `json:"poi_identifier"`
	POIName      string    `json:"poi_name"`
	POIState     string    `json:"poi_state"`
	CSAID        string    `json:"csa_identifier"`
	CSAName      string    `json:"csa_name"`
	CSAPremises  int       `json:"csa_premises"`
	NTDID        string    `json:"ntd_id,omitempty"`   // an NTD with a free port
	NTDPort      string    `json:"ntd_port,omitempty"` // that port
	CopperPairID string    `json:"copper_pair_id,omitempty"`
	PlanSpeed    string    `json:"plan_speed,omitempty"` // the location's max, down/up Mbps
	At           time.Time `json:"at"`
}

// sqNumber reads a number the qualification sends as a number, a string,
// "" or false.
type sqNumber int

func (n *sqNumber) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		*n = 0
		return nil
	}
	*n = sqNumber(f)
	return nil
}

// summarizeSQ digests a qualification body. False: it carries no nbn
// result.
func summarizeSQ(body []byte, now time.Time) (sqSummary, bool) {
	var env struct {
		Addresses struct {
			NBN []json.RawMessage `json:"nbn"`
		} `json:"addresses"`
	}
	if json.Unmarshal(body, &env) != nil || len(env.Addresses.NBN) == 0 {
		return sqSummary{}, false
	}
	var a struct {
		ServiceType string          `json:"service_type"`
		AccessType  string          `json:"access_type"`
		CSAID       string          `json:"csa_id"`
		MaxDown     sqNumber        `json:"max_download_speed"`
		MaxUp       sqNumber        `json:"max_upload_speed"`
		Ports       json.RawMessage `json:"NBNPortRecord"`
		Coppers     json.RawMessage `json:"CopperPairRecord"`
		POI         struct {
			ID          string   `json:"poi_identifier"`
			Name        string   `json:"poi_name"`
			State       string   `json:"poi_state"`
			CSAID       string   `json:"csa_identifier"`
			CSAName     string   `json:"csa_name"`
			CSAPremises sqNumber `json:"csa_premises"`
		} `json:"poi"`
	}
	if json.Unmarshal(env.Addresses.NBN[0], &a) != nil || a.ServiceType == "" {
		return sqSummary{}, false
	}
	sum := sqSummary{
		Tech:        a.ServiceType,
		AccessType:  a.AccessType,
		POIID:       a.POI.ID,
		POIName:     a.POI.Name,
		POIState:    a.POI.State,
		CSAID:       a.POI.CSAID,
		CSAName:     a.POI.CSAName,
		CSAPremises: int(a.POI.CSAPremises),
		At:          now.UTC(),
	}
	if sum.CSAID == "" {
		sum.CSAID = a.CSAID
	}
	if a.MaxDown > 0 && a.MaxUp > 0 {
		sum.PlanSpeed = fmt.Sprintf("%d/%d", a.MaxDown, a.MaxUp)
	}
	// Each record is an array when there is one and "" when not.
	var ports []struct {
		NTDID      string `json:"NTDID"`
		PortNumber json.RawMessage
		Available  sqNumber `json:"Available"`
	}
	if json.Unmarshal(a.Ports, &ports) == nil {
		for _, p := range ports {
			if p.NTDID != "" && p.Available == 1 {
				sum.NTDID = p.NTDID
				sum.NTDPort = strings.Trim(string(p.PortNumber), `"`)
				break
			}
		}
	}
	var coppers []struct {
		ID string `json:"CopperPairID"`
	}
	if json.Unmarshal(a.Coppers, &coppers) == nil && len(coppers) > 0 {
		sum.CopperPairID = coppers[0].ID
	}
	return sum, true
}

// recordSQ keeps a qualification's summary for the location (the upstream's
// OnSQ hook).
func (s *state) recordSQ(locationID string, body json.RawMessage) {
	if locationID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sum, ok := summarizeSQ(body, s.now())
	if !ok {
		return
	}
	if prev, had := s.sqByLOC[locationID]; had {
		prev.At = sum.At
		if prev == sum {
			return // nothing new worth a write
		}
	}
	s.sqByLOC[locationID] = sum
	s.markDirty()
}

// The canned values for a location never qualified through the fake.
var cannedSQ = sqSummary{
	Tech: "FTTP", POIID: "POI001", POIName: "Sydney CBD", POIState: "NSW",
	CSAID: "CSA001", CSAName: "Sydney CBD", CSAPremises: 5000, PlanSpeed: "100/40",
}

const defaultLVC = "LVC0001"

// cTagFor is the C-tag a new service on lvc gets: a hash of the LVC and
// service id into 2-4094, stepped up (wrapping) past any tag another live
// service on the LVC holds. Caller holds s.mu.
func (s *state) cTagFor(lvc string, serviceID int) string {
	const lo, hi = 2, 4094
	used := map[int]bool{}
	for _, svc := range s.services {
		if svc.ServiceID == serviceID || svc.Layer2Details.LVCID != lvc || svc.State == "cancelled" || svc.State == "ceased" {
			continue
		}
		if n, err := strconv.Atoi(svc.Layer2Details.LVCCTag); err == nil {
			used[n] = true
		}
	}
	h := fnv.New32a()
	h.Write([]byte(lvc + strconv.Itoa(serviceID)))
	tag := lo + int(h.Sum32()%(hi-lo+1))
	for i := 0; i <= hi-lo && used[tag]; i++ {
		tag++
		if tag > hi {
			tag = lo
		}
	}
	return strconv.Itoa(tag)
}
