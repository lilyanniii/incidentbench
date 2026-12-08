package scenario_test

import (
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
