package main

// upstream is the one way out to the real API. Only three reads ever go
// through it, each wired by name to a fixed method and path (handler panics
// at startup on any other name), so no faked route can reach the upstream:
//
//	"products"  GET  /products
//	"sq"        POST /service-qualifications
//	"catalog"   GET  /service-assurance-tests
//
// With its own credentials it signs every call with them and ignores the
// caller's Authorization; without, it forwards the caller's (dev). Calls are
// capped by a token bucket (a request waits a bounded time for a token, then
// is answered 429) and a hard count per Sydney day, and repeats are absorbed
// by TTL caches: a cache hit costs nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// upstreamBaseURL is the real API the proxied reads go to.
const upstreamBaseURL = "https://api.wholesaler.leaptel.com.au/api/v1/wholesaler"

// defaultUpstreamWait is how long a request waits for a token before it's
// answered 429.
const defaultUpstreamWait = 20 * time.Second

// maxProxiedBody bounds what is read from a caller or the upstream.
const maxProxiedBody = 8 << 20

// The upstream allowlists one IPv4 address, so egress must not happen over
// IPv6: a host that prefers v6 gets a WAF 403 that looks exactly like a
// credential failure. Pinning the dialer to tcp4 is the whole fix.
var upstreamClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", addr)
		},
	},
}

type upstreamConfig struct {
	BaseURL string // upstreamBaseURL when empty; tests point at httptest
	// Username and Password sign every call; both empty forwards the
	// caller's Authorization (dev).
	Username, Password string
	// PerMinute is the sustained call rate and Burst the bucket's size (0 and
	// 0: unlimited); PerDay caps calls per Sydney day (0: unlimited).
	PerMinute float64
	Burst     int
	PerDay    int
	// TTLs of the caches (0: off).
	SQTTL, ProductsTTL, CatalogTTL time.Duration
	// MaxWait is how long a request waits for a token (0: 20 s).
	MaxWait time.Duration
	Now     func() time.Time
	// OnSQ sees every qualification body the upstream answers (a cache hit
	// included) with the location it was for.
	OnSQ func(locationID string, body json.RawMessage)
	// Day and Today restore the day's count (a Sydney date and the calls
	// made on it), so a restart doesn't reset the cap; OnCount sees the count
	// after every call, to keep it.
	Day     string
	Today   int
	OnCount func(day string, today int)
	Client  *http.Client // upstreamClient when nil
}

// upstreamRoute is one allowlisted read.
type upstreamRoute struct {
	method, path string
	ttl          func(c *upstreamConfig) time.Duration
}

var upstreamRoutes = map[string]upstreamRoute{
	"products": {http.MethodGet, "/products", func(c *upstreamConfig) time.Duration { return c.ProductsTTL }},
	"sq":       {http.MethodPost, "/service-qualifications", func(c *upstreamConfig) time.Duration { return c.SQTTL }},
	"catalog":  {http.MethodGet, "/service-assurance-tests", func(c *upstreamConfig) time.Duration { return c.CatalogTTL }},
}

type upstream struct {
	cfg    upstreamConfig
	client *http.Client
	syd    *time.Location

	mu       sync.Mutex
	tokens   float64 // the bucket (may go negative: reserved ahead)
	last     time.Time
	day      string // the Sydney date today counts
	today    int
	cache    map[string]cachedResponse
	inflight map[string]chan struct{}
}

type cachedResponse struct {
	at     time.Time
	ttl    time.Duration // its route's TTL
	status int
	header http.Header
	body   []byte
}

func newUpstream(c upstreamConfig) *upstream {
	if c.BaseURL == "" {
		c.BaseURL = upstreamBaseURL
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MaxWait == 0 {
		c.MaxWait = defaultUpstreamWait
	}
	if c.PerMinute > 0 && c.Burst < 1 {
		c.Burst = 1
	}
	client := c.Client
	if client == nil {
		client = upstreamClient
	}
	syd, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		syd = time.FixedZone("AEST", 10*3600)
	}
	return &upstream{cfg: c, client: client, syd: syd, tokens: float64(c.Burst), day: c.Day, today: c.Today,
		cache: map[string]cachedResponse{}, inflight: map[string]chan struct{}{}}
}

// ownCredentials says whether calls are signed with the fake's own
// credentials.
func (u *upstream) ownCredentials() bool { return u.cfg.Username != "" || u.cfg.Password != "" }

