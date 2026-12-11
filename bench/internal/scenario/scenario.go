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
	"slices"
	"sort"
	"strings"
	"text/template"

	"sigs.k8s.io/yaml"

	"incidentbench/internal/config"
	"incidentbench/internal/kube"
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
	Checks   []Check  `json:"checks"`                     // for `incidentbench verify`: the same, as tests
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
}

// Answer is the ground truth the scorer compares against.
type Answer struct {
	Category string `json:"category"`
	// Other categories that also describe the fault correctly, for faults
	// where two labels fit equally well (a deleted Service is both a DNS
	// failure and a service discovery failure).
	AlsoAccept []string `json:"also_accept,omitempty"`
	// Components that count as the right culprit (any one matches).
	Components []string `json:"components,omitempty"`
	// Words that show the contestant understood the mechanism. Reported, not
	// part of pass/fail.
	MechanismKeywords []string `json:"mechanism_keywords,omitempty"`
}

// Accepts reports whether category is a correct root-cause category.
func (a Answer) Accepts(category string) bool {
	return category == a.Category || slices.Contains(a.AlsoAccept, category)
}

// Check is evidence the scenario must leave, evaluated by `incidentbench
// verify` at the end of the observe period. Exactly one of Query or Log is set.
type Check struct {
	Name string `json:"name"`
	// Query is PromQL that returns one value, which must be within Min and Max.
	Query string    `json:"query,omitempty"`
	Min   *float64  `json:"min,omitempty"`
	Max   *float64  `json:"max,omitempty"`
	Log   *LogCheck `json:"log,omitempty"`
}

// LogCheck passes when a log line of a pod with the given role, written since
// injection, contains Contains.
type LogCheck struct {
	Role     string `json:"role"`
	Contains string `json:"contains"`
	Previous bool   `json:"previous,omitempty"` // read the last crashed container instead
}

// Step is one action. Exactly one field is set. Network is the only step that
// changes no Kubernetes object; every other step writes the objects it names.
type Step struct {
	Apply   string       `json:"apply,omitempty"` // manifest file in the scenario folder
	Patch   *PatchStep   `json:"patch,omitempty"`
	Delete  *ObjRef      `json:"delete,omitempty"`
	Copy    *CopyStep    `json:"copy,omitempty"`
	Restart *ObjRef      `json:"restart,omitempty"` // rollout restart of a Deployment
	Network *NetworkStep `json:"network,omitempty"`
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

// NetworkStep faults the network of every pod of Role, through the target's
// network agent. Exactly one of Loss or Block is set.
type NetworkStep struct {
	Role  string `json:"role"`
	Loss  *Loss  `json:"loss,omitempty"`
	Block *Block `json:"block,omitempty"`
}

// Loss drops Percent of the packets the pods send, at random. Correlation
// (0-100) makes each drop more likely right after another, so losses come in
// bursts as on a congested link.
type Loss struct {
	Percent     int `json:"percent"`
	Correlation int `json:"correlation,omitempty"`
}

// Block drops all traffic between the pods and the pods of the Peer role, in
// both directions: a partition.
type Block struct {
	Peer string    `json:"peer"`
	Mode BlockMode `json:"mode,omitempty"`
}

// BlockMode picks which of the peer's pods are cut off.
type BlockMode string

const (
	BlockAll BlockMode = "all" // every peer pod (the default)
	BlockOne BlockMode = "one" // one peer pod, picked at random
)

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
	case s.Network != nil:
		return "network"
	}
	return ""
}

func (s Step) count() int {
	n := 0
	for _, set := range []bool{s.Apply != "", s.Patch != nil, s.Delete != nil, s.Copy != nil, s.Restart != nil, s.Network != nil} {
		if set {
			n++
		}
	}
	return n
}

