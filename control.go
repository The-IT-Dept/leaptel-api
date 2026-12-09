package main

// The control listener (-control-addr): a second http.Server, every route
// behind Authorization: Bearer <token> (the token read from the variable
// -control-token-env names). It lets a test harness or demo driver shape
// what the API answers. None of these routes exist on the API listener.
//
//	POST   /_control/outages                         a record without outage_id: 201 {"outage_id":N}
//	PUT    /_control/outages/{id}                    replace a stored record: 204 / 404
//	POST   /_control/services/{svc}/outages/{id}     attach: 204 / 404
//	DELETE /_control/services/{svc}/outages/{id}     detach: 204 / 404
//	PUT    /_control/services/{svc}/assurance-scenario  {"scenario":"..."}: 204 / 404 / 422
//	POST   /_control/services/{svc}/cease            204 / 404
//	PUT    /_control/orders/{id}/outcome             {"outcome","reason","delay_minutes"}: 204 / 404 / 409 / 422
//	GET    /_control/health                          {"ok":true,"upstream":{"tokens":f,"today":n,"per_day":n}}
//
// Errors are {"error":"..."}.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

type controlOutcome struct {
	Outcome      string `json:"outcome"`       // complete | appointment_required | reject | delay
	Reason       string `json:"reason"`        // reject/delay text
	DelayMinutes int    `json:"delay_minutes"` // delay only, 1-10080
}

type controlScenario struct {
	Scenario string `json:"scenario"`
}

type controlOutageID struct {
	OutageID int `json:"outage_id"`
}

type controlHealth struct {
	OK       bool `json:"ok"`
	Upstream struct {
		Tokens float64 `json:"tokens"` // -1: unlimited
		Today  int     `json:"today"`
		PerDay int     `json:"per_day"` // 0: unlimited
	} `json:"upstream"`
}

// controlRouter is the control listener's handler.
func (srv *fakeServer) controlRouter(token string) http.Handler {
	r := chi.NewRouter()
	r.Use(requestLogger)
	r.Use(bearer(token))
	r.Route("/_control", func(r chi.Router) {
		r.Post("/outages", srv.ctlCreateOutage)
		r.Put("/outages/{id}", srv.ctlReplaceOutage)
		r.Post("/services/{svc}/outages/{id}", srv.ctlLinkOutage(true))
		r.Delete("/services/{svc}/outages/{id}", srv.ctlLinkOutage(false))
		r.Put("/services/{svc}/assurance-scenario", srv.ctlScenario)
		r.Post("/services/{svc}/cease", srv.ctlCease)
		r.Put("/orders/{id}/outcome", srv.ctlOutcome)
		r.Get("/health", srv.ctlHealth)
	})
	return r
}

// bearer refuses any request without the token (compared in constant time).
func bearer(token string) func(http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := []byte(r.Header.Get("Authorization"))
			if token == "" || subtle.ConstantTimeCompare(got, want) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func ctlError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// pathInt reads a positive integer URL parameter.
func pathInt(r *http.Request, name string) (int, bool) {
	n, err := strconv.Atoi(chi.URLParam(r, name))
	return n, err == nil && n > 0
}

// decodeBody decodes a JSON body (at most 1 MiB) into v.
func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.UseNumber()
	return dec.Decode(v)
}

// POST /_control/outages
func (srv *fakeServer) ctlCreateOutage(w http.ResponseWriter, r *http.Request) {
	var rec map[string]any
	if err := decodeBody(r, &rec); err != nil || rec == nil {
		ctlError(w, http.StatusBadRequest, "want a JSON object (an outage record without outage_id)")
		return
	}
	id, err := srv.state.createOutage(rec)
	if err != nil {
		ctlError(w, http.StatusUnprocessableEntity, "invalid outage record: "+err.Error())
		return
	}
	slog.Info("control: outage created", "outage_id", id)
	writeJSON(w, http.StatusCreated, controlOutageID{OutageID: id})
}

