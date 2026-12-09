package leaptel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFakeControl(t *testing.T) {
	type call struct{ method, path, auth, body string }
	var got []call
	status := http.StatusNoContent
	reply := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, call{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)})
		if reply != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	c := NewFakeControl(srv.URL+"/", "t")
	ctx := context.Background()

	last := func(t *testing.T, method, path, body string) {
		t.Helper()
		if len(got) == 0 {
			t.Fatal("no call made")
		}
		g := got[len(got)-1]
		if g.method != method || g.path != path || g.auth != "Bearer t" {
			t.Fatalf("call = %s %s (auth %q), want %s %s (Bearer t)", g.method, g.path, g.auth, method, path)
		}
		if body != "" {
			var a, b any
			if err := json.Unmarshal([]byte(g.body), &a); err != nil {
				t.Fatalf("body %q: %v", g.body, err)
			}
			_ = json.Unmarshal([]byte(body), &b)
			ab, _ := json.Marshal(a)
			bb, _ := json.Marshal(b)
			if string(ab) != string(bb) {
				t.Fatalf("body = %s, want %s", ab, bb)
			}
		} else if g.body != "" {
			t.Fatalf("body = %q, want none", g.body)
		}
	}

	status, reply = http.StatusCreated, `{"outage_id":9100001}`
	id, err := c.CreateOutage(ctx, json.RawMessage(`{"outage_type":"ticketed outage"}`))
	if err != nil || id != 9100001 {
		t.Fatalf("CreateOutage = %d, %v", id, err)
	}
	last(t, "POST", "/_control/outages", `{"outage_type":"ticketed outage"}`)

	status, reply = http.StatusNoContent, ""
	if err := c.ReplaceOutage(ctx, 9100001, json.RawMessage(`{"outage_status":"published"}`)); err != nil {
		t.Fatal(err)
	}
	last(t, "PUT", "/_control/outages/9100001", `{"outage_status":"published"}`)
	if err := c.AttachOutage(ctx, 7000004, 9100001); err != nil {
		t.Fatal(err)
	}
	last(t, "POST", "/_control/services/7000004/outages/9100001", "")
	if err := c.DetachOutage(ctx, 7000004, 9100001); err != nil {
		t.Fatal(err)
	}
	last(t, "DELETE", "/_control/services/7000004/outages/9100001", "")
	if err := c.SetAssuranceScenario(ctx, 7000004, "ntd_power"); err != nil {
		t.Fatal(err)
	}
	last(t, "PUT", "/_control/services/7000004/assurance-scenario", `{"scenario":"ntd_power"}`)
	if err := c.Cease(ctx, 7000004); err != nil {
		t.Fatal(err)
	}
	last(t, "POST", "/_control/services/7000004/cease", "")
	if err := c.SetOrderOutcome(ctx, 7000009, OrderOutcome{Outcome: "delay", DelayMinutes: 30}); err != nil {
		t.Fatal(err)
	}
	last(t, "PUT", "/_control/orders/7000009/outcome", `{"outcome":"delay","reason":"","delay_minutes":30}`)

	for _, tc := range []struct {
		status int
		want   error
	}{{404, ErrFakeNotFound}, {409, ErrFakeConflict}, {422, ErrFakeInvalid}} {
		status, reply = tc.status, `{"error":"nope"}`
		err := c.Cease(ctx, 1)
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "nope") {
			t.Fatalf("HTTP %d: err = %v, want %v with the body's error", tc.status, err, tc.want)
		}
	}
	status, reply = http.StatusInternalServerError, `{"error":"disk full"}`
	err = c.Cease(ctx, 1)
	if err == nil || errors.Is(err, ErrFakeNotFound) || errors.Is(err, ErrFakeConflict) || errors.Is(err, ErrFakeInvalid) ||
		!strings.Contains(err.Error(), "disk full") {
		t.Fatalf("HTTP 500: err = %v, want a plain error carrying the body's error", err)
	}
}
