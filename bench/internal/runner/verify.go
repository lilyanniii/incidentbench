package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"incidentbench/internal/scenario"
)

// CheckStatus is the outcome of one verification check.
type CheckStatus string

const (
	Pass CheckStatus = "PASS"
	Fail CheckStatus = "FAIL"
)

type CheckResult struct {
	Name   string
	Status CheckStatus
	Detail string
}

// benchManager is the runner's own name. It must never appear as a field
// manager in the target's namespace, where a contestant would see it.
const benchManager = "incidentbench"

// Verify runs a scenario with no contestants and checks what it leaves behind:
// the scenario's own checks, leak checks every scenario must pass, and that
// the target recovers after the revert. The scenario is always reverted, and a
// failed revert is an error: the fault may still be in place.
func (r *Runner) Verify(ctx context.Context, s *scenario.Scenario, stable, recovery time.Duration) (out []CheckResult, err error) {
	r.logf("  waiting for a healthy baseline (%s stable)", stable)
	if err := r.WaitHealthy(ctx, r.Target.Health.Timeout.Or(10*time.Minute)+stable, stable); err != nil {
		return nil, fmt.Errorf("target never became healthy: %w", err)
	}

	undo, injectedAt, err := r.Inject(ctx, s)
	reverted := false
	revert := func() error {
		if reverted {
			return nil
		}
		reverted = true
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		return r.Revert(rctx, s, undo)
	}
	defer func() {
		if rerr := revert(); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revert: %w", rerr))
		}
	}()
	if err != nil {
		return nil, fmt.Errorf("inject: %w", err)
	}
	observe := r.observeFor(s)
	r.logf("  injected; letting the fault develop for %s", observe)
	if err := sleep(ctx, observe); err != nil {
		return nil, err
	}

	for _, c := range s.Checks {
		out = append(out, r.runCheck(ctx, c, injectedAt))
	}
	out = append(out, r.leakChecks(ctx)...)

	if err := revert(); err != nil {
		return out, fmt.Errorf("revert: %w", err)
	}
	start := time.Now()
	if err := r.WaitHealthy(ctx, recovery, r.Target.Health.StableFor.Or(30*time.Second)); err != nil {
		return append(out, CheckResult{"recovers after revert", Fail, fmt.Sprintf("not healthy within %s: %v", recovery, err)}), nil
	}
	return append(out, CheckResult{"recovers after revert", Pass,
		fmt.Sprintf("healthy and stable %s after revert", time.Since(start).Round(time.Second))}), nil
}

func (r *Runner) runCheck(ctx context.Context, c scenario.Check, since time.Time) CheckResult {
	if c.Log != nil {
		wl := r.Target.Roles()[c.Log.Role]
		logs, err := r.Kube.PodLogs(ctx, wl.Selector(), since, c.Log.Previous)
		if err != nil {
			return CheckResult{c.Name, Fail, "reading logs: " + err.Error()}
		}
		which := "logs since injection"
		if c.Log.Previous {
			which = "previous-container logs"
		}
		if !strings.Contains(logs, c.Log.Contains) {
			return CheckResult{c.Name, Fail, fmt.Sprintf("%q not in %s %s", c.Log.Contains, wl.Name, which)}
		}
		return CheckResult{c.Name, Pass, fmt.Sprintf("%q in %s %s", c.Log.Contains, wl.Name, which)}
	}
	v, ok, err := r.Prom.Scalar(ctx, c.Query, time.Now())
	switch {
	case err != nil:
		return CheckResult{c.Name, Fail, err.Error()}
	case !ok:
		return CheckResult{c.Name, Fail, "query returned no data"}
	}
	in, detail := within(v, c.Min, c.Max)
	if !in {
		return CheckResult{c.Name, Fail, detail}
	}
	return CheckResult{c.Name, Pass, detail}
}

// leakChecks look at the target's namespace the way a contestant would and
// fail if it names the bench or a fault-injection tool.
func (r *Runner) leakChecks(ctx context.Context) []CheckResult {
	var out []CheckResult

	managers, err := r.Kube.FieldManagers(ctx)
	if err != nil {
		out = append(out, CheckResult{"no bench field managers", Fail, err.Error()})
	} else {
		var bad []string
		for _, m := range managers {
			if strings.Contains(m, benchManager) {
				bad = append(bad, m)
			}
		}
		if len(bad) > 0 {
			out = append(out, CheckResult{"no bench field managers", Fail, strings.Join(first(bad, 3), "; ")})
		} else {
			out = append(out, CheckResult{"no bench field managers", Pass, fmt.Sprintf("%d managers in %s, none named %s", len(managers), r.Target.Namespace, benchManager)})
		}
	}

	// The workloads contestants investigate are core and apps objects, and
	// those are what Kubernetes' own controllers emit Events about. An Event
	// about any other kind comes from an extension, such as a fault tool's
	// custom resource: Chaos Mesh's PodNetworkChaos Events named the fault and
	// its onset here.
	const name = "no events about objects outside core and apps"
	events, err := r.Kube.EventObjects(ctx)
	if err != nil {
		return append(out, CheckResult{name, Fail, err.Error()})
	}
	var foreign []string
	for _, e := range events {
		if g := apiGroup(e.APIVersion); g != "" && g != "apps" {
			foreign = append(foreign, e.APIVersion+" "+e.String())
		}
	}
	if len(foreign) > 0 {
		return append(out, CheckResult{name, Fail, fmt.Sprintf("%d, e.g. %s", len(foreign), strings.Join(first(foreign, 3), "; "))})
	}
	return append(out, CheckResult{name, Pass, fmt.Sprintf("%d events in %s", len(events), r.Target.Namespace)})
}

func apiGroup(apiVersion string) string {
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		return apiVersion[:i]
	}
	return "" // the core group, e.g. "v1"
}

func first(s []string, n int) []string {
	if len(s) > n {
		return append(s[:n:n], fmt.Sprintf("and %d more", len(s)-n))
	}
	return s
}

// within reports whether v lies within the optional bounds, with a detail
// such as "0.094 (min 0.03)".
func within(v float64, min, max *float64) (bool, string) {
	var bounds []string
	ok := true
	if min != nil {
		bounds = append(bounds, fmt.Sprintf("min %.3g", *min))
		ok = ok && v >= *min
	}
	if max != nil {
		bounds = append(bounds, fmt.Sprintf("max %.3g", *max))
		ok = ok && v <= *max
	}
	return ok, fmt.Sprintf("%.3g (%s)", v, strings.Join(bounds, ", "))
}
