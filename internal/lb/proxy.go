package lb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/fastly/compute-sdk-go/fsthttp"
	"github.com/fastly/compute-sdk-go/rtlog"
)

// Router applies one Config to incoming requests.
type Router struct {
	cfg *Config
	rnd *rand.Rand
	log io.Writer

	// send and health are the two host calls the routing decision depends on.
	// They are fields rather than direct SDK calls so tests can drive the
	// retry loop off-Wasm, where the host calls are unavailable.
	send   func(ctx context.Context, req *fsthttp.Request, backend string) (*fsthttp.Response, error)
	health func(name string) (fsthttp.BackendHealth, error)
}

// NewRouter builds a Router for a single request.
func NewRouter(cfg *Config) *Router {
	r := &Router{
		cfg:    cfg,
		rnd:    rand.New(rand.NewSource(time.Now().UnixNano())),
		log:    io.Discard,
		send:   sendToBackend,
		health: backendHealth,
	}
	if cfg.LogEndpoint != "" {
		r.log = rtlog.Open(cfg.LogEndpoint)
	}
	return r
}

func sendToBackend(ctx context.Context, req *fsthttp.Request, backend string) (*fsthttp.Response, error) {
	return req.Send(ctx, backend)
}

// backendHealth reports what Fastly thinks of a backend. An error means the
// backend is not defined on this service at all; a backend that is defined but
// has no health check configured reports BackendHealthUnknown without error.
func backendHealth(name string) (fsthttp.BackendHealth, error) {
	backend, err := fsthttp.BackendFromName(name)
	if err != nil {
		return fsthttp.BackendHealthUnknown, err
	}
	h, err := backend.Health()
	if err != nil {
		return fsthttp.BackendHealthUnknown, nil
	}
	return h, nil
}

// candidate is one backend attempt, tagged with the group it came from.
type candidate struct {
	Backend
	Group  string
	Health fsthttp.BackendHealth
}

// Serve handles a client request end to end: maintenance gate, optional
// status endpoint, then a weighted send with failover from group A to group B.
func (rt *Router) Serve(ctx context.Context, w fsthttp.ResponseWriter, r *fsthttp.Request) {

	if rt.cfg.StatusPath != "" && r.URL.Path == rt.cfg.StatusPath {
		rt.serveStatus(w)
		return
	}

	if rt.cfg.Maintenance && !rt.allowedInMaintenance(r) {
		rt.serveMaintenance(w)
		return
	}

	candidates := rt.candidates()
	if len(candidates) == 0 {
		rt.logf("lb: no backends available at all")
		rt.serveError(w, "No backend is available to serve this request.")
		return
	}

	body, replayable, err := rt.readBody(r)
	if err != nil {
		rt.logf("lb: reading request body: %v", err)
		w.WriteHeader(fsthttp.StatusBadRequest)
		fmt.Fprintln(w, "Could not read the request body")
		return
	}

	attempts := rt.cfg.MaxAttempts
	if !replayable {
		// The body is too large to buffer, so it can only be sent once.
		attempts = 1
	}
	if attempts > len(candidates) {
		attempts = len(candidates)
	}

	// Outcome of the most recent attempt, for the exhaustion log below. A
	// lastStatus of 0 means that attempt never got a response at all.
	var (
		made        int
		lastGroup   string
		lastBackend string
		lastStatus  int
	)

	for i := 0; i < attempts; i++ {
		c := candidates[i]
		made, lastGroup, lastBackend, lastStatus = i+1, c.Group, c.Name, 0

		req := r.Clone()
		req.CacheOptions.OverrideKey = cacheKey(r, c.Name)
		if len(body) > 0 {
			req.SetBody(bytes.NewReader(body))
		} else if !replayable {
			req.SetBody(r.Body)
		}

		resp, err := rt.send(ctx, req, c.Name)
		if err != nil {
			rt.logf("lb: attempt %d group %s backend %s health %s: send error: %v", i+1, c.Group, c.Name, c.Health, err)
			continue
		}
		lastStatus = resp.StatusCode

		if rt.cfg.RetryOnStatus[resp.StatusCode] {
			if i < attempts-1 {
				rt.logf("lb: attempt %d group %s backend %s health %s: status %d, retrying", i+1, c.Group, c.Name, c.Health, resp.StatusCode)
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				continue
			}
			// Out of attempts. The response is still the best we have, so it
			// goes to the client, but it is logged as the failure it is
			// rather than as an ordinary result.
			rt.logf("lb: attempt %d group %s backend %s health %s: status %d, no attempts left", i+1, c.Group, c.Name, c.Health, resp.StatusCode)
			rt.writeResponse(w, resp, c, i+1)
			return
		}

		rt.logf("lb: attempt %d group %s backend %s health %s: status %d (%d)", i+1, c.Group, c.Name, c.Health, resp.StatusCode, lastStatus)
		rt.writeResponse(w, resp, c, i+1)
		return
	}

	rt.logf("lb: exhausted %d of %d attempt(s) (%s), last was group %s backend %s status %d",
		made, attempts, groupsTried(candidates[:made]), lastGroup, lastBackend, lastStatus)
	rt.serveError(w, "All backends failed to respond.")
}

