// Package runner drives a benchmark: for each run and scenario it waits for a
// healthy baseline, injects the fault, lets it develop, asks every contestant
// to investigate the same live incident in parallel, reverts the fault, and
// scores the answers.
//
// Contestants share one injection per (scenario, run). They are read-only, so
// they cannot disturb each other, and every contestant sees exactly the same
// incident data, which makes the comparison fair and halves cluster time.
package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"incidentbench/internal/config"
	"incidentbench/internal/contestant"
	"incidentbench/internal/kube"
	"incidentbench/internal/prom"
	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
	"incidentbench/internal/scenario"
	"incidentbench/internal/score"
)

type Options struct {
	Runs int
	// PreWindow: how much healthy time before injection the incident window
	// includes. The target must be healthy this long before every injection,
	// so the baseline a contestant sees is clean.
	PreWindow          time.Duration
	Observe            time.Duration // overrides each scenario's observe time when set
	InvestigateTimeout time.Duration // overrides each scenario's timeout when set
	Out                io.Writer     // progress log
}

type Runner struct {
	Target      *config.Target
	Kube        *kube.Client
	Prom        *prom.Client
	Categories  []protocol.Category
	Contestants []contestant.Contestant
	Opts        Options
}

func (r *Runner) logf(format string, a ...any) {
	fmt.Fprintf(r.Opts.Out, "%s  %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
}

// Run executes the benchmark and writes results into dir.
func (r *Runner) Run(ctx context.Context, scenarios []*scenario.Scenario, dir string) (*record.Meta, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	meta := &record.Meta{
		StartedAt: time.Now().UTC(), Target: r.Target.Name, Runs: r.Opts.Runs,
		PreWindow: r.Opts.PreWindow.String(), Protocol: protocol.Version,
	}
	for _, c := range r.Contestants {
		meta.Contestants = append(meta.Contestants, c.Name())
	}
	for _, s := range scenarios {
		meta.Scenarios = append(meta.Scenarios, s.ID)
	}
	if err := record.WriteJSON(filepath.Join(dir, "meta.json"), meta); err != nil {
		return nil, err
	}
	w, err := record.NewWriter(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return nil, err
	}
	defer w.Close()

	total := r.Opts.Runs * len(scenarios)
	n := 0
	for run := 1; run <= r.Opts.Runs; run++ {
		for _, s := range scenarios {
			n++
			if ctx.Err() != nil {
				meta.Aborted = errInterrupted.Error()
				break
			}
			r.logf("[%d/%d] %s (run %d): %s", n, total, s.ID, run, s.Incident.Name)
			err := r.runOne(ctx, s, run, filepath.Join(dir, "runs", fmt.Sprintf("%s-r%d", s.ID, run)), w)
			switch {
			case err != nil:
				// Only harness failures that leave the cluster in doubt get here.
				meta.Aborted = err.Error()
			case ctx.Err() != nil:
				// Whatever phase the interrupt hit, the run is partial.
				meta.Aborted = errInterrupted.Error()
			}
			if meta.Aborted != "" {
				r.logf("ABORT: %s", meta.Aborted)
				break
			}
		}
		if meta.Aborted != "" {
			break
		}
	}
	meta.FinishedAt = time.Now().UTC()
	return meta, record.WriteJSON(filepath.Join(dir, "meta.json"), meta)
}

// errInterrupted aborts a run the operator stopped.
var errInterrupted = errors.New("interrupted")

func (r *Runner) runOne(ctx context.Context, s *scenario.Scenario, run int, dir string, w *record.Writer) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	base := record.Record{
		Scenario: s.ID, Run: run, ExpectedCategory: s.Answer.Category, ExpectedComponents: s.Answer.Components,
	}
	// harnessFail records the attempt for every contestant, so a harness
	// failure shows up in the report instead of shrinking its denominators.
	harnessFail := func(msg string) error {
		for _, c := range r.Contestants {
			rec := base
			rec.Contestant, rec.Status, rec.Error = c.Name(), record.StatusHarnessError, msg
			if err := w.Write(rec); err != nil {
				return err
			}
		}
		return nil
	}

	stable := r.Target.Health.StableFor.Or(30 * time.Second)
	if r.Opts.PreWindow > stable {
		stable = r.Opts.PreWindow
	}
	r.logf("  waiting for a healthy baseline (%s stable)", stable)
	if err := r.WaitHealthy(ctx, r.Target.Health.Timeout.Or(10*time.Minute)+stable, stable); err != nil {
		return errors.Join(fmt.Errorf("target never became healthy: %w", err),
			harnessFail("target not healthy before injection: "+err.Error()))
	}

	undo, injectedAt, err := r.Inject(ctx, s)
	// From here on, always revert, even if interrupted: use a fresh context.
	// A failed revert may leave the fault in place, so it aborts the run.
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if rerr := r.Revert(rctx, s, undo); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revert: %w", rerr))
		}
	}()
	if err != nil {
		return harnessFail("inject: " + err.Error())
	}
	r.logf("  injected at %s", injectedAt.Local().Format("15:04:05"))
	if err := record.WriteJSON(filepath.Join(dir, "inject.json"), map[string]any{"injected_at": injectedAt, "steps": s.Inject}); err != nil {
		return err
	}

	observe := r.observeFor(s)
	r.logf("  letting the fault develop for %s", observe)
	if err := sleep(ctx, observe); err != nil {
		return harnessFail("interrupted")
	}

	timeout := s.Timing.InvestigateTimeout.Or(10 * time.Minute)
	if r.Opts.InvestigateTimeout > 0 {
		timeout = r.Opts.InvestigateTimeout
	}
	now := time.Now().UTC()
	req := r.BuildRequest(s.Trigger, injectedAt.Add(-r.Opts.PreWindow), now, now.Add(timeout))
	if err := record.WriteJSON(filepath.Join(dir, "request.json"), req); err != nil {
		return err
	}

	r.logf("  asking %d contestant(s), %s limit", len(r.Contestants), timeout)
	results := r.investigateAll(ctx, req, timeout, dir)

	for i, c := range r.Contestants {
		res := results[i]
		rec := base
		rec.Contestant, rec.IncidentID = c.Name(), req.IncidentID
		rec.Status, rec.Error, rec.DurationSec = res.Status, res.Error, res.Duration.Seconds()
		rec.InjectedAt, rec.WindowStart, rec.WindowEnd = injectedAt, req.Window.Start, req.Window.End
		if d := res.Diagnosis; d != nil {
			rec.GotCategory, rec.GotComponent, rec.Confidence = d.RootCause.Category, d.RootCause.Component, d.Confidence
			rec.Summary, rec.Usage = d.Summary, d.Usage
			if res.Status == record.StatusOK {
				rec.Score = score.Grade(ctx, s, d, req.Window, r.checkQuery)
			}
		}
		if len(res.Raw) > 0 {
			if err := os.WriteFile(filepath.Join(dir, c.Name()+".diagnosis.json"), res.Raw, 0o644); err != nil {
				return err
			}
		}
		verdict := "WRONG"
		if rec.Score.Correct {
			verdict = "CORRECT"
		}
		if res.Status != record.StatusOK {
			verdict = string(res.Status)
		}
		r.logf("  %-20s %-8s %s/%s (%.0fs)", c.Name(), verdict, rec.GotCategory, rec.GotComponent, rec.DurationSec)
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	return nil
}

