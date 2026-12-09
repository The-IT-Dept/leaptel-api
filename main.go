// cmd/leaptel-api is a fake Leaptel API for local development.
//
// It serves the same endpoints as Leaptel's production API
// (/api/v1/wholesaler/*) so the prism backend can talk to it unchanged —
// just point LEAPTEL_BASE_URL at this server.
//
// Endpoints split into two groups:
//
//	PROXIED (the only calls that reach the real upstream; upstream.go):
//	  - GET  /products
//	  - POST /service-qualifications
//	  - GET  /service-assurance-tests, only with -proxy-catalog or for a
//	         technology without an embedded catalogue (catalog.go)
//	  Signed with the caller's own Basic Auth, or with -own-credentials the
//	  fake's own (FAKE_UPSTREAM_USERNAME/FAKE_UPSTREAM_PASSWORD, the
//	  caller's header ignored). Capped by -upstream-per-minute,
//	  -upstream-burst and -upstream-per-day (the rate and the day's cap are
//	  required with -own-credentials; the day's count is kept in the state
//	  file); repeats served from the
//	  -sq-cache-ttl, -products-cache-ttl and -catalog-cache-ttl caches.
//
//	FAKED (in-memory, no real provisioning):
//	  - POST   /customers, GET /customers, GET /customers/{id}/services
//	  - POST   /orders, GET /orders/{id}, PATCH /orders/{id}/appointment
//	           (a connect completes with the technology and POI of its
//	           location's last qualification through the fake; sq.go)
//	  - GET    /services/{id}, POST /services/{id}/modify (order_type plan or esla)
//	  - POST   /services/{id}/cancel (a cancel order, polled to closed)
//	  - GET    /appointments/time-slots, POST /appointments
//	  - POST   /services/{id}/assurance-tests
//	  - GET    /services/{id}/assurance-tests/{testId}
//	  - GET    /services/{id}/assurance-tests-history
//	  - GET    /outages, /outages/{id}, /services/{id}/outages (the
//	           scrubbed fixtures/outages unless -outage-fixtures=false, plus
//	           records added below, with the upstream's 10-a-minute limit;
//	           see outages.go)
//
//	DEV-ONLY (with -dev, the default):
//	  - POST   /services/{id}/cease, /services/{id}/set-esla
//	  - POST   /services/{id}/set-assurance-scenario (answer the service's
//	           tests red, down or refused; see fixtures.go)
//	  - POST   /outages, /services/{id}/outages (add a record, attach one
//	           to a service)
//
// With -control-addr a second listener serves the same controls, and order
// outcomes, behind a bearer token (control.go). Orders move on -timing fast
// (a connect in 5 minutes) or demo (25-40 minutes). -strict answers 404 for
// unknown order ids instead of creating stubs, and refuses to start without
// a readable state file; -id-base starts every id counter at a base.
//
// State is in memory, and saved to -state-file (at most once a second, only
// after a change; /health answers 503 while saves fail).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		slog.Error("fake leaptel api", "err", err)
		os.Exit(1)
	}
}

// The environment the credentials and the control token are read from.
const (
	envUpstreamUser = "FAKE_UPSTREAM_USERNAME"
	envUpstreamPass = "FAKE_UPSTREAM_PASSWORD"
	envControlToken = "FAKE_CONTROL_TOKEN"
)

// defaultOutageIDFloor keeps allocated outage ids clear of the upstream's.
const defaultOutageIDFloor = 9100000

// options is everything the flags set. devOptions are the defaults: today's
// dev behaviour.
type options struct {
	addr         string
	stateFile    string
	proxyCatalog bool
	strict       bool
	idBase       int
	timing       string
	upstream     upstreamConfig
	// outageIDFloor: allocated outage ids are above it.
	outageIDFloor int
	// dev registers the dev-only routes on the API listener;
	// outageFixtures serves the embedded outage records.
	dev            bool
	outageFixtures bool
	// controlAddr is the control listener's address ("": off) and
	// controlToken its bearer token.
	controlAddr  string
	controlToken string
	now          func() time.Time
}

func devOptions(stateFile string) options {
	return options{addr: ":9091", stateFile: stateFile, timing: timingFast, outageIDFloor: defaultOutageIDFloor,
		dev: true, outageFixtures: true, now: time.Now}
}