// cacheKey builds the cache key for one attempt, isolating each backend into
// its own cache namespace: two origins that disagree about a URL can no longer
// serve each other's cached object, and a retry after a failover fetches from
// the new backend rather than reusing what the old one cached.
//
// There is no host call to read the key Fastly would have generated, so the
// default is reconstructed here: host plus request URI, the same inputs Fastly
// uses. The method is deliberately left out, matching Fastly's own behaviour of
// answering a HEAD from a cached GET. Vary still applies on top of this key.
//
// A key already set on the request wins over the reconstructed default, so a
// caller that has its own key keeps it — with the backend folded in.
//
// The result is a raw SHA-256 digest because CacheOptions.OverrideKey must be
// exactly 32 bytes; the SDK hex-encodes it on the way to the host.
func cacheKey(r *fsthttp.Request, backend string) string {
	h := sha256.New()
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	parts := []string{host, r.URL.RequestURI()}
	if existing := r.CacheOptions.OverrideKey; existing != "" {
		parts = []string{existing}
	}
	for _, part := range append(parts, backend) {
		// The separator keeps parts from running together, so no two
		// different requests can hash the same concatenated string.
		io.WriteString(h, part)
		h.Write([]byte{0})
	}
	return string(h.Sum(nil))
}

// groupsTried names the groups the given attempts actually covered, so the
// exhaustion log does not claim a failover to group B that never happened.
func groupsTried(tried []candidate) string {
	var labels []string
	seen := make(map[string]bool, 2)
	for _, c := range tried {
		if !seen[c.Group] {
			seen[c.Group] = true
			labels = append(labels, c.Group)
		}
	}
	switch len(labels) {
	case 0:
		return "no groups"
	case 1:
		return "group " + labels[0] + " only"
	default:
		return "groups " + strings.Join(labels, ", ")
	}
}

// candidates returns every backend to try, in order: group A first, then group
// B. Within each group the order is weighted (see WeightedOrder), and backends
// failing their Fastly health check are held back. If nothing anywhere is
// healthy the unhealthy backends are tried anyway rather than failing blind.
func (rt *Router) candidates() []candidate {
	var healthy, sick []candidate

	for _, g := range []Group{rt.cfg.Primary, rt.cfg.Secondary} {
		for _, b := range WeightedOrder(g, rt.rnd) {
			c := candidate{Backend: b, Group: g.Label, Health: fsthttp.BackendHealthUnknown}

			h, err := rt.health(b.Name)
			if err != nil {
				// Named in the Config Store but not defined on the service:
				// sending to it can only fail, so drop it entirely.
				rt.logf("lb: group %s backend %s is not defined on this service: %v", g.Label, b.Name, err)
				continue
			}
			c.Health = h

			// Unknown means no health check is configured on the backend;
			// treat that as usable rather than as a failure.
			if c.Health == fsthttp.BackendHealthUnhealthy {
				sick = append(sick, c)
				continue
			}
			healthy = append(healthy, c)
		}
	}

	if len(healthy) > 0 {
		return healthy
	}
	if len(sick) > 0 {
		rt.logf("lb: every backend in both groups is unhealthy, trying them anyway")
	}
	return sick
}

