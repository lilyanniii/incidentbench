// Package report turns results.jsonl into a Markdown report.
package report

import (
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"

	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
	"incidentbench/internal/scenario"
)

type cell struct{ correct, total int }

// Write renders the report. scenarios may be nil (titles are then omitted).
func Write(w io.Writer, meta *record.Meta, recs []record.Record, scenarios []*scenario.Scenario) {
	byID := map[string]*scenario.Scenario{}
	for _, s := range scenarios {
		byID[s.ID] = s
	}
	// Grade pass/fail against the scenarios' current answer keys, so a
	// corrected key applies to runs recorded before the correction.
	recs = slices.Clone(recs)
	for i, r := range recs {
		if sc := byID[r.Scenario]; sc != nil && r.Status == record.StatusOK {
			recs[i].Score.Regrade(sc.Answer, r.GotCategory, r.GotComponent)
		}
	}
	var contestants, scens []string
	seenC, seenS := map[string]bool{}, map[string]bool{}
	for _, r := range recs {
		if !seenC[r.Contestant] {
			seenC[r.Contestant] = true
			contestants = append(contestants, r.Contestant)
		}
		if !seenS[r.Scenario] {
			seenS[r.Scenario] = true
			scens = append(scens, r.Scenario)
		}
	}
	sort.Strings(scens)

	fmt.Fprintf(w, "# IncidentBench results\n\n")
	if meta != nil {
		fmt.Fprintf(w, "Target `%s` · %d run(s) per scenario · started %s · protocol v%s\n\n",
			meta.Target, meta.Runs, meta.StartedAt.Format("2006-01-02 15:04 UTC"), meta.Protocol)
		if meta.Aborted != "" {
			fmt.Fprintf(w, "> **Run aborted:** %s. Results below are partial.\n\n", meta.Aborted)
		}
	}
	fmt.Fprintf(w, "A run is **correct** when the contestant picks the right root-cause category *and* names the right component. ")
	fmt.Fprintf(w, "Harness errors (the bench failed, not the agent) are excluded from accuracy.\n\n")

	// ---- leaderboard ----
	fmt.Fprintf(w, "## Leaderboard\n\n")
	fmt.Fprintf(w, "| Contestant | Correct | Category right | Mechanism named | Valid cited queries | Median time | Failed to answer | Cost |\n")
	fmt.Fprintf(w, "|---|---|---|---|---|---|---|---|\n")
	type row struct {
		name string
		acc  float64
		line string
	}
	var rows []row
	for _, c := range contestants {
		var n, correct, cat, mech, q, qv, failed int
		var cost float64
		var hasCost bool
		var durs []float64
		for _, r := range recs {
			if r.Contestant != c || r.Status == record.StatusHarnessError {
				continue
			}
			n++
			if r.Status != record.StatusOK {
				failed++
			}
			if r.Score.Correct {
				correct++
			}
			if r.Score.CategoryCorrect {
				cat++
			}
			if r.Score.MechanismHit {
				mech++
			}
			q += r.Score.MetricQueries
			qv += r.Score.MetricQueriesValid
			durs = append(durs, r.DurationSec)
			if r.Usage != nil && r.Usage.CostUSD > 0 {
				cost += r.Usage.CostUSD
				hasCost = true
			}
		}
		costStr := "—"
		if hasCost {
			costStr = fmt.Sprintf("$%.2f", cost)
		}
		qStr := "—"
		if q > 0 {
			qStr = fmt.Sprintf("%d/%d", qv, q)
		}
		rows = append(rows, row{c, ratio(correct, n), fmt.Sprintf("| %s | **%s** | %s | %s | %s | %s | %d | %s |\n",
			c, pct(correct, n), pct(cat, n), pct(mech, n), qStr, secs(median(durs)), failed, costStr)})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].acc > rows[j].acc })
	for _, r := range rows {
		fmt.Fprint(w, r.line)
	}

	// ---- matrix ----
	fmt.Fprintf(w, "\n## By scenario\n\n| Scenario | Real incident | Expected |")
	for _, c := range contestants {
		fmt.Fprintf(w, " %s |", c)
	}
	fmt.Fprintf(w, "\n|---|---|---|")
	for range contestants {
		fmt.Fprintf(w, "---|")
	}
	fmt.Fprintln(w)
	for _, s := range scens {
		inc, expected := "", ""
		if sc := byID[s]; sc != nil {
			inc = fmt.Sprintf("[%s %s](%s)", sc.Incident.Company, sc.Incident.Date, sc.Incident.References[0])
			if sc.Answer.Category == protocol.NoFault {
				inc = "control (no fault)"
			}
			expected = "`" + strings.Join(append([]string{sc.Answer.Category}, sc.Answer.AlsoAccept...), "` or `") + "`"
		}
		fmt.Fprintf(w, "| `%s` | %s | %s |", s, inc, expected)
		for _, c := range contestants {
			var cl cell
			harness := 0
			for _, r := range recs {
				if r.Scenario != s || r.Contestant != c {
					continue
				}
				if r.Status == record.StatusHarnessError {
					harness++
					continue
				}
				cl.total++
				if r.Score.Correct {
					cl.correct++
				}
			}
			mark := fmt.Sprintf("%d/%d", cl.correct, cl.total)
			if cl.total == 0 && harness > 0 {
				mark = "harness error"
			}
			fmt.Fprintf(w, " %s |", mark)
		}
		fmt.Fprintln(w)
	}

	// ---- misses ----
	var misses []record.Record
	for _, r := range recs {
		if r.Status != record.StatusHarnessError && !r.Score.Correct {
			misses = append(misses, r)
		}
	}
	if len(misses) > 0 {
		fmt.Fprintf(w, "\n## Misses\n\nWhat each contestant said when it was wrong. Full diagnoses are in `runs/<scenario>-r<run>/`.\n\n")
		fmt.Fprintf(w, "| Scenario | Run | Contestant | Expected | Got | Summary |\n|---|---|---|---|---|---|\n")
		for _, r := range misses {
			got := r.GotCategory + " / " + r.GotComponent
			if r.Status != record.StatusOK {
				got = "_" + string(r.Status) + "_: " + oneLine(r.Error, 80)
			}
			fmt.Fprintf(w, "| `%s` | %d | %s | %s / %s | %s | %s |\n", r.Scenario, r.Run, r.Contestant,
				r.ExpectedCategory, strings.Join(r.ExpectedComponents, " or "), got, oneLine(r.Summary, 140))
		}
	}

	var harness []record.Record
	for _, r := range recs {
		if r.Status == record.StatusHarnessError {
			harness = append(harness, r)
		}
	}
	if len(harness) > 0 {
		fmt.Fprintf(w, "\n## Harness errors\n\n")
		for _, r := range harness {
			fmt.Fprintf(w, "- `%s` run %d (%s): %s\n", r.Scenario, r.Run, r.Contestant, oneLine(r.Error, 200))
		}
	}

	fmt.Fprintf(w, "\n## Read this before quoting the numbers\n\n")
	fmt.Fprintf(w, "- Each scenario reproduces the *mechanism* of a public outage on a small simulated workload, not the outage itself. See each scenario's `fidelity` note.\n")
	fmt.Fprintf(w, "- With few runs per scenario, one flip changes a cell a lot. Report N alongside any percentage.\n")
	fmt.Fprintf(w, "- \"Valid cited queries\" only checks that a cited PromQL query returns data over the window, not that it supports the conclusion.\n")
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func pct(a, b int) string {
	if b == 0 {
		return "—"
	}
	return fmt.Sprintf("%d/%d (%.0f%%)", a, b, 100*ratio(a, b))
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func secs(v float64) string {
	if math.IsNaN(v) {
		return "—"
	}
	return fmt.Sprintf("%.0fs", v)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
