package scenario_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"incidentbench/internal/config"
	"incidentbench/internal/kube"
	"incidentbench/internal/protocol"
	"incidentbench/internal/scenario"
)

// The repo's own scenarios must all load and render against the reference target.
func load(t *testing.T) []*scenario.Scenario {
	t.Helper()
	tgt, err := config.LoadTarget("../../../target/target.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cats, err := protocol.LoadCategories("../../../protocol/categories.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ss, err := scenario.LoadAll("../../../scenarios", tgt, cats)
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

func TestRepoScenariosLoad(t *testing.T) {
	ss := load(t)
	if len(ss) < 9 {
		t.Fatalf("expected at least 9 scenarios, got %d", len(ss))
	}
	for _, s := range ss {
		if !strings.HasPrefix(s.Incident.References[0], "https://") {
			t.Errorf("%s: reference must be an https URL", s.ID)
		}
		for _, st := range s.Inject {
			if st.Apply != "" {
				b, err := s.RenderFile(st.Apply)
				if err != nil {
					t.Fatalf("%s: %v", s.ID, err)
				}
				objs, err := kube.ParseManifests(b)
				if err != nil || len(objs) == 0 {
					t.Fatalf("%s: %s does not parse into objects: %v", s.ID, st.Apply, err)
				}
			}
		}
	}
}

func TestTemplatesUseTargetNames(t *testing.T) {
	for _, s := range load(t) {
		if s.ID != "reddit-2023-selector-label-mismatch" {
			continue
		}
		b, err := s.RenderFile(s.Inject[0].Patch.File)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		for _, want := range []string{"app: null", `app.kubernetes.io/name: "feature-store"`} {
			if !strings.Contains(got, want) {
				t.Errorf("rendered selector patch missing %q:\n%s", want, got)
			}
		}
		if s.Inject[0].Patch.Name != "feature-store" {
			t.Errorf("patch target = %q", s.Inject[0].Patch.Name)
		}
		return
	}
	t.Fatal("selector scenario not found")
}

// fixture writes a scenario with the given inject steps and checks, plus a
// ConfigMap manifest m.yaml in the given namespace, and loads it against a
// small target that has a network agent.
func fixture(t *testing.T, inject, namespace, checks string) error {
	t.Helper()
	return fixtureWithAnswer(t, inject, namespace, checks, "{category: network_partition, components: [x]}")
}

func fixtureWithAnswer(t *testing.T, inject, namespace, checks, answer string) error {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	write(t, filepath.Join(dir, "scenario.yaml"), `id: s
incident: {company: X, references: ["https://example.com"]}
trigger: {alertname: A, summary: s}
inject: `+inject+`
answer: `+answer+`
checks:
`+checks)
	write(t, filepath.Join(dir, "m.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m\n  namespace: "+namespace+"\n")
	tgt := &config.Target{
		Name: "t", Namespace: "inference",
		NetworkAgent: &config.NetworkAgent{Namespace: "agent", Labels: map[string]string{"app": "netfault"}},
		Workloads: []config.Workload{
			{Name: "api", Role: "service", Labels: map[string]string{"app": "api"}},
			{Name: "db", Role: "dependency", Labels: map[string]string{"app": "db"}},
		},
		Signals: map[string]string{"error_ratio": "sum(errors)"},
	}
	cats := []protocol.Category{{ID: "network_partition"}, {ID: "network_degradation"}, {ID: protocol.NoFault}}
	_, err := scenario.Load(dir, tgt, cats)
	return err
}

const (
	okCheck = "  - {name: errors, query: '{{ .Signals.error_ratio }}', min: 0.5}\n"
	applyM  = "[{apply: m.yaml}]"
)

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

func TestManifestNamespacesAreChecked(t *testing.T) {
	for _, c := range []struct {
		name, namespace, wantErr string
	}{
		{"target namespace", "inference", ""},
		{"templated target namespace", `"{{ .Namespace }}"`, ""},
		// Left out, the API server would pick the namespace instead of the scenario.
		{"no namespace", `""`, `namespace ""`},
		{"other namespace", "kube-system", `namespace "kube-system"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixture(t, applyM, c.namespace, okCheck), c.wantErr)
		})
	}
}

func TestNetworkStepsAreValidated(t *testing.T) {
	for _, c := range []struct{ name, inject, wantErr string }{
		{"loss", "[{network: {role: dependency, loss: {percent: 35, correlation: 25}}}]", ""},
		{"loss without correlation", "[{network: {role: dependency, loss: {percent: 10}}}]", ""},
		{"block all", "[{network: {role: dependency, block: {peer: service, mode: all}}}]", ""},
		{"block one", "[{network: {role: dependency, block: {peer: service, mode: one}}}]", ""},
		{"block, mode left out", "[{network: {role: dependency, block: {peer: service}}}]", ""},
		{"neither loss nor block", "[{network: {role: dependency}}]", "exactly one of loss or block"},
		{"both loss and block", "[{network: {role: dependency, loss: {percent: 5}, block: {peer: service}}}]", "exactly one of loss or block"},
		{"unknown role", "[{network: {role: cache, loss: {percent: 5}}}]", `role "cache"`},
		{"unknown peer", "[{network: {role: dependency, block: {peer: cache}}}]", `block.peer "cache"`},
		{"peer is the role", "[{network: {role: dependency, block: {peer: dependency}}}]", "must differ"},
		{"percent 0", "[{network: {role: dependency, loss: {percent: 0}}}]", "loss.percent is 0"},
		{"percent over 100", "[{network: {role: dependency, loss: {percent: 101}}}]", "loss.percent is 101"},
		{"correlation over 100", "[{network: {role: dependency, loss: {percent: 5, correlation: 101}}}]", "loss.correlation is 101"},
		{"unknown mode", "[{network: {role: dependency, block: {peer: service, mode: some}}}]", `block.mode is "some"`},
		{"unknown field", "[{network: {role: dependency, loss: {percent: 5, jitter: 3}}}]", "jitter"},
		{"network and apply in one step", "[{apply: m.yaml, network: {role: dependency, loss: {percent: 5}}}]", "set exactly one of"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixture(t, c.inject, "inference", okCheck), c.wantErr)
		})
	}
}

// Cleanup runs after revert, so a network fault there would outlive the run.
func TestNetworkStepsAreNotAllowedInCleanup(t *testing.T) {
	err := fixture(t, applyM+"\ncleanup: [{network: {role: dependency, loss: {percent: 5}}}]", "inference", okCheck)
	wantErr(t, err, "network steps belong in inject")
}

func TestNetworkStepsNeedANetworkAgent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	write(t, filepath.Join(dir, "scenario.yaml"), `id: s
incident: {company: X, references: ["https://example.com"]}
trigger: {alertname: A, summary: s}
inject: [{network: {role: service, loss: {percent: 5}}}]
answer: {category: network_partition, components: [x]}
checks: [{name: l, log: {role: service, contains: x}}]
`)
	tgt := &config.Target{Name: "t", Namespace: "inference",
		Workloads: []config.Workload{{Name: "api", Role: "service", Labels: map[string]string{"app": "api"}}}}
	_, err := scenario.Load(dir, tgt, []protocol.Category{{ID: "network_partition"}})
	wantErr(t, err, "sets no network_agent")
}

func TestChecksAreValidated(t *testing.T) {
	for _, c := range []struct{ name, checks, wantErr string }{
		{"query with bounds", okCheck, ""},
		{"log check", "  - {name: l, log: {role: service, contains: boom}}\n", ""},
		{"none", "", "at least one is required"},
		{"no name", "  - {query: x, min: 1}\n", "name is required"},
		{"neither query nor log", "  - {name: n}\n", "exactly one of query or log"},
		{"both query and log", "  - {name: n, query: x, min: 1, log: {role: service, contains: y}}\n", "exactly one of query or log"},
		{"query without bounds", "  - {name: n, query: x}\n", "needs min, max or both"},
		{"unknown role", "  - {name: n, log: {role: cache, contains: y}}\n", `log.role "cache"`},
		{"unknown signal", "  - {name: n, query: '{{ .Signals.nope }}', min: 1}\n", "nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixture(t, applyM, "inference", c.checks), c.wantErr)
		})
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAlsoAcceptIsValidated(t *testing.T) {
	for _, c := range []struct{ name, answer, wantErr string }{
		{"another fault category", "{category: network_partition, also_accept: [network_degradation], components: [x]}", ""},
		{"unknown category", "{category: network_partition, also_accept: [nope], components: [x]}", `also_accept "nope"`},
		{"repeats the category", "{category: network_partition, also_accept: [network_partition], components: [x]}", "repeats"},
		{"no_fault on a fault", "{category: network_partition, also_accept: [no_fault], components: [x]}", "cannot mix"},
		{"a fault on no_fault", "{category: no_fault, also_accept: [network_partition]}", "cannot mix"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixtureWithAnswer(t, applyM, "inference", okCheck, c.answer), c.wantErr)
		})
	}
}
