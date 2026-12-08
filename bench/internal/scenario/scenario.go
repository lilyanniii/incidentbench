// Package scenario loads scenario folders. A scenario is data, not code: a
// scenario.yaml (the real incident it reproduces, how to inject it, and the
// expected answer) plus any manifests or patches it references. Every file is
// rendered as a Go template against the target, so scenarios refer to roles
// ({{ .Roles.dependency.Name }}) instead of hardcoded workload names.
package scenario

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"sigs.k8s.io/yaml"

	"incidentbench/internal/config"
	"incidentbench/internal/protocol"
)

type Scenario struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Incident Incident `json:"incident"`
	Requires []string `json:"requires,omitempty"`
	Trigger  Trigger  `json:"trigger"`
	Timing   Timing   `json:"timing"`
	Inject   []Step   `json:"inject"`
	Cleanup  []Step   `json:"cleanup,omitempty"`
	Answer   Answer   `json:"answer"`
	Signals  []string `json:"expected_signals,omitempty"` // for humans: what moves when this runs
	Dir      string   `json:"-"`
	data     templateData
	target   *config.Target
}

// Incident is the public outage this scenario reproduces.
type Incident struct {
	Company    string   `json:"company"`
	Date       string   `json:"date"`
	Name       string   `json:"name"`
	Impact     string   `json:"impact"`
	Summary    string   `json:"summary"`
	References []string `json:"references"`
	// Fidelity says honestly what is reproduced and what is not.
	Fidelity string `json:"fidelity"`
}

type Trigger struct {
	Alertname string            `json:"alertname"`
	Severity  string            `json:"severity"`
	Summary   string            `json:"summary"`
	Labels    map[string]string `json:"labels,omitempty"`
}

type Timing struct {
	// Observe: how long the fault runs before contestants are called.
	Observe config.Duration `json:"observe"`
	// InvestigateTimeout: per-contestant limit. The fault stays active meanwhile.
	InvestigateTimeout config.Duration `json:"investigate_timeout"`
	RecoveryTimeout    config.Duration `json:"recovery_timeout"`
}

// Answer is the ground truth the scorer compares against.
type Answer struct {
	Category string `json:"category"`
	// Components that count as the right culprit (any one matches).
	Components []string `json:"components,omitempty"`
	// Words that show the contestant understood the mechanism. Reported, not
	// part of pass/fail.
	MechanismKeywords []string `json:"mechanism_keywords,omitempty"`
}

// Step is one action. Exactly one field is set.
type Step struct {
	Apply   string     `json:"apply,omitempty"` // manifest file in the scenario folder
	Patch   *PatchStep `json:"patch,omitempty"`
	Delete  *ObjRef    `json:"delete,omitempty"`
	Copy    *CopyStep  `json:"copy,omitempty"`
	Restart *ObjRef    `json:"restart,omitempty"` // rollout restart of a Deployment
}

type ObjRef struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

func (r ObjRef) String() string { return r.Kind + "/" + r.Name }

type PatchStep struct {
	ObjRef `json:",inline"`
	Type   string `json:"type,omitempty"` // merge (default) | strategic | json
	File   string `json:"file,omitempty"`
	Inline string `json:"inline,omitempty"`
}

// CopyStep copies top-level fields (e.g. "data") from one object to another,
// for example to swap a Secret's contents for a prepared bad version.
type CopyStep struct {
	From   ObjRef   `json:"from"`
	To     ObjRef   `json:"to"`
	Fields []string `json:"fields"`
}

func (s Step) Kind() string {
	switch {
	case s.Apply != "":
		return "apply"
	case s.Patch != nil:
		return "patch"
	case s.Delete != nil:
		return "delete"
	case s.Copy != nil:
		return "copy"
	case s.Restart != nil:
		return "restart"
	}
	return ""
}

func (s Step) count() int {
	n := 0
	for _, set := range []bool{s.Apply != "", s.Patch != nil, s.Delete != nil, s.Copy != nil, s.Restart != nil} {
		if set {
			n++
		}
	}
	return n
}

type templateData struct {
	Namespace string
	Roles     map[string]config.Workload
	Target    *config.Target
}

// LoadAll loads every folder in dir that contains a scenario.yaml.
func LoadAll(dir string, t *config.Target, cats []protocol.Category) ([]*Scenario, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []*Scenario
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name(), "scenario.yaml")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		s, err := Load(filepath.Join(dir, e.Name()), t, cats)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func Load(dir string, t *config.Target, cats []protocol.Category) (*Scenario, error) {
	data := templateData{Namespace: t.Namespace, Roles: t.Roles(), Target: t}
	raw, err := render(filepath.Join(dir, "scenario.yaml"), data)
	if err != nil {
		return nil, err
	}
	var s Scenario
	if err := yaml.UnmarshalStrict(raw, &s); err != nil {
		return nil, fmt.Errorf("%s/scenario.yaml: %w", dir, err)
	}
	s.Dir, s.data, s.target = dir, data, t
	if err := s.validate(cats); err != nil {
		return nil, fmt.Errorf("scenario %s: %w", filepath.Base(dir), err)
	}
	return &s, nil
}

func (s *Scenario) validate(cats []protocol.Category) error {
	if s.ID == "" || s.ID != filepath.Base(s.Dir) {
		return fmt.Errorf("id %q must match the folder name %q", s.ID, filepath.Base(s.Dir))
	}
	if s.Incident.Company == "" || len(s.Incident.References) == 0 {
		return fmt.Errorf("incident.company and at least one incident.references URL are required")
	}
	if s.Trigger.Alertname == "" || s.Trigger.Summary == "" {
		return fmt.Errorf("trigger.alertname and trigger.summary are required")
	}
	known := false
	for _, c := range cats {
		if c.ID == s.Answer.Category {
			known = true
		}
	}
	if !known {
		return fmt.Errorf("answer.category %q is not in the category list", s.Answer.Category)
	}
	if s.Answer.Category != protocol.NoFault && len(s.Answer.Components) == 0 {
		return fmt.Errorf("answer.components is required unless the category is %s", protocol.NoFault)
	}
	for _, r := range s.Requires {
		if !s.target.HasCapability(r) {
			return fmt.Errorf("requires capability %q, which target %q does not declare", r, s.target.Name)
		}
	}
	for i, st := range append(append([]Step{}, s.Inject...), s.Cleanup...) {
		if st.count() != 1 {
			return fmt.Errorf("step %d: set exactly one of apply, patch, delete, copy, restart", i+1)
		}
		if st.Apply != "" {
			if _, err := s.RenderFile(st.Apply); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		}
		if st.Patch != nil {
			if (st.Patch.File == "") == (st.Patch.Inline == "") {
				return fmt.Errorf("step %d: patch needs exactly one of file or inline", i+1)
			}
			if st.Patch.File != "" {
				if _, err := s.RenderFile(st.Patch.File); err != nil {
					return fmt.Errorf("step %d: %w", i+1, err)
				}
			}
		}
	}
	return nil
}

// RenderFile renders a file from the scenario folder as a template.
func (s *Scenario) RenderFile(name string) ([]byte, error) {
	if strings.Contains(name, "..") {
		return nil, fmt.Errorf("file %q must stay inside the scenario folder", name)
	}
	return render(filepath.Join(s.Dir, name), s.data)
}

func render(path string, data templateData) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	tpl, err := template.New(filepath.Base(path)).Option("missingkey=error").Parse(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var out bytes.Buffer
	if err := tpl.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out.Bytes(), nil
}
