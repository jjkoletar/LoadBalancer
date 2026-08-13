package lb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/fastly/compute-sdk-go/fsthttp"
)

// The Fastly host calls are unavailable off-Wasm, so these tests drive Router
// through its send and health seams. Everything below the seams — candidate
// assembly, the attempt loop, and the decision logs — is the real code.
//
// A group holds 1:n backends and the order within it is a weighted shuffle, so
// nothing here asserts a particular backend name or group size. Assertions are
// made against the group a backend belongs to, and against the backends the
// router actually reached. Group sizes are parameterised so that a change in
// how a group is filled cannot quietly pass by matching a hard-coded name.

// groupSizes exercises the sizes that behave differently in principle: a single
// backend (no shuffle, no within-group retry), a pair, and a wider pool.
var groupSizes = []int{1, 2, 5}

// recorder is a fsthttp.ResponseWriter that keeps what was written.
type recorder struct {
	header fsthttp.Header
	code   int
	body   bytes.Buffer
	closed bool
}

func newRecorder() *recorder {
	return &recorder{header: fsthttp.NewHeader()}
}

func (rec *recorder) Header() fsthttp.Header      { return rec.header }
func (rec *recorder) WriteHeader(code int)        { rec.code = code }
func (rec *recorder) Write(p []byte) (int, error) { return rec.body.Write(p) }
func (rec *recorder) Close() error                { rec.closed = true; return nil }
func (rec *recorder) SetManualFramingMode(bool)   {}
func (rec *recorder) Append(io.ReadCloser) error  { return errors.New("not supported") }

// backendResponse is what a fake backend does when it is sent a request:
// either a status, or an error standing in for an origin that never answered.
type backendResponse struct {
	status int
	err    error
}

var errNoAnswer = errors.New("connection timed out")

// origins is a fake backend set. Behaviour is configured per group label so it
// stays independent of how many backends a group holds; a per-backend override
// is available where a test needs one backend to differ from its group.
type origins struct {
	byGroup   map[string]backendResponse
	byBackend map[string]backendResponse
	// undefined backends are not defined on the service at all.
	undefined map[string]bool
	// unhealthy backends are failing their Fastly health check.
	unhealthy map[string]bool

	cfg  *Config
	seen []string // backends sent to, in order
	keys []string // cache key of each send, in the same order
}

func (o *origins) response(backend string) backendResponse {
	if br, ok := o.byBackend[backend]; ok {
		return br
	}
	if br, ok := o.byGroup[groupOf(o.cfg, backend)]; ok {
		return br
	}
	return backendResponse{status: 200}
}

func (o *origins) send(_ context.Context, req *fsthttp.Request, backend string) (*fsthttp.Response, error) {
	o.seen = append(o.seen, backend)
	o.keys = append(o.keys, req.CacheOptions.OverrideKey)

	br := o.response(backend)
	if br.err != nil {
		return nil, br.err
	}
	return &fsthttp.Response{
		Backend:    backend,
		StatusCode: br.status,
		Header:     fsthttp.NewHeader(),
		Body:       io.NopCloser(strings.NewReader("body from " + backend)),
	}, nil
}

func (o *origins) health(name string) (fsthttp.BackendHealth, error) {
	if o.undefined[name] {
		return fsthttp.BackendHealthUnknown, errors.New("backend not found")
	}
	if o.unhealthy[name] {
		return fsthttp.BackendHealthUnhealthy, nil
	}
	return fsthttp.BackendHealthHealthy, nil
}

// groupsSeen maps the backends reached onto their group labels.
func (o *origins) groupsSeen() []string {
	out := make([]string, 0, len(o.seen))
	for _, b := range o.seen {
		out = append(out, groupOf(o.cfg, b))
	}
	return out
}

func (o *origins) last() string {
	if len(o.seen) == 0 {
		return ""
	}
	return o.seen[len(o.seen)-1]
}