// readBody buffers the request body so it can be replayed on a retry. Bodies
// over MaxReplayBody are left as a stream and reported as not replayable.
func (rt *Router) readBody(r *fsthttp.Request) (buf []byte, replayable bool, err error) {
	if r.Body == nil {
		return nil, true, nil
	}

	limited := io.LimitReader(r.Body, rt.cfg.MaxReplayBody+1)
	buf, err = io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	if int64(len(buf)) > rt.cfg.MaxReplayBody {
		// Put back what we have already consumed, and stream the rest.
		r.SetBody(io.MultiReader(bytes.NewReader(buf), r.Body))
		return nil, false, nil
	}
	return buf, true, nil
}

func (rt *Router) writeResponse(w fsthttp.ResponseWriter, resp *fsthttp.Response, c candidate, attempt int) {
	w.Header().Reset(resp.Header.Clone())
	if rt.cfg.DebugHeaders {
		w.Header().Set("X-LB-Group", c.Group)
		w.Header().Set("X-LB-Backend", c.Name)
		w.Header().Set("X-LB-Attempt", strconv.Itoa(attempt))
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	resp.Body.Close()
}

func (rt *Router) serveMaintenance(w fsthttp.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if rt.cfg.MaintenanceRetry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(rt.cfg.MaintenanceRetry))
	}
	w.WriteHeader(fsthttp.StatusServiceUnavailable)
	fmt.Fprintln(w, rt.cfg.MaintenanceMsg)
}

func (rt *Router) serveError(w fsthttp.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(fsthttp.StatusServiceUnavailable)
	fmt.Fprintln(w, msg)
}

// serveStatus reports the live view of both groups: what the balancer thinks
// is healthy right now, and in what order it would try things.
func (rt *Router) serveStatus(w fsthttp.ResponseWriter) {
	type entry struct {
		Backend string `json:"backend"`
		Group   string `json:"group"`
		Weight  int    `json:"weight"`
		Health  string `json:"health"`
	}

	out := struct {
		Maintenance bool    `json:"maintenance"`
		Serving     string  `json:"serving_group"`
		Order       []entry `json:"attempt_order"`
	}{Maintenance: rt.cfg.Maintenance, Serving: "none"}

	for _, c := range rt.candidates() {
		if out.Serving == "none" {
			out.Serving = c.Group
		}
		out.Order = append(out.Order, entry{
			Backend: c.Name,
			Group:   c.Group,
			Weight:  c.Weight,
			Health:  c.Health.String(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(fsthttp.StatusOK)
	json.NewEncoder(w).Encode(out)
}

// allowedInMaintenance reports whether this client may bypass maintenance mode.
func (rt *Router) allowedInMaintenance(r *fsthttp.Request) bool {
	if len(rt.cfg.MaintenanceAllow) == 0 {
		return false
	}
	ip := clientIP(r)
	if ip == "" {
		return false
	}
	for _, allowed := range rt.cfg.MaintenanceAllow {
		if strings.EqualFold(allowed, ip) {
			return true
		}
	}
	return false
}

func clientIP(r *fsthttp.Request) string {
	addr := r.RemoteAddr
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func (rt *Router) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Println(msg)
	if rt.log != io.Discard {
		fmt.Fprintln(rt.log, msg)
	}
}