// handler serves one allowlisted read. Any other route name panics: it's a
// wiring mistake, caught at startup.
func (u *upstream) handler(route string) http.HandlerFunc {
	rt, ok := upstreamRoutes[route]
	if !ok {
		panic("upstream: no such proxied route: " + route)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != rt.method {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		var body []byte
		if r.Body != nil {
			b, err := io.ReadAll(io.LimitReader(r.Body, maxProxiedBody))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading the request body failed"})
				return
			}
			body = b
		}
		loc, avc := "", ""
		key := ""
		switch route {
		case "sq":
			loc, avc = sqLocation(r.Header.Get("Content-Type"), body)
			if loc != "" {
				key = "sq|" + loc + "|" + avc
			}
		default:
			key = route + "|" + r.URL.RawQuery
		}
		ttl := rt.ttl(&u.cfg)
		if ttl <= 0 {
			key = ""
		}
		resp, err := u.fetch(r.Context(), rt, key, ttl, r, body)
		if err != nil {
			u.writeError(w, err)
			return
		}
		if route == "sq" && loc != "" && u.cfg.OnSQ != nil && resp.status < 500 {
			u.cfg.OnSQ(loc, resp.body)
		}
		for k, vs := range resp.header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.status)
		w.Write(resp.body)
	}
}

// fetch answers from the cache when key is fresh there, else makes the call
// (one at a time per key: a concurrent repeat waits for the first and reads
// its cached answer).
func (u *upstream) fetch(ctx context.Context, rt upstreamRoute, key string, ttl time.Duration, r *http.Request, body []byte) (cachedResponse, error) {
	if key == "" {
		return u.call(ctx, rt, r, body)
	}
	for {
		u.mu.Lock()
		if e, ok := u.cache[key]; ok && u.cfg.Now().Sub(e.at) < ttl {
			u.mu.Unlock()
			return e, nil
		}
		ch, busy := u.inflight[key]
		if !busy {
			ch = make(chan struct{})
			u.inflight[key] = ch
			u.mu.Unlock()
			break
		}
		u.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return cachedResponse{}, ctx.Err()
		}
	}
	defer func() {
		u.mu.Lock()
		ch := u.inflight[key]
		delete(u.inflight, key)
		u.mu.Unlock()
		close(ch)
	}()
	resp, err := u.call(ctx, rt, r, body)
	if err == nil && resp.status >= 200 && resp.status < 300 {
		u.mu.Lock()
		now := u.cfg.Now()
		// Drop expired entries, each by its own route's TTL.
		for k, e := range u.cache {
			if now.Sub(e.at) >= e.ttl {
				delete(u.cache, k)
			}
		}
		resp.at, resp.ttl = now, ttl
		u.cache[key] = resp
		u.mu.Unlock()
	}
	return resp, err
}

// budgetError is a 429: the bucket or the day's cap.
type budgetError struct {
	msg        string
	retryAfter int // seconds
}

func (e *budgetError) Error() string { return e.msg }

func (u *upstream) writeError(w http.ResponseWriter, err error) {
	if be, ok := err.(*budgetError); ok {
		w.Header().Set("Retry-After", strconv.Itoa(be.retryAfter))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": be.msg})
		return
	}
	slog.Error("upstream request failed", "err", err)
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream request failed: " + err.Error()})
}

// call spends one unit of the budget on a real call.
func (u *upstream) call(ctx context.Context, rt upstreamRoute, r *http.Request, body []byte) (cachedResponse, error) {
	if err := u.take(ctx); err != nil {
		return cachedResponse{}, err
	}
	target := u.cfg.BaseURL + rt.path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, rt.method, target, rd)
	if err != nil {
		return cachedResponse{}, err
	}
	for _, h := range []string{"Content-Type", "Accept"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if u.ownCredentials() {
		req.SetBasicAuth(u.cfg.Username, u.cfg.Password)
	} else if v := r.Header.Get("Authorization"); v != "" {
		req.Header.Set("Authorization", v)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return cachedResponse{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxProxiedBody))
	if err != nil {
		return cachedResponse{}, err
	}
	h := resp.Header.Clone()
	for _, k := range []string{"Set-Cookie", "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive"} {
		h.Del(k)
	}
	slog.Info("upstream call", "method", rt.method, "path", rt.path, "status", resp.StatusCode)
	return cachedResponse{status: resp.StatusCode, header: h, body: b}, nil
}