// groupOf reports which group label a backend belongs to, or "?" if it is in
// neither group.
func groupOf(cfg *Config, backend string) string {
	for _, g := range []Group{cfg.Primary, cfg.Secondary} {
		for _, b := range g.Backends {
			if b.Name == backend {
				return g.Label
			}
		}
	}
	return "?"
}

// backendNames returns the names of every backend in a group.
func backendNames(g Group) []string {
	out := make([]string, 0, len(g.Backends))
	for _, b := range g.Backends {
		out = append(out, b.Name)
	}
	return out
}

// testConfig builds a config with nA backends in group A and nB in group B,
// all of equal weight. MaxAttempts allows a full traversal unless a test
// lowers it.
func testConfig(nA, nB int) *Config {
	mk := func(label string, n int) Group {
		g := Group{Label: label}
		for i := 1; i <= n; i++ {
			g.Backends = append(g.Backends, Backend{Name: strings.ToLower(label) + strconv.Itoa(i), Weight: 1})
		}
		return g
	}
	return &Config{
		Primary:       mk("A", nA),
		Secondary:     mk("B", nB),
		RetryOnStatus: map[int]bool{500: true, 502: true, 503: true, 504: true},
		MaxAttempts:   nA + nB,
		MaxReplayBody: DefaultMaxReplayBody,
	}
}

func newOrigins(cfg *Config) *origins {
	return &origins{
		cfg:       cfg,
		byGroup:   map[string]backendResponse{},
		byBackend: map[string]backendResponse{},
		undefined: map[string]bool{},
		unhealthy: map[string]bool{},
	}
}

func testRequest() *fsthttp.Request {
	return &fsthttp.Request{
		Method:     "GET",
		URL:        &url.URL{Scheme: "https", Host: "example.test", Path: "/"},
		Header:     fsthttp.NewHeader(),
		RemoteAddr: "203.0.113.7:52000",
	}
}

// serve runs one request through the real Router and returns what the client
// saw plus the decision log.
func serve(t *testing.T, cfg *Config, o *origins) (*recorder, string) {
	t.Helper()
	var log bytes.Buffer
	rt := &Router{
		cfg: cfg,
		// Fixed seed so a failure is reproducible; the tests still make no
		// assumption about which order the seed happens to produce.
		rnd:    rand.New(rand.NewSource(1)),
		log:    &log,
		send:   o.send,
		health: o.health,
	}
	rec := newRecorder()
	rt.Serve(context.Background(), rec, testRequest())
	return rec, log.String()
}

func wantLogLine(t *testing.T, log, substr string) {
	t.Helper()
	if !strings.Contains(log, substr) {
		t.Errorf("log does not contain %q\nfull log:\n%s", substr, log)
	}
}

func notLogLine(t *testing.T, log, substr string) {
	t.Helper()
	if strings.Contains(log, substr) {
		t.Errorf("log unexpectedly contains %q\nfull log:\n%s", substr, log)
	}
}

// wantGroupSequence checks the groups reached, in order, so a test can state
// "every backend of A, then one of B" without naming any backend.
func wantGroupSequence(t *testing.T, o *origins, want ...string) {
	t.Helper()
	got := o.groupsSeen()
	if len(got) != len(want) {
		t.Fatalf("attempted groups = %v (backends %v), want %v", got, o.seen, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("attempted groups = %v (backends %v), want %v", got, o.seen, want)
		}
	}
}

func wantNoRepeats(t *testing.T, o *origins) {
	t.Helper()
	seen := map[string]bool{}
	for _, b := range o.seen {
		if seen[b] {
			t.Errorf("backend %s was tried more than once: %v", b, o.seen)
		}
		seen[b] = true
	}
}

// wantServedBy checks the debug headers describe the attempt that actually
// produced the response, whichever backend the shuffle picked.
func wantServedBy(t *testing.T, rec *recorder, cfg *Config, backend string, attempt int) {
	t.Helper()
	if got := rec.header.Get("X-LB-Backend"); got != backend {
		t.Errorf("X-LB-Backend = %q, want %q", got, backend)
	}
	if got, want := rec.header.Get("X-LB-Group"), groupOf(cfg, backend); got != want {
		t.Errorf("X-LB-Group = %q, want %q", got, want)
	}
	if got, want := rec.header.Get("X-LB-Attempt"), strconv.Itoa(attempt); got != want {
		t.Errorf("X-LB-Attempt = %q, want %q", got, want)
	}
}

