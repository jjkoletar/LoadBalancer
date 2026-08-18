// Package lb implements a Config Store driven load balancer with two
// weighted round robin groups and failover between them.
//
// Group A is the primary group and is always preferred. Group B is only used
// when no backend in group A can serve the request, either because every
// group A backend is failing its Fastly health check, or because every group A
// backend was tried and failed.
package lb

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// StoreName is the name of the Config Store this service reads its
// configuration from. The store must be linked to the service under this name.
const StoreName = "loadbalancer_config"

// Config Store keys.
const (
	KeyGroupA           = "group_a"
	KeyGroupB           = "group_b"
	KeyShield           = "shield"
	KeyMaintenance      = "maintenance"
	KeyMaintenanceMsg   = "maintenance_message"
	KeyMaintenanceRetry = "maintenance_retry_after"
	KeyMaintenanceAllow = "maintenance_allow_ips"
	KeyRetryOnStatus    = "retry_on_status"
	KeyMaxAttempts      = "max_attempts"
	KeyDebugHeaders     = "debug_headers"
	KeyStatusPath       = "status_path"
	KeyLogEndpoint      = "log_endpoint"
	KeyMaxReplayBody    = "max_replay_body_bytes"
)

// Defaults applied when a key is absent from the Config Store.
const (
	DefaultRetryOnStatus  = "500,502,503,504"
	DefaultMaxAttempts    = 4
	DefaultRetryAfter     = 300
	DefaultMaintenanceMsg = "This site is temporarily offline for maintenance. Please try again shortly."
	DefaultMaxReplayBody  = 2 << 20 // 2 MiB
)

// Getter is the read side of a Config Store. *configstore.Store satisfies it,
// and tests substitute a map.
type Getter interface {
	Get(key string) (string, error)
}

// ErrKeyNotFound is returned by a Getter when a key is absent. It mirrors
// configstore.ErrKeyNotFound so a missing key can be told apart from a real
// failure without importing the SDK here.
var ErrKeyNotFound = errors.New("key not found")

// Backend is one origin within a group.
type Backend struct {
	// Name is the name of a backend defined on the Fastly service. Using
	// service backends (rather than dynamic ones) is what gives us Fastly
	// health checks, which drive failover.
	Name string `json:"name"`

	// Weight is this backend's share of its group's traffic. A weight of 0
	// drains the backend: it stays configured but receives no requests.
	Weight int `json:"weight"`
}

// Group is one weighted round robin pool of backends.
type Group struct {
	// Label is "A" or "B", used in logs and debug headers.
	Label    string
	Backends []Backend
}

// Candidates returns the backends eligible to receive traffic, i.e. everything
// that is not drained.
func (g Group) Candidates() []Backend {
	out := make([]Backend, 0, len(g.Backends))
	for _, b := range g.Backends {
		if b.Weight > 0 {
			out = append(out, b)
		}
	}
	return out
}

// Config is the fully resolved service configuration for one request.
type Config struct {
	// Maintenance takes the entire site offline when true.
	Maintenance      bool
	MaintenanceMsg   string
	MaintenanceRetry int
	// MaintenanceAllow lists client IPs that bypass maintenance mode, so
	// operators can verify the site while it is offline to everyone else.
	MaintenanceAllow []string

	Primary   Group // group A
	Secondary Group // group B
	Shield    string

	// RetryOnStatus lists backend response statuses that are treated as a
	// failed attempt and trigger the next candidate.
	RetryOnStatus map[int]bool
	// MaxAttempts caps backend sends per client request, across both groups.
	MaxAttempts int

	// DebugHeaders adds X-LB-* headers describing the routing decision.
	DebugHeaders bool
	// StatusPath, when non-empty, serves a JSON health summary at that path.
	// It is disabled unless an operator sets it.
	StatusPath string
	// LogEndpoint, when non-empty, mirrors decision logs to that Fastly
	// real-time logging endpoint.
	LogEndpoint string
	// MaxReplayBody is the largest request body buffered in memory so it can
	// be replayed on a retry. Larger bodies are streamed to the first
	// backend chosen and are not retried.
	MaxReplayBody int64
}