// take waits for a token (at most MaxWait) and counts the call against the
// day, or says why it can't go.
func (u *upstream) take(ctx context.Context) error {
	u.mu.Lock()
	now := u.cfg.Now()
	if err := u.dayFull(now); err != nil {
		u.mu.Unlock()
		return err
	}
	var wait time.Duration
	if u.cfg.PerMinute > 0 {
		u.refill(now)
		if u.tokens < 1 {
			wait = time.Duration((1 - u.tokens) / u.perSecond() * float64(time.Second))
			if wait > u.cfg.MaxWait {
				u.mu.Unlock()
				return &budgetError{"upstream budget: try again shortly", 60}
			}
		}
		u.tokens--
	}
	u.mu.Unlock()

	if wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			u.mu.Lock()
			u.tokens++
			u.mu.Unlock()
			return ctx.Err()
		}
	}

	u.mu.Lock()
	if err := u.dayFull(u.cfg.Now()); err != nil {
		u.mu.Unlock()
		return err
	}
	u.today++
	day, today := u.day, u.today
	u.mu.Unlock()
	if u.cfg.OnCount != nil {
		u.cfg.OnCount(day, today)
	}
	return nil
}

func (u *upstream) perSecond() float64 { return u.cfg.PerMinute / 60 }

// refill tops the bucket up for the time since the last look. Caller holds
// u.mu.
func (u *upstream) refill(now time.Time) {
	if u.last.IsZero() {
		u.last = now
		return
	}
	if el := now.Sub(u.last).Seconds(); el > 0 {
		u.tokens = math.Min(float64(u.cfg.Burst), u.tokens+el*u.perSecond())
		u.last = now
	}
}

// dayFull rolls the day counter over at Sydney midnight and answers the day's
// cap. Caller holds u.mu.
func (u *upstream) dayFull(now time.Time) error {
	local := now.In(u.syd)
	if d := local.Format(time.DateOnly); d != u.day {
		u.day, u.today = d, 0
	}
	if u.cfg.PerDay <= 0 || u.today < u.cfg.PerDay {
		return nil
	}
	midnight := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, u.syd)
	secs := int(math.Ceil(midnight.Sub(now).Seconds()))
	return &budgetError{fmt.Sprintf("upstream budget: the day's %d calls are spent", u.cfg.PerDay), max(secs, 1)}
}

// health is the bucket's tokens now (-1: unlimited), the calls made today
// and the day's cap (0: unlimited).
func (u *upstream) health() (tokens float64, today, perDay int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.cfg.Now()
	_ = u.dayFull(now)
	tokens = -1
	if u.cfg.PerMinute > 0 {
		u.refill(now)
		tokens = math.Max(u.tokens, 0)
	}
	return tokens, u.today, u.cfg.PerDay
}

// cachedSQ is the cached qualification body for a location (no AVC), while
// fresh.
func (u *upstream) cachedSQ(locationID string) (json.RawMessage, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := u.cache["sq|"+locationID+"|"]
	if !ok || u.cfg.SQTTL <= 0 || u.cfg.Now().Sub(e.at) >= u.cfg.SQTTL {
		return nil, false
	}
	return json.RawMessage(e.body), true
}

// sqLocation reads location_id (and avc_id) from a qualification request:
// multipart (what clients send), a urlencoded form, or JSON.
func sqLocation(contentType string, body []byte) (loc, avc string) {
	mt, params, _ := mime.ParseMediaType(contentType)
	switch {
	case mt == "multipart/form-data":
		form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(1 << 20)
		if err != nil {
			return "", ""
		}
		defer form.RemoveAll()
		first := func(k string) string {
			if v := form.Value[k]; len(v) > 0 {
				return v[0]
			}
			return ""
		}
		return strings.TrimSpace(first("location_id")), strings.TrimSpace(first("avc_id"))
	case mt == "application/x-www-form-urlencoded":
		v, err := url.ParseQuery(string(body))
		if err != nil {
			return "", ""
		}
		return strings.TrimSpace(v.Get("location_id")), strings.TrimSpace(v.Get("avc_id"))
	default:
		var j struct {
			LocationID string `json:"location_id"`
			AVCID      string `json:"avc_id"`
		}
		if json.Unmarshal(body, &j) != nil {
			return "", ""
		}
		return strings.TrimSpace(j.LocationID), strings.TrimSpace(j.AVCID)
	}
}