// PUT /_control/outages/{id}
func (srv *fakeServer) ctlReplaceOutage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		ctlError(w, http.StatusNotFound, "outage not found")
		return
	}
	var rec map[string]any
	if err := decodeBody(r, &rec); err != nil || rec == nil {
		ctlError(w, http.StatusBadRequest, "want a JSON object (an outage record)")
		return
	}
	found, err := srv.state.replaceOutage(id, rec)
	switch {
	case !found:
		ctlError(w, http.StatusNotFound, "outage not found")
	case err != nil:
		ctlError(w, http.StatusUnprocessableEntity, "invalid outage record: "+err.Error())
	default:
		slog.Info("control: outage replaced", "outage_id", id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// POST and DELETE /_control/services/{svc}/outages/{id}
func (srv *fakeServer) ctlLinkOutage(attach bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc, ok1 := pathInt(r, "svc")
		id, ok2 := pathInt(r, "id")
		if !ok1 || !srv.state.hasService(svc) {
			ctlError(w, http.StatusNotFound, "service not found")
			return
		}
		if _, ok := srv.state.outage(id); !ok2 || !ok {
			ctlError(w, http.StatusNotFound, "outage not found")
			return
		}
		if attach {
			srv.state.attachOutage(svc, id)
		} else {
			srv.state.detachOutage(svc, id)
		}
		slog.Info("control: outage link", "service_id", svc, "outage_id", id, "attached", attach)
		w.WriteHeader(http.StatusNoContent)
	}
}

// PUT /_control/services/{svc}/assurance-scenario
func (srv *fakeServer) ctlScenario(w http.ResponseWriter, r *http.Request) {
	svc, ok := pathInt(r, "svc")
	if !ok || !srv.state.hasService(svc) {
		ctlError(w, http.StatusNotFound, "service not found")
		return
	}
	var body controlScenario
	if err := decodeBody(r, &body); err != nil || !knownScenario(body.Scenario) {
		ctlError(w, http.StatusUnprocessableEntity, "scenario must be one of "+strings.Join(scenarioNames, ", "))
		return
	}
	srv.state.setScenario(svc, body.Scenario)
	slog.Info("control: assurance scenario", "service_id", svc, "scenario", body.Scenario)
	w.WriteHeader(http.StatusNoContent)
}

// POST /_control/services/{svc}/cease
func (srv *fakeServer) ctlCease(w http.ResponseWriter, r *http.Request) {
	svc, ok := pathInt(r, "svc")
	if !ok || !srv.state.ceaseService(svc) {
		ctlError(w, http.StatusNotFound, "service not found")
		return
	}
	slog.Info("control: service ceased", "service_id", svc)
	w.WriteHeader(http.StatusNoContent)
}

// PUT /_control/orders/{id}/outcome
func (srv *fakeServer) ctlOutcome(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		ctlError(w, http.StatusNotFound, "order not found")
		return
	}
	var body controlOutcome
	if err := decodeBody(r, &body); err != nil {
		ctlError(w, http.StatusUnprocessableEntity, errOutcomeInvalid.Error())
		return
	}
	found, err := srv.state.setOutcome(id, body.Outcome, strings.TrimSpace(body.Reason), body.DelayMinutes)
	switch {
	case !found:
		ctlError(w, http.StatusNotFound, "order not found")
	case errors.Is(err, errOutcomeFinished):
		ctlError(w, http.StatusConflict, err.Error())
	case err != nil:
		ctlError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		slog.Info("control: order outcome", "order_id", id, "outcome", body.Outcome, "delay_minutes", body.DelayMinutes)
		w.WriteHeader(http.StatusNoContent)
	}
}

// GET /_control/health
func (srv *fakeServer) ctlHealth(w http.ResponseWriter, r *http.Request) {
	var h controlHealth
	h.OK = srv.state.saveErr() == nil
	h.Upstream.Tokens, h.Upstream.Today, h.Upstream.PerDay = srv.up.health()
	writeJSON(w, http.StatusOK, h)
}
