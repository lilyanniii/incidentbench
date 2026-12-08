// Package protocol defines the contestant protocol: the request every agent
// receives and the diagnosis it must return. The JSON Schemas in /protocol and
// docs/protocol.md describe the same shapes for people writing agents in other
// languages. Bump Version on any breaking change.
package protocol

import (
	"fmt"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const Version = "1"

// ---------- request ----------

type Request struct {
	ProtocolVersion string      `json:"protocol_version"`
	IncidentID      string      `json:"incident_id"` // opaque; never reveals the scenario
	Window          Window      `json:"window"`
	Trigger         Trigger     `json:"trigger"`
	Environment     Environment `json:"environment"`
	Categories      []Category  `json:"categories"`
	Deadline        time.Time   `json:"deadline"`
}

type Window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Trigger is what paged the on-call: an alert describing a symptom, never a cause.
type Trigger struct {
	Alertname string            `json:"alertname"`
	Severity  string            `json:"severity,omitempty"`
	Summary   string            `json:"summary"`
	Labels    map[string]string `json:"labels,omitempty"`
	FiredAt   time.Time         `json:"fired_at"`
}

type Environment struct {
	KubeContext   string     `json:"kube_context"`
	Namespace     string     `json:"namespace"`
	PrometheusURL string     `json:"prometheus_url"`
	Description   string     `json:"description,omitempty"`
	Workloads     []Workload `json:"workloads"`
}

type Workload struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Selector string `json:"selector"`
}

// ---------- diagnosis ----------

type Diagnosis struct {
	RootCause   RootCause  `json:"root_cause"`
	Summary     string     `json:"summary"`
	Confidence  *float64   `json:"confidence,omitempty"`
	Evidence    []Evidence `json:"evidence"`
	Remediation []string   `json:"remediation,omitempty"`
	Usage       *Usage     `json:"usage,omitempty"`
}

type RootCause struct {
	Category    string `json:"category"`
	Component   string `json:"component"`
	Description string `json:"description"`
}

type Evidence struct {
	Type        string `json:"type"` // metric | log | event | resource
	Query       string `json:"query,omitempty"`
	Observation string `json:"observation"`
	Timestamp   string `json:"timestamp,omitempty"`
}

// Usage is self-reported by the contestant. The runner records it as-is.
type Usage struct {
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
	Steps        int     `json:"steps,omitempty"`
	Model        string  `json:"model,omitempty"`
}

// Validate checks the fields the scorer depends on.
func (d *Diagnosis) Validate(cats []Category) error {
	if d.RootCause.Category == "" {
		return fmt.Errorf("root_cause.category is required")
	}
	ok := false
	for _, c := range cats {
		if c.ID == d.RootCause.Category {
			ok = true
		}
	}
	if !ok {
		return fmt.Errorf("root_cause.category %q is not one of the categories in the request", d.RootCause.Category)
	}
	if d.RootCause.Category != NoFault && strings.TrimSpace(d.RootCause.Component) == "" {
		return fmt.Errorf("root_cause.component is required unless the category is %s", NoFault)
	}
	if d.Confidence != nil && (*d.Confidence < 0 || *d.Confidence > 1) {
		return fmt.Errorf("confidence must be between 0 and 1")
	}
	return nil
}

// ---------- categories ----------

// NoFault is the category for "nothing is actually wrong".
const NoFault = "no_fault"

type Category struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

func LoadCategories(path string) ([]Category, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Categories []Category `json:"categories"`
	}
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	hasNoFault := false
	for _, c := range f.Categories {
		if c.ID == NoFault {
			hasNoFault = true
		}
	}
	if !hasNoFault {
		return nil, fmt.Errorf("%s: the %s category is required", path, NoFault)
	}
	return f.Categories, nil
}
