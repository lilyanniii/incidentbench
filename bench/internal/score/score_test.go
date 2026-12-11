package score

import (
	"context"
	"testing"
	"time"

	"incidentbench/internal/protocol"
	"incidentbench/internal/scenario"
)

func sc(cat string, comps ...string) *scenario.Scenario {
	return &scenario.Scenario{Answer: scenario.Answer{Category: cat, Components: comps, MechanismKeywords: []string{"dns"}}}
}

func alsoAccept(s *scenario.Scenario, cats ...string) *scenario.Scenario {
	s.Answer.AlsoAccept = cats
	return s
}

func diag(cat, comp string) *protocol.Diagnosis {
	return &protocol.Diagnosis{RootCause: protocol.RootCause{Category: cat, Component: comp, Description: "The DNS record is gone"}}
}

func TestGrade(t *testing.T) {
	w := protocol.Window{Start: time.Now().Add(-time.Hour), End: time.Now()}
	cases := []struct {
		name         string
		s            *scenario.Scenario
		d            *protocol.Diagnosis
		correct, cat bool
	}{
		{"exact", sc("dns_failure", "feature-store"), diag("dns_failure", "feature-store"), true, true},
		{"kind prefix and case", sc("dns_failure", "feature-store"), diag("dns_failure", "Service/Feature-Store"), true, true},
		{"wrong component", sc("dns_failure", "feature-store"), diag("dns_failure", "inference-api"), false, true},
		{"wrong category", sc("dns_failure", "feature-store"), diag("service_discovery", "feature-store"), false, false},
		{"substring is not a match", sc("dns_failure", "feature-store"), diag("dns_failure", "feature-store-db"), false, true},
		{"also accepted category", alsoAccept(sc("dns_failure", "feature-store"), "service_discovery"), diag("service_discovery", "feature-store"), true, true},
		{"also accepted category, wrong component", alsoAccept(sc("dns_failure", "feature-store"), "service_discovery"), diag("service_discovery", "inference-api"), false, true},
		{"no_fault ignores component", sc("no_fault"), diag("no_fault", ""), true, true},
		{"false positive", sc("no_fault"), diag("config_change", "x"), false, false},
	}
	for _, c := range cases {
		got := Grade(context.Background(), c.s, c.d, w, nil)
		if got.Correct != c.correct || got.CategoryCorrect != c.cat {
			t.Errorf("%s: correct=%v category=%v, want %v %v", c.name, got.Correct, got.CategoryCorrect, c.correct, c.cat)
		}
	}
}

func TestEvidenceQueriesAreChecked(t *testing.T) {
	d := diag("dns_failure", "feature-store")
	d.Evidence = []protocol.Evidence{
		{Type: "metric", Query: "up"},
		{Type: "metric", Query: "made_up_metric"},
		{Type: "log", Observation: "line"},
	}
	check := func(_ context.Context, q string, _, _ time.Time) bool { return q == "up" }
	got := Grade(context.Background(), sc("dns_failure", "feature-store"), d, protocol.Window{}, check)
	if got.MetricQueries != 2 || got.MetricQueriesValid != 1 || got.EvidenceCount != 3 || !got.MechanismHit {
		t.Errorf("got %+v", got)
	}
}
