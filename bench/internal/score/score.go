// Package score compares a diagnosis with a scenario's ground truth.
//
// Pass/fail is deliberately mechanical: the contestant picks a category from a
// fixed list and names the component at fault. No LLM judge, so the same
// answer always gets the same score and anyone can audit why.
package score

import (
	"context"
	"strings"
	"time"

	"incidentbench/internal/protocol"
	"incidentbench/internal/scenario"
)

type Score struct {
	Correct          bool `json:"correct"` // category and component both right
	CategoryCorrect  bool `json:"category_correct"`
	ComponentCorrect bool `json:"component_correct"`
	// MechanismHit: the description mentions one of the scenario's mechanism
	// keywords (e.g. "regex"). Informational only.
	MechanismHit bool `json:"mechanism_hit"`

	EvidenceCount int `json:"evidence_count"`
	// Metric evidence items that cite a PromQL query, and how many of those
	// queries return data over the incident window when the runner re-runs them.
	MetricQueries      int `json:"metric_queries"`
	MetricQueriesValid int `json:"metric_queries_valid"`
}

// QueryChecker re-runs a cited PromQL query; true if it returns any samples.
type QueryChecker func(ctx context.Context, query string, start, end time.Time) bool

func Grade(ctx context.Context, s *scenario.Scenario, d *protocol.Diagnosis, w protocol.Window, check QueryChecker) Score {
	var sc Score
	if d == nil {
		return sc
	}
	sc.CategoryCorrect = d.RootCause.Category == s.Answer.Category
	if s.Answer.Category == protocol.NoFault {
		sc.ComponentCorrect = sc.CategoryCorrect
	} else {
		got := normalize(d.RootCause.Component)
		for _, want := range s.Answer.Components {
			if got != "" && got == normalize(want) {
				sc.ComponentCorrect = true
			}
		}
	}
	sc.Correct = sc.CategoryCorrect && sc.ComponentCorrect

	text := strings.ToLower(d.RootCause.Description + " " + d.Summary)
	for _, k := range s.Answer.MechanismKeywords {
		if strings.Contains(text, strings.ToLower(k)) {
			sc.MechanismHit = true
		}
	}

	sc.EvidenceCount = len(d.Evidence)
	for _, e := range d.Evidence {
		if strings.TrimSpace(e.Query) == "" || e.Type != "metric" {
			continue
		}
		sc.MetricQueries++
		if check != nil && check(ctx, e.Query, w.Start, w.End) {
			sc.MetricQueriesValid++
		}
	}
	return sc
}

// normalize lets "Deployment/feature-store", "bench-target/feature-store" and
// "feature-store" all match "feature-store".
func normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return s
}