// observeFor is how long the fault runs before anyone looks at it.
func (r *Runner) observeFor(s *scenario.Scenario) time.Duration {
	if r.Opts.Observe > 0 {
		return r.Opts.Observe
	}
	return s.Timing.Observe.Or(3 * time.Minute)
}

func (r *Runner) investigateAll(ctx context.Context, req protocol.Request, timeout time.Duration, dir string) []contestant.Result {
	results := make([]contestant.Result, len(r.Contestants))
	var wg sync.WaitGroup
	for i, c := range r.Contestants {
		wg.Add(1)
		go func(i int, c contestant.Contestant) {
			defer wg.Done()
			logf, err := os.Create(filepath.Join(dir, c.Name()+".log"))
			var log io.Writer = io.Discard
			if err == nil {
				defer logf.Close()
				log = logf
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			res := c.Investigate(cctx, req, log)
			if ctx.Err() != nil {
				// The operator stopped the run before this contestant answered.
				res = contestant.Result{Status: record.StatusHarnessError, Error: "interrupted", Duration: res.Duration}
			}
			results[i] = res
		}(i, c)
	}
	wg.Wait()
	return results
}

func (r *Runner) checkQuery(ctx context.Context, q string, start, end time.Time) bool {
	qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, samples, err := r.Prom.RangeSamples(qctx, q, start, end, 15*time.Second)
	return err == nil && samples > 0
}

// BuildRequest assembles what a contestant receives. It carries nothing that
// identifies the scenario.
func (r *Runner) BuildRequest(t scenario.Trigger, start, end, deadline time.Time) protocol.Request {
	env := protocol.Environment{
		KubeContext: r.Target.KubeContext, Namespace: r.Target.Namespace,
		PrometheusURL: r.Target.PrometheusURL, Description: r.Target.Description,
	}
	for _, wl := range r.Target.Workloads {
		if !wl.Hidden {
			env.Workloads = append(env.Workloads, protocol.Workload{Kind: wl.Kind, Name: wl.Name, Role: wl.Role, Selector: wl.Selector()})
		}
	}
	return protocol.Request{
		ProtocolVersion: protocol.Version,
		IncidentID:      "inc-" + randomHex(6),
		Window:          protocol.Window{Start: start.UTC().Truncate(time.Second), End: end.UTC().Truncate(time.Second)},
		Trigger: protocol.Trigger{
			Alertname: t.Alertname, Severity: t.Severity, Summary: t.Summary, Labels: t.Labels, FiredAt: end.UTC().Truncate(time.Second),
		},
		Environment: env,
		Categories:  r.Categories,
		Deadline:    deadline.UTC().Truncate(time.Second),
	}
}

// ---------- inject / revert ----------

// Undo is what Revert needs to put back everything a scenario's inject steps
// changed. Object steps are undone by restoring snapshots taken before
// injection. Network steps change no object, so they are undone by clearing
// network faults from every current pod of the roles they faulted; a pod
// replaced in the meantime has a fresh network namespace and nothing to clear.
type Undo struct {
	Snapshots    []kube.Snapshot
	NetworkRoles []string
}

// plan lists what Inject must record so Revert can undo every inject step:
// the objects to snapshot and the roles whose network to clear.
// TestEveryStepKindHasAnUndo keeps it in step with scenario.Step.
func plan(s *scenario.Scenario) (refs []kube.Ref, roles []string, err error) {
	for _, st := range s.Inject {
		switch {
		case st.Apply != "":
			b, err := s.RenderFile(st.Apply)
			if err != nil {
				return nil, nil, err
			}
			objs, err := kube.ParseManifests(b)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", st.Apply, err)
			}
			for _, o := range objs {
				refs = append(refs, kube.RefOf(o))
			}
		case st.Patch != nil:
			refs = append(refs, toRef(st.Patch.ObjRef))
		case st.Delete != nil:
			refs = append(refs, toRef(*st.Delete))
		case st.Copy != nil:
			refs = append(refs, toRef(st.Copy.To))
		case st.Restart != nil:
			refs = append(refs, toRef(*st.Restart))
		case st.Network != nil:
			if !slices.Contains(roles, st.Network.Role) {
				roles = append(roles, st.Network.Role)
			}
		default:
			// A step with no undo leaves its fault for every later scenario.
			return nil, nil, fmt.Errorf("plan: step kind %q has no undo", st.Kind())
		}
	}
	return refs, roles, nil
}