// attemptLog is the prefix every per-attempt log line carries.
func attemptLog(cfg *Config, n int, backend, health string) string {
	return fmt.Sprintf("attempt %d group %s backend %s health %s:", n, groupOf(cfg, backend), backend, health)
}

// TestServeFirstBackendSucceeds is the happy path: whatever the group holds,
// a healthy first pick means exactly one attempt.
func TestServeFirstBackendSucceeds(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, n)
			cfg.DebugHeaders = true
			o := newOrigins(cfg)

			rec, log := serve(t, cfg, o)

			if rec.code != 200 {
				t.Errorf("status = %d, want 200", rec.code)
			}
			wantGroupSequence(t, o, "A")
			wantServedBy(t, rec, cfg, o.last(), 1)
			wantLogLine(t, log, attemptLog(cfg, 1, o.last(), "healthy")+" status 200")
			notLogLine(t, log, "exhausted")
		})
	}
}

// TestServeRetriesPastUnresponsiveOrigins is the reported symptom: group A
// never answers, so the request fails over to group B. The attempt number and
// backend reported must describe the attempt that actually served the request,
// not the first one tried — for a group of any size.
func TestServeRetriesPastUnresponsiveOrigins(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 1)
			cfg.DebugHeaders = true
			o := newOrigins(cfg)
			o.byGroup["A"] = backendResponse{err: errNoAnswer}

			rec, log := serve(t, cfg, o)

			if rec.code != 200 {
				t.Errorf("status = %d, want 200", rec.code)
			}
			// Every group A backend is tried, each exactly once, before B.
			want := make([]string, 0, n+1)
			for i := 0; i < n; i++ {
				want = append(want, "A")
			}
			wantGroupSequence(t, o, append(want, "B")...)
			wantNoRepeats(t, o)

			wantServedBy(t, rec, cfg, o.last(), n+1)
			wantLogLine(t, log, attemptLog(cfg, 1, o.seen[0], "healthy")+" send error: "+errNoAnswer.Error())
			wantLogLine(t, log, attemptLog(cfg, n+1, o.last(), "healthy")+" status 200")
		})
	}
}

// TestServeTriesEveryCandidateOnce checks the loop walks the whole candidate
// list — all of group A, then all of group B — without repeating a backend or
// skipping one, for any combination of group sizes.
func TestServeTriesEveryCandidateOnce(t *testing.T) {
	for _, nA := range groupSizes {
		for _, nB := range groupSizes {
			t.Run(fmt.Sprintf("A=%d,B=%d", nA, nB), func(t *testing.T) {
				cfg := testConfig(nA, nB)
				o := newOrigins(cfg)
				o.byGroup["A"] = backendResponse{err: errNoAnswer}
				o.byGroup["B"] = backendResponse{err: errNoAnswer}

				serve(t, cfg, o)

				if got, want := len(o.seen), nA+nB; got != want {
					t.Fatalf("attempts made = %d, want %d (tried %v)", got, want, o.seen)
				}
				wantNoRepeats(t, o)
				for i, g := range o.groupsSeen() {
					want := "A"
					if i >= nA {
						want = "B"
					}
					if g != want {
						t.Fatalf("attempt %d was group %s, want %s (tried %v)", i+1, g, want, o.seen)
					}
				}
			})
		}
	}
}