// parseOptions reads the flags in args (and the environment through getenv),
// refusing a combination that can't run.
func parseOptions(args []string, getenv func(string) string) (options, error) {
	o := devOptions("")
	fs := flag.NewFlagSet("leaptel-api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.addr, "addr", ":9091", "listen address (e.g. :9091 or 127.0.0.1:9091)")
	fs.StringVar(&o.stateFile, "state-file", "./leaptel-api.state.json", "path to persist fake state to (empty to disable)")
	fs.BoolVar(&o.proxyCatalog, "proxy-catalog", false, "ask the real upstream for the assurance test catalogue instead of serving the embedded one")
	fs.BoolVar(&o.strict, "strict", false, "answer 404 for unknown order ids instead of creating a stub")
	fs.IntVar(&o.idBase, "id-base", 0, "when > 0, every id counter starts here (the first id is id-base+1)")
	fs.StringVar(&o.timing, "timing", timingFast, "order lifecycle pace: fast (a connect in 5 minutes) or demo (25-40 minutes)")
	fs.IntVar(&o.outageIDFloor, "outage-id-floor", defaultOutageIDFloor, "allocated outage ids are above this and every id held")
	fs.BoolVar(&o.dev, "dev", true, "register the dev-only routes (cease, set-esla, set-assurance-scenario, POST outages) on the API listener")
	fs.BoolVar(&o.outageFixtures, "outage-fixtures", true, "serve the embedded outage records")
	fs.StringVar(&o.controlAddr, "control-addr", "", "control listener address (empty: off)")
	controlTokenEnv := fs.String("control-token-env", envControlToken, "environment variable holding the control listener's bearer token")
	ownCreds := fs.Bool("own-credentials", false, "sign proxied calls with "+envUpstreamUser+"/"+envUpstreamPass+" and ignore the caller's Authorization")
	fs.Float64Var(&o.upstream.PerMinute, "upstream-per-minute", 0, "sustained upstream calls a minute (0: unlimited)")
	fs.IntVar(&o.upstream.Burst, "upstream-burst", 0, "upstream calls allowed at once before the per-minute rate applies")
	fs.IntVar(&o.upstream.PerDay, "upstream-per-day", 0, "upstream calls per Australia/Sydney day (0: unlimited)")
	fs.DurationVar(&o.upstream.SQTTL, "sq-cache-ttl", 0, "cache qualifications by location for this long (0: off)")
	fs.DurationVar(&o.upstream.ProductsTTL, "products-cache-ttl", 0, "cache the products list for this long (0: off)")
	fs.DurationVar(&o.upstream.CatalogTTL, "catalog-cache-ttl", 0, "cache the assurance catalogue by query for this long (0: off)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(os.Stderr)
			fs.PrintDefaults()
		}
		return o, err
	}
	if o.idBase < 0 {
		return o, fmt.Errorf("-id-base must not be negative")
	}
	if o.timing != timingFast && o.timing != timingDemo {
		return o, fmt.Errorf("-timing must be %s or %s", timingFast, timingDemo)
	}
	if o.upstream.PerMinute < 0 || o.upstream.Burst < 0 || o.upstream.PerDay < 0 {
		return o, fmt.Errorf("upstream limits must not be negative")
	}
	if o.outageIDFloor < 0 {
		return o, fmt.Errorf("-outage-id-floor must not be negative")
	}
	if o.controlAddr != "" {
		o.controlToken = strings.TrimSpace(getenv(*controlTokenEnv))
		if o.controlToken == "" {
			return o, fmt.Errorf("-control-addr needs a token in %s", *controlTokenEnv)
		}
	}
	if *ownCreds {
		o.upstream.Username = strings.TrimSpace(getenv(envUpstreamUser))
		o.upstream.Password = strings.TrimSpace(getenv(envUpstreamPass))
		if o.upstream.Username == "" || o.upstream.Password == "" {
			return o, fmt.Errorf("-own-credentials needs %s and %s set", envUpstreamUser, envUpstreamPass)
		}
		// Calls signed with real credentials are always capped.
		if o.upstream.PerMinute <= 0 || o.upstream.PerDay <= 0 {
			return o, fmt.Errorf("-own-credentials needs -upstream-per-minute and -upstream-per-day above 0")
		}
	}
	// Strict mode never reuses an id, so its counters must persist.
	if o.strict && o.stateFile == "" {
		return o, fmt.Errorf("-strict needs -state-file")
	}
	return o, nil
}

// run starts the fake and serves until ctx ends. Every configuration error
// is returned before any listener binds.
func run(ctx context.Context, args []string, getenv func(string) string) error {
	o, err := parseOptions(args, getenv)
	if err != nil {
		return err
	}
	// In strict mode a state file that exists but can't be read is fatal:
	// starting fresh would hand out ids the caller already holds.
	if o.strict {
		if _, err := readStateFile(o.stateFile); err != nil {
			return err
		}
	}
	srv := newFakeServerWith(o)

	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		return err
	}
	handlers := map[net.Listener]http.Handler{ln: srv.publicRouter()}
	if o.controlAddr != "" {
		cln, err := net.Listen("tcp", o.controlAddr)
		if err != nil {
			ln.Close()
			return err
		}
		handlers[cln] = srv.controlRouter(o.controlToken)
		slog.Info("control listener", "addr", o.controlAddr)
	}
	saverCtx, stopSaver := context.WithCancel(context.Background())
	defer stopSaver()
	go srv.state.runSaver(saverCtx, time.Second)

	slog.Info("fake leaptel api listening",
		"addr", o.addr,
		"base_url", "http://"+displayHost(o.addr)+"/api/v1/wholesaler",
		"hint", "set LEAPTEL_BASE_URL to the base_url above")
	err = serve(ctx, handlers)
	stopSaver()
	srv.state.flush()
	return err
}

