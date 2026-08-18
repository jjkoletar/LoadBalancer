package lb

import (
	"reflect"
	"testing"
)

// mapStore is a stand-in for a Config Store.
type mapStore map[string]string

func (m mapStore) Get(key string) (string, error) {
	v, ok := m[key]
	if !ok {
		return "", ErrKeyNotFound
	}
	return v, nil
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(mapStore{KeyGroupA: "a1=10,a2=5"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Maintenance {
		t.Error("maintenance should default to off")
	}
	if got, want := cfg.MaxAttempts, DefaultMaxAttempts; got != want {
		t.Errorf("MaxAttempts = %d, want %d", got, want)
	}
	for _, status := range []int{500, 502, 503, 504} {
		if !cfg.RetryOnStatus[status] {
			t.Errorf("status %d should be retryable by default", status)
		}
	}
	if cfg.RetryOnStatus[404] {
		t.Error("404 should not be retryable by default")
	}
	if cfg.StatusPath != "" {
		t.Error("status endpoint should be off unless configured")
	}
	if len(cfg.Secondary.Backends) != 0 {
		t.Error("group B should be empty when unset")
	}
	if cfg.Shield != "" {
		t.Error("shielding should default to off")
	}
}

func TestParseGroupCSVAndJSON(t *testing.T) {
	want := []Backend{{Name: "a1", Weight: 10}, {Name: "a2", Weight: 5}}

	for _, tt := range []struct{ name, raw string }{
		{"csv", "a1=10, a2=5"},
		{"json", `[{"name":"a1","weight":10},{"name":"a2","weight":5}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, err := parseGroup("A", tt.raw)
			if err != nil {
				t.Fatalf("parseGroup: %v", err)
			}
			if !reflect.DeepEqual(g.Backends, want) {
				t.Errorf("got %+v, want %+v", g.Backends, want)
			}
		})
	}
}

func TestParseGroupCSVDefaultsWeightToOne(t *testing.T) {
	g, err := parseGroup("A", "a1,a2")
	if err != nil {
		t.Fatalf("parseGroup: %v", err)
	}
	for _, b := range g.Backends {
		if b.Weight != 1 {
			t.Errorf("backend %s weight = %d, want 1", b.Name, b.Weight)
		}
	}
}

func TestParseGroupRejectsBadInput(t *testing.T) {
	for _, tt := range []struct{ name, raw string }{
		{"empty", ""},
		{"duplicate backend", "a1=1,a1=2"},
		{"negative weight", `[{"name":"a1","weight":-1}]`},
		{"missing name", `[{"weight":1}]`},
		{"non-numeric weight", "a1=heavy"},
		{"malformed json", `[{"name":"a1"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseGroup("A", tt.raw); err == nil {
				t.Errorf("parseGroup(%q) succeeded, want error", tt.raw)
			}
		})
	}
}

func TestDrainedBackendsAreNotCandidates(t *testing.T) {
	g, err := parseGroup("A", "a1=10,a2=0")
	if err != nil {
		t.Fatalf("parseGroup: %v", err)
	}
	got := g.Candidates()
	if len(got) != 1 || got[0].Name != "a1" {
		t.Errorf("Candidates() = %+v, want only a1", got)
	}
}

func TestLoadMaintenance(t *testing.T) {
	cfg, err := Load(mapStore{
		KeyGroupA:           "a1=1",
		KeyMaintenance:      "TRUE",
		KeyMaintenanceMsg:   "back at 9am",
		KeyMaintenanceRetry: "60",
		KeyMaintenanceAllow: "203.0.113.7, 198.51.100.4",
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Maintenance {
		t.Error("maintenance should be on")
	}
	if cfg.MaintenanceMsg != "back at 9am" {
		t.Errorf("MaintenanceMsg = %q", cfg.MaintenanceMsg)
	}
	if cfg.MaintenanceRetry != 60 {
		t.Errorf("MaintenanceRetry = %d, want 60", cfg.MaintenanceRetry)
	}
	if want := []string{"203.0.113.7", "198.51.100.4"}; !reflect.DeepEqual(cfg.MaintenanceAllow, want) {
		t.Errorf("MaintenanceAllow = %v, want %v", cfg.MaintenanceAllow, want)
	}
}

func TestLoadShieldTrimmed(t *testing.T) {
	cfg, err := Load(mapStore{KeyGroupA: "a1=1", KeyShield: "  amsterdam-nl  "})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Shield != "amsterdam-nl" {
		t.Errorf("Shield = %q, want %q", cfg.Shield, "amsterdam-nl")
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	for _, tt := range []struct {
		name  string
		store mapStore
	}{
		{"missing group A", mapStore{KeyGroupB: "b1=1"}},
		{"non-boolean maintenance", mapStore{KeyGroupA: "a1=1", KeyMaintenance: "maybe"}},
		{"zero max attempts", mapStore{KeyGroupA: "a1=1", KeyMaxAttempts: "0"}},
		{"bad retry status", mapStore{KeyGroupA: "a1=1", KeyRetryOnStatus: "5xx"}},
		{"out of range status", mapStore{KeyGroupA: "a1=1", KeyRetryOnStatus: "999"}},
		{"everything drained", mapStore{KeyGroupA: "a1=0", KeyGroupB: "b1=0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(tt.store); err == nil {
				t.Error("Load succeeded, want error")
			}
		})
	}
}

func TestStatusPathIsNormalised(t *testing.T) {
	cfg, err := Load(mapStore{KeyGroupA: "a1=1", KeyStatusPath: "__lb/status"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StatusPath != "/__lb/status" {
		t.Errorf("StatusPath = %q, want /__lb/status", cfg.StatusPath)
	}
}