// TestServeExhaustedBySendErrors is the regression test for the exhaustion log
// reporting "last status 0" with no backend named. When nothing answers, the
// summary must name the last backend actually tried and report no status.
func TestServeExhaustedBySendErrors(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 1)
			o := newOrigins(cfg)
			o.byGroup["A"] = backendResponse{err: errNoAnswer}
			o.byGroup["B"] = backendResponse{err: errNoAnswer}

			rec, log := serve(t, cfg, o)

			if rec.code != fsthttp.StatusServiceUnavailable {
				t.Errorf("status = %d, want %d", rec.code, fsthttp.StatusServiceUnavailable)
			}
			total := n + 1
			wantLogLine(t, log, fmt.Sprintf("exhausted %d of %d attempt(s) (groups A, B), last was group B backend %s status 0", total, total, o.last()))
		})
	}
}

// TestServeExhaustedWithinPrimaryGroup guards the old "across both groups"
// claim: when MaxAttempts runs out inside group A, the log must not report a
// failover that never happened.
func TestServeExhaustedWithinPrimaryGroup(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 2)
			cfg.MaxAttempts = n // exactly group A, no budget for failover
			o := newOrigins(cfg)
			o.byGroup["A"] = backendResponse{err: errNoAnswer}

			_, log := serve(t, cfg, o)

			if got, want := len(o.seen), n; got != want {
				t.Fatalf("attempts made = %d, want %d (tried %v)", got, want, o.seen)
			}
			wantLogLine(t, log, fmt.Sprintf("exhausted %d of %d attempt(s) (group A only), last was group A backend %s status 0", n, n, o.last()))
			notLogLine(t, log, "group B")
		})
	}
}

// TestServeLastAttemptRetryableStatus covers the silent failure: the final
// candidate returns a retryable status, so it is served, but it must be logged
// as an exhausted retry rather than as an ordinary result.
func TestServeLastAttemptRetryableStatus(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 1)
			cfg.DebugHeaders = true
			o := newOrigins(cfg)
			o.byGroup["A"] = backendResponse{status: 503}
			o.byGroup["B"] = backendResponse{status: 503}

			rec, log := serve(t, cfg, o)

			if rec.code != 503 {
				t.Errorf("status = %d, want 503", rec.code)
			}
			total := n + 1
			if got := len(o.seen); got != total {
				t.Fatalf("attempts made = %d, want %d (tried %v)", got, total, o.seen)
			}
			wantServedBy(t, rec, cfg, o.last(), total)
			wantLogLine(t, log, attemptLog(cfg, 1, o.seen[0], "healthy")+" status 503, retrying")
			wantLogLine(t, log, attemptLog(cfg, total, o.last(), "healthy")+" status 503, no attempts left")
		})
	}
}

// TestServeRetryableStatusThenSendError checks the status reported for the
// final attempt is that attempt's own outcome, not one carried over from an
// earlier attempt that did answer.
func TestServeRetryableStatusThenSendError(t *testing.T) {
	cfg := testConfig(1, 1)
	o := newOrigins(cfg)
	o.byGroup["A"] = backendResponse{status: 503}
	o.byGroup["B"] = backendResponse{err: errNoAnswer}

	_, log := serve(t, cfg, o)

	wantLogLine(t, log, fmt.Sprintf("last was group B backend %s status 0", o.last()))
	notLogLine(t, log, "status 503\n")
}

// TestServeSkipsUnhealthyAndUndefinedBackends checks candidate assembly: an
// unhealthy backend is held back while a healthy one remains, and one that is
// not defined on the service is dropped entirely.
func TestServeSkipsUnhealthyAndUndefinedBackends(t *testing.T) {
	cfg := testConfig(3, 1)
	names := backendNames(cfg.Primary)
	sick, missing, ok := names[0], names[1], names[2]

	o := newOrigins(cfg)
	o.unhealthy[sick] = true
	o.undefined[missing] = true

	rec, log := serve(t, cfg, o)

	if rec.code != 200 {
		t.Errorf("status = %d, want 200", rec.code)
	}
	if len(o.seen) != 1 || o.seen[0] != ok {
		t.Errorf("backends tried = %v, want [%s]", o.seen, ok)
	}
	wantLogLine(t, log, fmt.Sprintf("group A backend %s is not defined on this service", missing))
}