type templateData struct {
	Namespace string
	Roles     map[string]config.Workload
	Signals   map[string]string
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
	data := templateData{Namespace: t.Namespace, Roles: t.Roles(), Signals: t.Signals}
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
	known := func(id string) bool {
		return slices.ContainsFunc(cats, func(c protocol.Category) bool { return c.ID == id })
	}
	if !known(s.Answer.Category) {
		return fmt.Errorf("answer.category %q is not in the category list", s.Answer.Category)
	}
	for _, c := range s.Answer.AlsoAccept {
		switch {
		case !known(c):
			return fmt.Errorf("answer.also_accept %q is not in the category list", c)
		case c == s.Answer.Category:
			return fmt.Errorf("answer.also_accept repeats answer.category %q", c)
		case c == protocol.NoFault || s.Answer.Category == protocol.NoFault:
			return fmt.Errorf("answer.also_accept cannot mix %s with a fault category", protocol.NoFault)
		}
	}
	if s.Answer.Category != protocol.NoFault && len(s.Answer.Components) == 0 {
		return fmt.Errorf("answer.components is required unless the category is %s", protocol.NoFault)
	}
	for _, r := range s.Requires {
		if !s.target.HasCapability(r) {
			return fmt.Errorf("requires capability %q, which target %q does not declare", r, s.target.Name)
		}
	}
	if len(s.Checks) == 0 {
		return fmt.Errorf("checks: at least one is required, so `incidentbench verify` can prove the scenario leaves its evidence")
	}
	for _, c := range s.Checks {
		if err := c.validate(s.target); err != nil {
			return fmt.Errorf("check %q: %w", c.Name, err)
		}
	}
	for i, st := range s.Cleanup {
		// Cleanup runs after revert, so a fault there would outlive the run.
		if st.Network != nil {
			return fmt.Errorf("cleanup step %d: network steps belong in inject", i+1)
		}
	}
	for i, st := range append(append([]Step{}, s.Inject...), s.Cleanup...) {
		if st.count() != 1 {
			return fmt.Errorf("step %d: set exactly one of apply, patch, delete, copy, restart, network", i+1)
		}
		if st.Network != nil {
			if err := st.Network.validate(s.target); err != nil {
				return fmt.Errorf("step %d: network: %w", i+1, err)
			}
		}
		if st.Apply != "" {
			if err := s.checkManifest(st.Apply); err != nil {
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

func (n *NetworkStep) validate(t *config.Target) error {
	roles := t.Roles()
	switch {
	case t.NetworkAgent == nil:
		return fmt.Errorf("target %q sets no network_agent", t.Name)
	case (n.Loss == nil) == (n.Block == nil):
		return fmt.Errorf("set exactly one of loss or block")
	}
	if _, ok := roles[n.Role]; !ok {
		return fmt.Errorf("role %q is not a role of target %q", n.Role, t.Name)
	}
	if l := n.Loss; l != nil {
		if l.Percent < 1 || l.Percent > 100 {
			return fmt.Errorf("loss.percent is %d; want 1-100", l.Percent)
		}
		if l.Correlation < 0 || l.Correlation > 100 {
			return fmt.Errorf("loss.correlation is %d; want 0-100", l.Correlation)
		}
	}
	if b := n.Block; b != nil {
		if _, ok := roles[b.Peer]; !ok {
			return fmt.Errorf("block.peer %q is not a role of target %q", b.Peer, t.Name)
		}
		if b.Peer == n.Role {
			return fmt.Errorf("block.peer must differ from role")
		}
		switch b.Mode {
		case "": // defaulted here, so the runner never sees an empty mode
			b.Mode = BlockAll
		case BlockAll, BlockOne:
		default:
			return fmt.Errorf("block.mode is %q; want %s or %s", b.Mode, BlockAll, BlockOne)
		}
	}
	return nil
}

func (c Check) validate(t *config.Target) error {
	switch {
	case c.Name == "":
		return fmt.Errorf("name is required")
	case (c.Query == "") == (c.Log == nil):
		return fmt.Errorf("set exactly one of query or log")
	case c.Query != "" && c.Min == nil && c.Max == nil:
		return fmt.Errorf("a query check needs min, max or both")
	case c.Log != nil && c.Log.Contains == "":
		return fmt.Errorf("log.contains is required")
	case c.Log != nil:
		if _, ok := t.Roles()[c.Log.Role]; !ok {
			return fmt.Errorf("log.role %q is not a role of target %q", c.Log.Role, t.Name)
		}
	}
	return nil
}

// checkManifest renders an apply file and checks that every object names the
// target's namespace. Revert can only undo writes the scenario was allowed to
// make, and an applied object is there for contestants to find, so its
// manifest says where explicitly.
func (s *Scenario) checkManifest(name string) error {
	b, err := s.RenderFile(name)
	if err != nil {
		return err
	}
	objs, err := kube.ParseManifests(b)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	for _, o := range objs {
		if ns := o.GetNamespace(); ns != s.target.Namespace {
			return fmt.Errorf("%s: %s is in namespace %q; set namespace: \"{{ .Namespace }}\"", name, kube.RefOf(o), ns)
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