// serve runs one http.Server per listener until ctx ends (then shuts them all
// down) or one fails.
func serve(ctx context.Context, handlers map[net.Listener]http.Handler) error {
	errs := make(chan error, len(handlers))
	var servers []*http.Server
	for ln, h := range handlers {
		hs := &http.Server{
			Handler:      h,
			ReadTimeout:  15 * time.Second,
			WriteTimeout: 60 * time.Second,
			IdleTimeout:  60 * time.Second,
		}
		servers = append(servers, hs)
		go func() {
			if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	var err error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err = <-errs:
		slog.Error("server error", "err", err)
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		if e := hs.Shutdown(sctx); e != nil {
			slog.Error("shutdown error", "err", e)
		}
	}
	return err
}

// publicRouter is the aggregator API listener: /health and the API under
// /api/v1/wholesaler.
func (srv *fakeServer) publicRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(requestLogger)
	r.Get("/health", srv.health)
	r.Mount("/api/v1/wholesaler", srv.routes())
	return r
}

// health is 200 while state saves succeed and 503 after one failed (until a
// later one succeeds).
func (srv *fakeServer) health(w http.ResponseWriter, r *http.Request) {
	if err := srv.state.saveErr(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded", "service": "fake-leaptel", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "fake-leaptel"})
}

// routes is the fake's API, mounted at /api/v1/wholesaler.
func (srv *fakeServer) routes() chi.Router {
	r := chi.NewRouter()
	// The three proxied reads (upstream.go); the catalogue only on request
	// or for a technology without an embedded one. Nothing else is ever
	// proxied.
	r.Get("/products", srv.proxied("products"))
	r.Post("/service-qualifications", srv.proxied("sq"))
	r.Get("/service-assurance-tests", assuranceCatalog(srv.proxyCatalog, srv.proxied("catalog")))

	// Faked stateful endpoints — require any non-empty Authorization
	// header but don't validate it (the prism backend is the only
	// caller in dev).
	r.Post("/customers", requireAuth(srv.createCustomer))
	r.Get("/customers", requireAuth(srv.listCustomers))
	r.Get("/customers/{id}/services", requireAuth(srv.listCustomerServices))

	r.Post("/orders", requireAuth(srv.createOrder))
	r.Get("/orders/{id}", requireAuth(srv.getOrder))
	r.Patch("/orders/{id}/appointment", requireAuth(srv.attachAppointment))

	r.Get("/services/{id}", withLimitHeader(serviceReadsLimit, requireAuth(srv.getService)))
	r.Post("/services/{id}/modify", requireAuth(srv.modifyService))
	r.Post("/services/{id}/cancel", requireAuth(srv.cancelService))
	r.Post("/services/{id}/assurance-tests", requireAuth(srv.startAssuranceTest))
	r.Get("/services/{id}/assurance-tests/{testId}", requireAuth(srv.getAssuranceTest))
	r.Get("/services/{id}/assurance-tests-history", requireAuth(srv.listAssuranceHistory))

	r.Get("/appointments/time-slots", requireAuth(srv.listTimeslots))
	r.Post("/appointments", requireAuth(srv.createAppointment))

	// Outage reads share the upstream's limit (outages.go).
	lim := newOutageLimiter(time.Now)
	r.Get("/outages", requireAuth(lim.limit(srv.listOutages)))
	r.Get("/outages/{id}", requireAuth(lim.limit(srv.getOutage)))
	r.Get("/services/{id}/outages", requireAuth(lim.limit(srv.listServiceOutages)))

	// Dev-only routes, not the upstream's (-dev; the control listener does
	// the same behind a token).
	if srv.opts.dev {
		r.Post("/services/{id}/cease", requireAuth(srv.ceaseService))                          // simulate carrier churn
		r.Post("/services/{id}/set-esla", requireAuth(srv.setServiceESLA))                     // simulate a portal eSLA change
		r.Post("/services/{id}/set-assurance-scenario", requireAuth(srv.setAssuranceScenario)) // red, down or refused tests
		r.Post("/outages", requireAuth(srv.putOutage))                                         // add or replace a record
		r.Post("/services/{id}/outages", requireAuth(srv.attachOutage))                        // simulate the upstream's match
	}
	return r
}

// requestLogger emits one slog line per request with method, path, status,
// duration. Cheap structured logging — no need for the prism middleware.
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		slog.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"duration_ms", time.Since(start).Milliseconds())
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// displayHost turns a listen address into something pasteable into a browser
// or LEAPTEL_BASE_URL. A bare ":9091" needs a host prepended; "127.0.0.1:9091"
// is already usable as-is.
func displayHost(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "localhost" + addr
	}
	return addr
}