// Load reads and validates the configuration from a Config Store.
//
// Missing optional keys fall back to defaults; a malformed value is an error
// rather than a silent default, so a bad edit fails loudly instead of quietly
// sending traffic somewhere unintended.
func Load(s Getter) (*Config, error) {
	cfg := &Config{
		MaintenanceMsg:   DefaultMaintenanceMsg,
		MaintenanceRetry: DefaultRetryAfter,
		MaxAttempts:      DefaultMaxAttempts,
		MaxReplayBody:    DefaultMaxReplayBody,
	}

	rawA, err := get(s, KeyGroupA)
	if err != nil {
		return nil, err
	}
	if rawA == "" {
		return nil, fmt.Errorf("config store key %q is required", KeyGroupA)
	}
	cfg.Primary, err = parseGroup("A", rawA)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", KeyGroupA, err)
	}

	rawB, err := get(s, KeyGroupB)
	if err != nil {
		return nil, err
	}
	if rawB != "" {
		cfg.Secondary, err = parseGroup("B", rawB)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", KeyGroupB, err)
		}
	} else {
		cfg.Secondary = Group{Label: "B"}
	}

	if v, err := get(s, KeyShield); err != nil {
		return nil, err
	} else {
		cfg.Shield = strings.TrimSpace(v)
	}

	if v, err := get(s, KeyMaintenance); err != nil {
		return nil, err
	} else if v != "" {
		cfg.Maintenance, err = parseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", KeyMaintenance, err)
		}
	}

	if v, err := get(s, KeyMaintenanceMsg); err != nil {
		return nil, err
	} else if v != "" {
		cfg.MaintenanceMsg = v
	}

	if v, err := get(s, KeyMaintenanceRetry); err != nil {
		return nil, err
	} else if v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s: %q is not a non-negative integer", KeyMaintenanceRetry, v)
		}
		cfg.MaintenanceRetry = n
	}

	if v, err := get(s, KeyMaintenanceAllow); err != nil {
		return nil, err
	} else if v != "" {
		cfg.MaintenanceAllow = splitCSV(v)
	}

	statuses := DefaultRetryOnStatus
	if v, err := get(s, KeyRetryOnStatus); err != nil {
		return nil, err
	} else if v != "" {
		statuses = v
	}
	cfg.RetryOnStatus, err = parseStatuses(statuses)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", KeyRetryOnStatus, err)
	}

	if v, err := get(s, KeyMaxAttempts); err != nil {
		return nil, err
	} else if v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("%s: %q is not a positive integer", KeyMaxAttempts, v)
		}
		cfg.MaxAttempts = n
	}

	if v, err := get(s, KeyDebugHeaders); err != nil {
		return nil, err
	} else if v != "" {
		cfg.DebugHeaders, err = parseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", KeyDebugHeaders, err)
		}
	}

	if v, err := get(s, KeyStatusPath); err != nil {
		return nil, err
	} else if v != "" {
		cfg.StatusPath = "/" + strings.TrimPrefix(strings.TrimSpace(v), "/")
	}

	if v, err := get(s, KeyLogEndpoint); err != nil {
		return nil, err
	} else if v != "" {
		cfg.LogEndpoint = strings.TrimSpace(v)
	}

	if v, err := get(s, KeyMaxReplayBody); err != nil {
		return nil, err
	} else if v != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s: %q is not a non-negative integer", KeyMaxReplayBody, v)
		}
		cfg.MaxReplayBody = n
	}

	if len(cfg.Primary.Candidates()) == 0 && len(cfg.Secondary.Candidates()) == 0 {
		return nil, errors.New("no backends with a non-zero weight in either group")
	}

	return cfg, nil
}

// get returns "" for an absent key rather than an error.
func get(s Getter, key string) (string, error) {
	v, err := s.Get(key)
	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, ErrKeyNotFound) || isKeyNotFound(err):
		return "", nil
	default:
		return "", fmt.Errorf("reading config store key %q: %w", key, err)
	}
}

// isKeyNotFound matches the SDK's sentinel by message, so this file stays free
// of SDK imports and testable off-Wasm.
func isKeyNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "key not found")
}

// parseGroup accepts either a JSON array of backends
//
//	[{"name":"origin_a1","weight":10},{"name":"origin_a2","weight":5}]
//
// or the shorthand CSV form, which is easier to edit in the Fastly UI
//
//	origin_a1=10,origin_a2=5
func parseGroup(label, raw string) (Group, error) {
	g := Group{Label: label}
	raw = strings.TrimSpace(raw)

	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &g.Backends); err != nil {
			return g, fmt.Errorf("invalid JSON: %w", err)
		}
	} else {
		for _, entry := range splitCSV(raw) {
			name, weight, found := strings.Cut(entry, "=")
			b := Backend{Name: strings.TrimSpace(name), Weight: 1}
			if found {
				n, err := strconv.Atoi(strings.TrimSpace(weight))
				if err != nil {
					return g, fmt.Errorf("backend %q: weight %q is not an integer", b.Name, weight)
				}
				b.Weight = n
			}
			g.Backends = append(g.Backends, b)
		}
	}

	seen := make(map[string]bool, len(g.Backends))
	for i, b := range g.Backends {
		if b.Name == "" {
			return g, fmt.Errorf("backend at position %d has no name", i)
		}
		if seen[b.Name] {
			return g, fmt.Errorf("backend %q listed more than once", b.Name)
		}
		seen[b.Name] = true
		if b.Weight < 0 {
			return g, fmt.Errorf("backend %q: weight %d is negative", b.Name, b.Weight)
		}
	}
	if len(g.Backends) == 0 {
		return g, errors.New("no backends listed")
	}
	return g, nil
}

func parseStatuses(raw string) (map[int]bool, error) {
	out := make(map[int]bool)
	for _, s := range splitCSV(raw) {
		n, err := strconv.Atoi(s)
		if err != nil || n < 100 || n > 599 {
			return nil, fmt.Errorf("%q is not an HTTP status code", s)
		}
		out[n] = true
	}
	if len(out) == 0 {
		return nil, errors.New("no status codes listed")
	}
	return out, nil
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on", "enabled":
		return true, nil
	case "false", "0", "no", "off", "disabled":
		return false, nil
	}
	return false, fmt.Errorf("%q is not a boolean", v)
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
