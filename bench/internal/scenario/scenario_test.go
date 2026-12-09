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

// Chaos Mesh experiments and the events they emit would name the fault if they
// sat in the namespace contestants investigate.
func TestChaosObjectsStayOutOfTheTargetNamespace(t *testing.T) {
	found := 0
	for _, s := range load(t) {
		for _, st := range s.Inject {
			if st.Apply == "" {
				continue
			}
			b, err := s.RenderFile(st.Apply)
			if err != nil {
				t.Fatal(err)
			}
			objs, err := kube.ParseManifests(b)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range objs {
				if !strings.HasSuffix(o.GroupVersionKind().Group, "chaos-mesh.org") {
					continue
				}
				found++
				if o.GetNamespace() != "chaos-mesh" {
					t.Errorf("%s: %s is in namespace %q, want chaos-mesh", s.ID, kube.RefOf(o), o.GetNamespace())
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no Chaos Mesh objects found; the test checks nothing")
	}
}

// fixture writes a one-step scenario around the given checks and manifest
// namespace, and loads it against a small target.
func fixture(t *testing.T, chaosNS, namespace, checks string) error {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	write(t, filepath.Join(dir, "scenario.yaml"), `id: s
incident: {company: X, references: ["https://example.com"]}
trigger: {alertname: A, summary: s}
inject: [{apply: m.yaml}]
answer: {category: network_partition, components: [x]}
checks:
`+checks)
	write(t, filepath.Join(dir, "m.yaml"), "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m\n  namespace: "+namespace+"\n")
	tgt := &config.Target{
		Name: "t", Namespace: "inference", ChaosNamespace: chaosNS,
		Workloads: []config.Workload{{Name: "api", Role: "service", Labels: map[string]string{"app": "api"}}},
		Signals:   map[string]string{"error_ratio": "sum(errors)"},
	}
	cats := []protocol.Category{{ID: "network_partition"}, {ID: protocol.NoFault}}
	_, err := scenario.Load(dir, tgt, cats)
	return err
}

const okCheck = "  - {name: errors, query: '{{ .Signals.error_ratio }}', min: 0.5}\n"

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
		name, chaosNS, namespace, wantErr string
	}{
		{"target namespace", "chaos-mesh", "inference", ""},
		{"chaos namespace", "chaos-mesh", `"{{ .ChaosNamespace }}"`, ""},
		// Left out, the API server would put the object in the target's
		// namespace, where contestants look.
		{"no namespace", "chaos-mesh", `""`, "names no namespace"},
		{"other namespace", "chaos-mesh", "kube-system", `namespace "kube-system"`},
		{"chaos namespace unset", "", `"{{ .ChaosNamespace }}"`, "sets no chaos_namespace"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixture(t, c.chaosNS, c.namespace, okCheck), c.wantErr)
		})
	}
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
		{"unknown role", "  - {name: n, log: {role: dependency, contains: y}}\n", `log.role "dependency"`},
		{"unknown signal", "  - {name: n, query: '{{ .Signals.nope }}', min: 1}\n", "nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantErr(t, fixture(t, "", "inference", c.checks), c.wantErr)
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
