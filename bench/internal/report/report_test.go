package report

import (
	"strings"
	"testing"

	"incidentbench/internal/record"
	"incidentbench/internal/scenario"
)

// A run recorded before its scenario accepted a second category is graded
// against the scenario's current answer key.
func TestReportRegradesAgainstCurrentAnswer(t *testing.T) {
	recs := []record.Record{{
		Scenario: "dns", Run: 1, Contestant: "agent", Status: record.StatusOK,
		ExpectedCategory: "dns_failure", ExpectedComponents: []string{"feature-store"},
		GotCategory: "service_discovery", GotComponent: "feature-store",
	}}
	s := &scenario.Scenario{ID: "dns", Answer: scenario.Answer{
		Category: "dns_failure", AlsoAccept: []string{"service_discovery"}, Components: []string{"feature-store"},
	}}
	s.Incident.Company, s.Incident.References = "X", []string{"https://example.com"}

	var b strings.Builder
	Write(&b, nil, recs, []*scenario.Scenario{s})
	out := b.String()
	if !strings.Contains(out, "| 1/1 |") || strings.Contains(out, "## Misses") {
		t.Errorf("want the run graded correct and no misses, got:\n%s", out)
	}
	if !strings.Contains(out, "`dns_failure` or `service_discovery`") {
		t.Errorf("want both accepted categories listed, got:\n%s", out)
	}
	if recs[0].Score.Correct {
		t.Error("Write changed the caller's records")
	}
}