// TestServeUnhealthyBackendsAreLastResort covers the fallback path: with
// nothing healthy anywhere, the unhealthy backends are used rather than failing
// blind, and the attempt log records that they were known unhealthy.
func TestServeUnhealthyBackendsAreLastResort(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("groupA=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 1)
			o := newOrigins(cfg)
			for _, g := range []Group{cfg.Primary, cfg.Secondary} {
				for _, name := range backendNames(g) {
					o.unhealthy[name] = true
				}
			}

			rec, log := serve(t, cfg, o)

			if rec.code != 200 {
				t.Errorf("status = %d, want 200", rec.code)
			}
			wantLogLine(t, log, "every backend in both groups is unhealthy, trying them anyway")
			wantLogLine(t, log, attemptLog(cfg, 1, o.last(), "unhealthy")+" status 200")
		})
	}
}

// TestServeNoBackendsAvailable covers every backend being undefined.
func TestServeNoBackendsAvailable(t *testing.T) {
	cfg := testConfig(2, 2)
	o := newOrigins(cfg)
	for _, g := range []Group{cfg.Primary, cfg.Secondary} {
		for _, name := range backendNames(g) {
			o.undefined[name] = true
		}
	}

	rec, log := serve(t, cfg, o)

	if rec.code != fsthttp.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.code, fsthttp.StatusServiceUnavailable)
	}
	if len(o.seen) != 0 {
		t.Errorf("backends tried = %v, want none", o.seen)
	}
	wantLogLine(t, log, "no backends available at all")
}

// TestServeAttemptsCappedByCandidates checks that a MaxAttempts larger than the
// candidate list never drives the loop past the end of it.
func TestServeAttemptsCappedByCandidates(t *testing.T) {
	for _, n := range groupSizes {
		t.Run(fmt.Sprintf("candidates=%d", n), func(t *testing.T) {
			cfg := testConfig(n, 0)
			cfg.MaxAttempts = n + 7
			o := newOrigins(cfg)
			o.byGroup["A"] = backendResponse{err: errNoAnswer}

			_, log := serve(t, cfg, o)

			if got := len(o.seen); got != n {
				t.Fatalf("attempts made = %d, want %d (tried %v)", got, n, o.seen)
			}
			wantLogLine(t, log, fmt.Sprintf("exhausted %d of %d attempt(s) (group A only)", n, n))
		})
	}
}

// TestServeDrainedBackendsGetNoTraffic checks a weight of 0 removes a backend
// from the rotation without removing it from the config.
func TestServeDrainedBackendsGetNoTraffic(t *testing.T) {
	cfg := testConfig(3, 0)
	drained := backendNames(cfg.Primary)[:2]
	for i := range cfg.Primary.Backends {
		for _, d := range drained {
			if cfg.Primary.Backends[i].Name == d {
				cfg.Primary.Backends[i].Weight = 0
			}
		}
	}
	o := newOrigins(cfg)
	o.byGroup["A"] = backendResponse{err: errNoAnswer}

	serve(t, cfg, o)

	if got := len(o.seen); got != 1 {
		t.Fatalf("attempts made = %d, want 1 (tried %v)", got, o.seen)
	}
	for _, d := range drained {
		if o.seen[0] == d {
			t.Errorf("drained backend %s received traffic", d)
		}
	}
}

// serveRequest is serve for a test that needs to shape the client request.
func serveRequest(t *testing.T, cfg *Config, o *origins, r *fsthttp.Request) {
	t.Helper()
	var log bytes.Buffer
	rt := &Router{cfg: cfg, rnd: rand.New(rand.NewSource(1)), log: &log, send: o.send, health: o.health}
	rt.Serve(context.Background(), newRecorder(), r)
}