func toRef(o scenario.ObjRef) kube.Ref {
	return kube.Ref{APIVersion: o.APIVersion, Kind: o.Kind, Name: o.Name}
}

// Inject records how to undo the scenario, then runs its inject steps. On a
// failed step it still returns the full undo, so the caller can revert.
func (r *Runner) Inject(ctx context.Context, s *scenario.Scenario) (Undo, time.Time, error) {
	refs, roles, err := plan(s)
	if err != nil {
		return Undo{}, time.Time{}, err
	}
	snaps, err := r.Kube.Snapshot(ctx, refs)
	if err != nil {
		return Undo{}, time.Time{}, err
	}
	undo := Undo{Snapshots: snaps, NetworkRoles: roles}
	at := time.Now().UTC()
	return undo, at, r.runSteps(ctx, s, s.Inject)
}

// Revert clears network faults, restores snapshots, runs cleanup steps, and
// kicks pods stuck in CrashLoopBackOff so they don't sit out the kubelet's
// exponential backoff. It keeps going after a failure and returns every error.
func (r *Runner) Revert(ctx context.Context, s *scenario.Scenario, undo Undo) error {
	var errs []error
	for _, role := range undo.NetworkRoles {
		if err := r.clearNetwork(ctx, role); err != nil {
			errs = append(errs, err)
		}
	}
	if err := r.Kube.Restore(ctx, undo.Snapshots); err != nil {
		errs = append(errs, err)
	}
	if err := r.runSteps(ctx, s, s.Cleanup); err != nil {
		errs = append(errs, err)
	}
	for _, wl := range r.Target.Workloads {
		pods, err := r.Kube.CrashLoopingPods(ctx, wl.Selector())
		if err == nil && len(pods) > 0 {
			errs = append(errs, r.Kube.DeletePods(ctx, pods))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) runSteps(ctx context.Context, s *scenario.Scenario, steps []scenario.Step) error {
	for i, st := range steps {
		var err error
		switch {
		case st.Apply != "":
			err = r.applyFile(ctx, s, st.Apply)
		case st.Patch != nil:
			patch := []byte(st.Patch.Inline)
			if st.Patch.File != "" {
				patch, err = s.RenderFile(st.Patch.File)
			}
			if err == nil {
				err = r.Kube.Patch(ctx, toRef(st.Patch.ObjRef), st.Patch.Type, patch)
			}
		case st.Delete != nil:
			err = r.Kube.Delete(ctx, toRef(*st.Delete))
		case st.Copy != nil:
			err = r.Kube.Copy(ctx, toRef(st.Copy.From), toRef(st.Copy.To), st.Copy.Fields)
		case st.Restart != nil:
			err = r.Kube.Restart(ctx, toRef(*st.Restart))
		case st.Network != nil:
			err = r.network(ctx, st.Network)
		default:
			err = fmt.Errorf("step kind %q is not handled", st.Kind())
		}
		if err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, st.Kind(), err)
		}
	}
	return nil
}

