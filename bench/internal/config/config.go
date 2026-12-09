// Package config loads the two files that describe a benchmark setup:
// bench.yaml (which contestants exist, where results go) and target.yaml (the
// workload that scenarios break). Nothing in the runner knows a workload name,
// namespace or metric name; all of it comes from here.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// Duration accepts "90s", "5m" etc. in YAML.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"90s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Or returns d, or def when d is unset.
func (d Duration) Or(def time.Duration) time.Duration {
	if d.Duration == 0 {
		return def
	}
	return d.Duration
}

// ---------- bench.yaml ----------

type Bench struct {
	Target      string       `json:"target"`    // path to target.yaml
	Scenarios   string       `json:"scenarios"` // directory of scenario folders
	Results     string       `json:"results"`   // directory for run output
	Categories  string       `json:"categories"`
	Contestants []Contestant `json:"contestants"`

	dir string
}

// Contestant is one agent under test. Exactly one of Command or URL is set.
type Contestant struct {
	Name    string            `json:"name"`
	Command []string          `json:"command,omitempty"` // request JSON on stdin, diagnosis JSON on stdout
	URL     string            `json:"url,omitempty"`     // request JSON POSTed, diagnosis JSON in the response
	Headers map[string]string `json:"headers,omitempty"`
	Env     map[string]string `json:"env,omitempty"` // extra env for command contestants
	Dir     string            `json:"dir,omitempty"` // working directory for command contestants
}

func LoadBench(path string) (*Bench, error) {
	var b Bench
	if err := readYAML(path, &b); err != nil {
		return nil, err
	}
	b.dir = filepath.Dir(path)
	if b.Target == "" {
		b.Target = "target/target.yaml"
	}
	if b.Scenarios == "" {
		b.Scenarios = "scenarios"
	}
	if b.Results == "" {
		b.Results = "results"
	}
	if b.Categories == "" {
		b.Categories = "protocol/categories.yaml"
	}
	seen := map[string]bool{}
	for _, c := range b.Contestants {
		if c.Name == "" || strings.ContainsAny(c.Name, "/ \t") {
			return nil, fmt.Errorf("contestant name %q must be non-empty with no spaces or slashes", c.Name)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("duplicate contestant %q", c.Name)
		}
		seen[c.Name] = true
		if (len(c.Command) == 0) == (c.URL == "") {
			return nil, fmt.Errorf("contestant %q: set exactly one of command or url", c.Name)
		}
	}
	return &b, nil
}

// Path resolves a path from bench.yaml relative to the file's directory.
func (b *Bench) Path(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(b.dir, p)
}

func (b *Bench) Contestant(name string) (Contestant, bool) {
	for _, c := range b.Contestants {
		if c.Name == name {
			return c, true
		}
	}
	return Contestant{}, false
}

// ---------- target.yaml ----------

type Target struct {
	Name          string   `json:"name"`
	Namespace     string   `json:"namespace"`
	KubeContext   string   `json:"kube_context"`
	PrometheusURL string   `json:"prometheus_url"`
	Capabilities  []string `json:"capabilities"`
	// NetworkAgent is the node agent that scenarios' network steps run
	// through. Optional: a scenario with a network step fails to load without it.
	NetworkAgent *NetworkAgent `json:"network_agent,omitempty"`
	// Signals are named PromQL expressions that scenario checks build on
	// ({{ .Signals.error_ratio }}), so checks name no metric of this target.
	Signals map[string]string `json:"signals,omitempty"`
	// Description is passed to contestants as-is: what the system does, in a
	// sentence or two, the way an on-call runbook would describe it.
	Description string     `json:"description"`
	Workloads   []Workload `json:"workloads"`
	Health      Health     `json:"health"`
	Setup       Setup      `json:"setup"`
}

type Workload struct {
	Name      string            `json:"name"`
	Kind      string            `json:"kind"`
	Role      string            `json:"role"`
	Labels    map[string]string `json:"labels"`
	ConfigMap string            `json:"config_map,omitempty"`
	Secret    string            `json:"secret,omitempty"`
	// Hidden workloads (like the load generator) are not listed to contestants.
	Hidden bool `json:"hidden,omitempty"`
}

// Selector renders Labels as a label selector string ("a=b,c=d").
func (w Workload) Selector() string { return selector(w.Labels) }

// NetworkAgent locates the pods of the network-fault node agent
// (cluster/netfault), one per node. The runner execs into the one on the same
// node as each pod it faults.
type NetworkAgent struct {
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels"`
}

func (a NetworkAgent) Selector() string { return selector(a.Labels) }

func selector(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ",")
}

type Health struct {
	Checks []HealthCheck `json:"checks"`
	// The target must pass every check continuously for this long before a
	// scenario is injected.
	StableFor Duration `json:"stable_for"`
	Timeout   Duration `json:"timeout"`
}

// HealthCheck is a PromQL query that must return a single value within bounds.
type HealthCheck struct {
	Name  string   `json:"name"`
	Query string   `json:"query"`
	Max   *float64 `json:"max,omitempty"`
	Min   *float64 `json:"min,omitempty"`
}

type Setup struct {
	CASecret     string        `json:"ca_secret"`
	Certificates []Certificate `json:"certificates"`
}

// Certificate asks `incidentbench setup` to create a TLS Secret signed by the
// bench CA, and optionally an already-expired twin for certificate scenarios.
type Certificate struct {
	Secret        string   `json:"secret"`
	DNSNames      []string `json:"dns_names"`
	ExpiredSecret string   `json:"expired_secret,omitempty"`
}

func LoadTarget(path string) (*Target, error) {
	var t Target
	if err := readYAML(path, &t); err != nil {
		return nil, err
	}
	if t.Namespace == "" || t.PrometheusURL == "" || len(t.Workloads) == 0 {
		return nil, fmt.Errorf("%s: namespace, prometheus_url and workloads are required", path)
	}
	roles := map[string]bool{}
	for _, w := range t.Workloads {
		if w.Name == "" || w.Role == "" || len(w.Labels) == 0 {
			return nil, fmt.Errorf("%s: every workload needs name, role and labels", path)
		}
		if roles[w.Role] {
			return nil, fmt.Errorf("%s: role %q is used twice; roles must be unique", path, w.Role)
		}
		roles[w.Role] = true
		if w.Kind == "" {
			return nil, fmt.Errorf("%s: workload %s needs a kind", path, w.Name)
		}
	}
	if a := t.NetworkAgent; a != nil {
		if a.Namespace == "" || len(a.Labels) == 0 {
			return nil, fmt.Errorf("%s: network_agent needs namespace and labels", path)
		}
		// Its pods there would show contestants the tool that broke the network.
		if a.Namespace == t.Namespace {
			return nil, fmt.Errorf("%s: network_agent must not run in the target's namespace %q", path, t.Namespace)
		}
	}
	return &t, nil
}

// Roles maps role -> workload, for scenario templates ({{ .Roles.dependency.Name }}).
func (t *Target) Roles() map[string]Workload {
	m := make(map[string]Workload, len(t.Workloads))
	for _, w := range t.Workloads {
		m[w.Role] = w
	}
	return m
}

func (t *Target) HasCapability(c string) bool {
	for _, x := range t.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

func readYAML(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