// TestCacheKeyIsolatesBackends is the point of the override: one URL fetched
// from several backends must occupy a separate cache object per backend, so no
// origin can serve another's cached response.
func TestCacheKeyIsolatesBackends(t *testing.T) {
	cfg := testConfig(2, 1)
	o := newOrigins(cfg)
	o.byGroup["A"] = backendResponse{err: errNoAnswer}

	serveRequest(t, cfg, o, testRequest())

	if len(o.keys) != len(o.seen) {
		t.Fatalf("recorded %d cache keys for %d sends", len(o.keys), len(o.seen))
	}
	seen := map[string]string{}
	for i, key := range o.keys {
		// The host call rejects anything that is not exactly 32 bytes.
		if len(key) != 32 {
			t.Errorf("cache key for %s is %d bytes, want 32", o.seen[i], len(key))
		}
		if other, dup := seen[key]; dup {
			t.Errorf("backends %s and %s share a cache key", other, o.seen[i])
		}
		seen[key] = o.seen[i]
	}
}

// TestCacheKeyIsStable checks the key depends only on the request and the
// backend: the same request routed to the same backend must hit, not miss.
func TestCacheKeyIsStable(t *testing.T) {
	cfg := testConfig(1, 0)
	o := newOrigins(cfg)

	serveRequest(t, cfg, o, testRequest())
	serveRequest(t, cfg, o, testRequest())

	if o.keys[0] != o.keys[1] {
		t.Errorf("same request and backend produced different cache keys")
	}
}

// TestCacheKeyVariesByRequest checks the reconstructed default still separates
// the requests Fastly's own key would have separated.
func TestCacheKeyVariesByRequest(t *testing.T) {
	cfg := testConfig(1, 0)

	key := func(mutate func(*fsthttp.Request)) string {
		o := newOrigins(cfg)
		r := testRequest()
		mutate(r)
		serveRequest(t, cfg, o, r)
		return o.keys[0]
	}

	base := key(func(*fsthttp.Request) {})
	cases := map[string]func(*fsthttp.Request){
		"path":     func(r *fsthttp.Request) { r.URL.Path = "/other" },
		"query":    func(r *fsthttp.Request) { r.URL.RawQuery = "page=2" },
		"host":     func(r *fsthttp.Request) { r.Host = "other.test" },
		"URL host": func(r *fsthttp.Request) { r.URL.Host = "other.test" },
		"own key":  func(r *fsthttp.Request) { r.CacheOptions.OverrideKey = strings.Repeat("k", 32) },
	}
	for name, mutate := range cases {
		if got := key(mutate); got == base {
			t.Errorf("changing the %s did not change the cache key", name)
		}
	}
}

func TestGroupsTried(t *testing.T) {
	tests := []struct {
		name  string
		tried []candidate
		want  string
	}{
		{"none", nil, "no groups"},
		{"one group", []candidate{{Group: "A"}, {Group: "A"}}, "group A only"},
		{"both groups", []candidate{{Group: "A"}, {Group: "A"}, {Group: "B"}}, "groups A, B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := groupsTried(tt.tried); got != tt.want {
				t.Errorf("groupsTried() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestServeMaintenance checks the maintenance gate and its allowlist bypass.
func TestServeMaintenance(t *testing.T) {
	cfg := testConfig(2, 1)
	cfg.Maintenance = true
	cfg.MaintenanceMsg = "back soon"
	cfg.MaintenanceRetry = 120
	o := newOrigins(cfg)

	rec, _ := serve(t, cfg, o)

	if rec.code != fsthttp.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.code, fsthttp.StatusServiceUnavailable)
	}
	if got := rec.header.Get("Retry-After"); got != "120" {
		t.Errorf("Retry-After = %q, want %q", got, "120")
	}
	if !strings.Contains(rec.body.String(), "back soon") {
		t.Errorf("body = %q, want it to contain the maintenance message", rec.body.String())
	}
	if len(o.seen) != 0 {
		t.Errorf("backends tried = %v, want none during maintenance", o.seen)
	}

	// An allowlisted client bypasses the gate and reaches a backend.
	cfg.MaintenanceAllow = []string{"203.0.113.7"}
	rec, _ = serve(t, cfg, o)
	if rec.code != 200 {
		t.Errorf("allowlisted client status = %d, want 200", rec.code)
	}
}