func (r *Runner) applyFile(ctx context.Context, s *scenario.Scenario, name string) error {
	b, err := s.RenderFile(name)
	if err != nil {
		return err
	}
	objs, err := kube.ParseManifests(b)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	for _, o := range objs {
		if err := r.Kube.Apply(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// ---------- health ----------

// WaitHealthy blocks until the target passes every health check continuously
// for stableFor, or timeout passes.
func (r *Runner) WaitHealthy(ctx context.Context, timeout, stableFor time.Duration) error {
	deadline := time.Now().Add(timeout)
	var since time.Time
	last := ""
	lastLogged := time.Time{}
	for {
		ok, why := r.HealthOnce(ctx)
		switch {
		case ok && since.IsZero():
			since = time.Now()
		case !ok:
			since = time.Time{}
			if why != last || time.Since(lastLogged) > time.Minute {
				r.logf("  not healthy yet: %s", why)
				last, lastLogged = why, time.Now()
			}
		}
		if ok && time.Since(since) >= stableFor {
			return nil
		}
		if time.Now().After(deadline) {
			if last == "" {
				last = "did not stay healthy long enough"
			}
			return errors.New(last)
		}
		if err := sleep(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}

// HealthOnce checks Deployments and every PromQL health check once.
func (r *Runner) HealthOnce(ctx context.Context) (bool, string) {
	for _, wl := range r.Target.Workloads {
		if wl.Kind != "Deployment" {
			continue
		}
		ok, why, err := r.Kube.DeploymentReady(ctx, wl.Name)
		if err != nil {
			return false, fmt.Sprintf("deployment %s: %v", wl.Name, err)
		}
		if !ok {
			return false, why
		}
	}
	for _, c := range r.Target.Health.Checks {
		v, ok, err := r.Prom.Scalar(ctx, c.Query, time.Now())
		if err != nil {
			return false, fmt.Sprintf("%s: %v", c.Name, err)
		}
		if !ok {
			return false, c.Name + ": no data"
		}
		if in, detail := within(v, c.Min, c.Max); !in {
			return false, c.Name + " = " + detail
		}
	}
	return true, ""
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: " + err.Error()) // no entropy: nothing downstream can work
	}
	return hex.EncodeToString(b)
}
