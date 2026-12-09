package main

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// upstreamDouble is a stand-in for the real API: it counts calls by path and
// records the Authorization each carried. A location starting "LOC5" answers
// 500.
type upstreamDouble struct {
	mu    sync.Mutex
	calls map[string]int
	auth  []string
	sq    []byte // the qualification body it answers (a minimal one when nil)
}

func newUpstreamDouble(t *testing.T) (*upstreamDouble, string) {
	d := &upstreamDouble{calls: map[string]int{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.calls[r.Method+" "+r.URL.Path]++
		d.auth = append(d.auth, r.Header.Get("Authorization"))
		sq := d.sq
		d.mu.Unlock()
		w.Header().Set("Set-Cookie", "session=x")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/service-qualifications":
			loc, _ := sqLocation(r.Header.Get("Content-Type"), mustRead(r))
			if strings.HasPrefix(loc, "LOC5") {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"message":"server error"}`))
				return
			}
			if sq == nil {
				sq = []byte(`{"addresses":{"nbn":[{"location_id":"` + loc + `","service_type":"FTTP"}]}}`)
			}
			w.Write(sq)
		case "/products":
			w.Write([]byte(`[]`))
		case "/service-assurance-tests":
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(ts.Close)
	return d, ts.URL
}

func mustRead(r *http.Request) []byte {
	b, _ := io.ReadAll(r.Body)
	return b
}

func (d *upstreamDouble) total() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		n += c
	}
	return n
}

func (d *upstreamDouble) count(key string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[key]
}

// sqRequest is a qualification request as the client sends it (multipart).
func sqRequest(loc string) *http.Request {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("location_id", loc)
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/wholesaler/service-qualifications", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.SetBasicAuth("caller", "secret")
	return r
}

func serveOnce(h http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// TestUpstreamAllowlist: the three proxied reads reach the upstream; a faked
// route never does, with the fake's own credentials or without.
func TestUpstreamAllowlist(t *testing.T) {
	for _, own := range []bool{false, true} {
		d, url := newUpstreamDouble(t)
		o := devOptions("")
		o.upstream.BaseURL = url
		if own {
			o.upstream.Username, o.upstream.Password = "fakeuser", "fakepass"
		}
		_, c, base := fakeAPIWith(t, o)
		if _, err := c.ServiceQualification("LOC000000000002"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Products("nbn"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.ListAssuranceTests("nbn", "FTTN"); err != nil { // no embedded FTTN catalogue
			t.Fatal(err)
		}
		for _, k := range []string{"POST /service-qualifications", "GET /products", "GET /service-assurance-tests"} {
			if d.count(k) != 1 {
				t.Fatalf("own=%v: %s reached the upstream %d times", own, k, d.count(k))
			}
		}
		before := d.total()
		connect(t, c, "LOC000000000002")
		post(t, base+"/customers", map[string]string{"first_name": "A"})
		get(t, base+"/outages")
		if d.total() != before {
			t.Fatalf("own=%v: a faked route reached the upstream: %v", own, d.calls)
		}
	}
}

// TestOwnCredentialsIgnoreCaller: with its own credentials the fake signs
// the call with them, whatever the caller sent; the upstream's cookies
// aren't passed back.
func TestOwnCredentialsIgnoreCaller(t *testing.T) {
	d, url := newUpstreamDouble(t)
	up := newUpstream(upstreamConfig{BaseURL: url, Username: "fakeuser", Password: "fakepass"})
	r := sqRequest("LOC000000000002")
	r.Header.Set("Authorization", "Basic Zm9vOmJhcg==")
	w := serveOnce(up.handler("sq"), r)
	if w.Code != http.StatusOK {
		t.Fatalf("sq: %d %s", w.Code, w.Body)
	}
	want := "Basic " + "ZmFrZXVzZXI6ZmFrZXBhc3M=" // fakeuser:fakepass
	if len(d.auth) != 1 || d.auth[0] != want {
		t.Fatalf("the upstream saw %v, want %s", d.auth, want)
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("Set-Cookie passed through")
	}

	// Without its own credentials, the caller's go through (dev).
	dev := newUpstream(upstreamConfig{BaseURL: url})
	serveOnce(dev.handler("sq"), sqRequest("LOC000000000004"))
	if got := d.auth[len(d.auth)-1]; got != "Basic Y2FsbGVyOnNlY3JldA==" { // caller:secret
		t.Fatalf("dev forwarded %q", got)
	}

	// Any other route name is a wiring mistake.
	defer func() {
		if recover() == nil {
			t.Fatal("handler(\"orders\") didn't panic")
		}
	}()
	up.handler("orders")
}

// TestOwnCredentialsRequired: -own-credentials without both variables set
// fails before anything listens.
func TestOwnCredentialsRequired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // a run that got past its checks would bind and return at once
	args := []string{"-own-credentials", "-addr", "127.0.0.1:0", "-state-file", "", "-upstream-per-minute", "1", "-upstream-per-day", "300"}
	for _, env := range []map[string]string{
		{},
		{envUpstreamUser: "u"},
		{envUpstreamPass: "p"},
		{envUpstreamUser: " ", envUpstreamPass: "p"},
	} {
		err := run(ctx, args, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), envUpstreamUser) {
			t.Fatalf("env %v: %v", env, err)
		}
	}
	env := map[string]string{envUpstreamUser: "u", envUpstreamPass: "p"}
	if err := run(ctx, args, func(k string) string { return env[k] }); err != nil {
		t.Fatalf("with both set: %v", err)
	}

	// Real credentials are never used uncapped.
	for _, caps := range [][]string{
		{},
		{"-upstream-per-minute", "1"},
		{"-upstream-per-day", "300"},
		{"-upstream-per-minute", "0", "-upstream-per-day", "300"},
	} {
		a := append([]string{"-own-credentials", "-addr", "127.0.0.1:0", "-state-file", ""}, caps...)
		err := run(ctx, a, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), "-upstream-per-day") {
			t.Fatalf("caps %v: %v", caps, err)
		}
	}
}

// TestUpstreamDayCapSurvivesRestart: the day's count is in the state file, so
// a restart doesn't hand out a fresh day's budget.
func TestUpstreamDayCapSurvivesRestart(t *testing.T) {
	d, url := newUpstreamDouble(t)
	clock := newTestClock()
	o := devOptions(filepath.Join(t.TempDir(), "state.json"))
	o.now = clock.Now
	o.upstream = upstreamConfig{BaseURL: url, PerDay: 2}
	srv, _, base := fakeAPIWith(t, o)
	for i := 0; i < 2; i++ {
		if st, _, b := get(t, base+"/products?carrier=nbn"); st != http.StatusOK {
			t.Fatalf("call %d: %d %s", i+1, st, b)
		}
	}
	srv.state.flush()

	again, _, base2 := fakeAPIWith(t, o)
	if st, _, b := get(t, base2+"/products?carrier=nbn"); st != http.StatusTooManyRequests {
		t.Fatalf("a restart reset the day's cap: %d %s", st, b)
	}
	if _, today, _ := again.up.health(); today != 2 || d.count("GET /products") != 2 {
		t.Fatalf("after a restart: today %d, upstream calls %d", today, d.count("GET /products"))
	}
	clock.Add(24 * time.Hour) // another Sydney day
	if st, _, b := get(t, base2+"/products?carrier=nbn"); st != http.StatusOK {
		t.Fatalf("the next day: %d %s", st, b)
	}
}

// TestUpstreamCap: the bucket lets the burst through, then answers 429 with
// Retry-After when no token comes within the wait; the day's cap answers 429
// until Sydney midnight.
func TestUpstreamCap(t *testing.T) {
	d, url := newUpstreamDouble(t)
	clock := newTestClock()
	up := newUpstream(upstreamConfig{BaseURL: url, PerMinute: 1, Burst: 3, MaxWait: time.Nanosecond, Now: clock.Now})
	h := up.handler("products")
	req := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/products?carrier=nbn", nil)
		return serveOnce(h, r)
	}
	for i := 0; i < 3; i++ {
		if w := req(); w.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i+1, w.Code)
		}
	}
	w := req()
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("the 4th: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if tokens, today, _ := up.health(); tokens != 0 || today != 3 {
		t.Fatalf("health: %v tokens, %d today", tokens, today)
	}
	clock.Add(61 * time.Second)
	if w := req(); w.Code != http.StatusOK {
		t.Fatalf("a minute on: %d", w.Code)
	}
	if d.count("GET /products") != 4 {
		t.Fatalf("upstream calls: %d", d.count("GET /products"))
	}

	// The day's cap: 5 a Sydney day. 10:00 Sydney is 23:00 UTC the day before.
	clock2 := &testClock{t: time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC)}
	day := newUpstream(upstreamConfig{BaseURL: url, PerDay: 5, Now: clock2.Now})
	dh := day.handler("products")
	for i := 0; i < 5; i++ {
		if w := serveOnce(dh, httptest.NewRequest(http.MethodGet, "/products", nil)); w.Code != http.StatusOK {
			t.Fatalf("day call %d: %d", i+1, w.Code)
		}
	}
	w = serveOnce(dh, httptest.NewRequest(http.MethodGet, "/products", nil))
	ra, _ := strconv.Atoi(w.Header().Get("Retry-After"))
	if w.Code != http.StatusTooManyRequests || ra != 14*3600 {
		t.Fatalf("the 6th: %d Retry-After %d (want %d)", w.Code, ra, 14*3600)
	}
	clock2.Add(14*time.Hour + time.Second) // past Sydney midnight
	if w := serveOnce(dh, httptest.NewRequest(http.MethodGet, "/products", nil)); w.Code != http.StatusOK {
		t.Fatalf("after midnight: %d", w.Code)
	}
}

// TestSQCacheByLOC: a location's qualification is called for once per TTL;
// a failed one isn't cached.
func TestSQCacheByLOC(t *testing.T) {
	d, url := newUpstreamDouble(t)
	clock := newTestClock()
	up := newUpstream(upstreamConfig{BaseURL: url, SQTTL: 24 * time.Hour, Now: clock.Now})
	h := up.handler("sq")
	const k = "POST /service-qualifications"
	serveOnce(h, sqRequest("LOC000000000001"))
	clock.Add(time.Hour)
	w := serveOnce(h, sqRequest("LOC000000000001"))
	if d.count(k) != 1 || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "LOC000000000001") {
		t.Fatalf("two within an hour: %d calls, %d %s", d.count(k), w.Code, w.Body)
	}
	if body, ok := up.cachedSQ("LOC000000000001"); !ok || !bytes.Contains(body, []byte("FTTP")) {
		t.Fatalf("cachedSQ: %s %v", body, ok)
	}
	serveOnce(h, sqRequest("LOC000000000003"))
	if d.count(k) != 2 {
		t.Fatalf("another location: %d calls", d.count(k))
	}
	clock.Add(24 * time.Hour)
	serveOnce(h, sqRequest("LOC000000000001"))
	if d.count(k) != 3 {
		t.Fatalf("after the TTL: %d calls", d.count(k))
	}
	for i := 0; i < 2; i++ {
		if w := serveOnce(h, sqRequest("LOC500000000001")); w.Code != http.StatusInternalServerError {
			t.Fatalf("the failing one: %d", w.Code)
		}
	}
	if d.count(k) != 5 {
		t.Fatalf("a 500 was cached: %d calls", d.count(k))
	}
}

// TestProductsCache: the products list is cached by its query.
func TestProductsCache(t *testing.T) {
	d, url := newUpstreamDouble(t)
	clock := newTestClock()
	o := devOptions("")
	o.now = clock.Now
	o.upstream = upstreamConfig{BaseURL: url, ProductsTTL: 6 * time.Hour}
	_, c, _ := fakeAPIWith(t, o)
	for i := 0; i < 3; i++ {
		if _, err := c.Products("nbn"); err != nil {
			t.Fatal(err)
		}
	}
	if n := d.count("GET /products"); n != 1 {
		t.Fatalf("three reads: %d calls", n)
	}
	if _, err := c.Products("opticomm"); err != nil {
		t.Fatal(err)
	}
	clock.Add(6 * time.Hour)
	if _, err := c.Products("nbn"); err != nil {
		t.Fatal(err)
	}
	if n := d.count("GET /products"); n != 3 {
		t.Fatalf("another query, then past the TTL: %d calls", n)
	}
}

// TestStrictStateGuards: strict mode refuses to run without a state file, or
// with one it can't read, rather than start fresh and reuse ids.
func TestStrictStateGuards(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	env := func(string) string { return "" }
	if err := run(ctx, []string{"-strict", "-addr", "127.0.0.1:0", "-state-file", ""}, env); err == nil || !strings.Contains(err.Error(), "-state-file") {
		t.Fatalf("strict without a state file: %v", err)
	}
	dir := t.TempDir()
	missing := filepath.Join(dir, "new.json")
	if err := run(ctx, []string{"-strict", "-addr", "127.0.0.1:0", "-state-file", missing}, env); err != nil {
		t.Fatalf("strict with no file yet: %v", err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"-strict", "-addr", "127.0.0.1:0", "-state-file", bad}, env); err == nil || !strings.Contains(err.Error(), "parsing state file") {
		t.Fatalf("strict with a corrupt file: %v", err)
	}
	if b, _ := os.ReadFile(bad); string(b) != "{not json" {
		t.Fatalf("the corrupt file was overwritten: %q", b)
	}
	// Dev still starts fresh over it.
	if err := run(ctx, []string{"-addr", "127.0.0.1:0", "-state-file", bad}, env); err != nil {
		t.Fatalf("dev with a corrupt file: %v", err)
	}
}

// TestCacheEvictionPerRoute: a short-TTL route's insert doesn't evict a
// longer-TTL route's entry that is still fresh.
func TestCacheEvictionPerRoute(t *testing.T) {
	d, url := newUpstreamDouble(t)
	clock := newTestClock()
	up := newUpstream(upstreamConfig{BaseURL: url, SQTTL: 24 * time.Hour, ProductsTTL: 6 * time.Hour, Now: clock.Now})
	serveOnce(up.handler("sq"), sqRequest("LOC000000000001"))
	clock.Add(13 * time.Hour)
	serveOnce(up.handler("products"), httptest.NewRequest(http.MethodGet, "/products", nil))
	clock.Add(time.Hour)
	serveOnce(up.handler("sq"), sqRequest("LOC000000000001"))
	if n := d.count("POST /service-qualifications"); n != 1 {
		t.Fatalf("a products insert evicted a fresh qualification: %d calls", n)
	}
}
