// Command incidentbench benchmarks AI incident-response agents against
// Kubernetes failures modeled on real, publicly documented outages.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"incidentbench/internal/certs"
	"incidentbench/internal/config"
	"incidentbench/internal/contestant"
	"incidentbench/internal/kube"
	"incidentbench/internal/prom"
	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
	"incidentbench/internal/report"
	"incidentbench/internal/runner"
	"incidentbench/internal/scenario"
)

const usage = `incidentbench: benchmark AI incident agents against real-outage scenarios on Kubernetes

Usage: incidentbench [--config bench.yaml] [--context <kube-context>] <command> [flags]

Commands:
  scenarios                 list scenarios and the outages they reproduce
  validate                  load every scenario and check it against the target
  setup [--force]           create TLS secrets the target needs (run before deploying it)
  health                    check the target's health once
  run                       run the benchmark (see: incidentbench run -h)
  inject <scenario>         inject one scenario, hold it, then revert (for scenario authors)
  verify <scenarios|all>    inject scenarios with no contestants and check their evidence (for scenario authors)
  checks                    print every PromQL check as a Prometheus rules file, for promtool
  investigate               call one contestant against the cluster as it is now (for agent authors)
  report <results-dir>      regenerate report.md from results.jsonl
`

type env struct {
	bench   *config.Bench
	target  *config.Target
	cats    []protocol.Category
	context string
}

func main() {
	global := flag.NewFlagSet("incidentbench", flag.ExitOnError)
	cfgPath := global.String("config", "bench.yaml", "path to bench.yaml")
	kctx := global.String("context", "", "kube context (overrides target.yaml)")
	global.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	_ = global.Parse(os.Args[1:]) // ExitOnError: Parse exits instead of returning an error
	args := global.Args()
	if len(args) == 0 {
		global.Usage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, rest := args[0], args[1:]
	if cmd == "report" {
		exit(cmdReport(rest, *cfgPath))
		return
	}
	e, err := load(*cfgPath, *kctx)
	if err != nil {
		exit(err)
	}
	switch cmd {
	case "scenarios":
		err = cmdScenarios(e)
	case "validate":
		err = cmdValidate(e)
	case "setup":
		err = cmdSetup(ctx, e, rest)
	case "health":
		err = cmdHealth(ctx, e)
	case "run":
		err = cmdRun(ctx, e, rest)
	case "inject":
		err = cmdInject(ctx, e, rest)
	case "investigate":
		err = cmdInvestigate(ctx, e, rest)
	case "verify":
		err = cmdVerify(ctx, e, rest)
	case "checks":
		err = cmdChecks(e)
	default:
		global.Usage()
		os.Exit(2)
	}
	exit(err)
}

func exit(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func load(cfgPath, kctx string) (*env, error) {
	b, err := config.LoadBench(cfgPath)
	if err != nil {
		return nil, err
	}
	t, err := config.LoadTarget(b.Path(b.Target))
	if err != nil {
		return nil, err
	}
	if kctx != "" {
		t.KubeContext = kctx
	}
	cats, err := protocol.LoadCategories(b.Path(b.Categories))
	if err != nil {
		return nil, err
	}
	return &env{bench: b, target: t, cats: cats, context: t.KubeContext}, nil
}

// selectAll, as a list of scenarios or contestants, selects every one.
const selectAll = "all"

func (e *env) scenarios(filter string) ([]*scenario.Scenario, error) {
	all, err := scenario.LoadAll(e.bench.Path(e.bench.Scenarios), e.target, e.cats)
	if err != nil {
		return nil, err
	}
	if filter == "" || filter == selectAll {
		return all, nil
	}
	var out []*scenario.Scenario
	for _, id := range strings.Split(filter, ",") {
		found := false
		for _, s := range all {
			if s.ID == strings.TrimSpace(id) {
				out = append(out, s)
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown scenario %q (see: incidentbench scenarios)", id)
		}
	}
	return out, nil
}

func (e *env) runner(contestants []contestant.Contestant, opts runner.Options) (*runner.Runner, error) {
	k, err := kube.New(e.target.KubeContext, e.target.Namespace)
	if err != nil {
		return nil, err
	}
	return &runner.Runner{
		Target: e.target, Kube: k, Prom: prom.New(e.target.PrometheusURL),
		Categories: e.cats, Contestants: contestants, Opts: opts,
	}, nil
}

func (e *env) contestants(filter string) ([]contestant.Contestant, error) {
	var names []string
	if filter == "" || filter == selectAll {
		for _, c := range e.bench.Contestants {
			names = append(names, c.Name)
		}
	} else {
		names = strings.Split(filter, ",")
	}
	var out []contestant.Contestant
	for _, n := range names {
		c, ok := e.bench.Contestant(strings.TrimSpace(n))
		if !ok {
			return nil, fmt.Errorf("unknown contestant %q (defined in bench.yaml)", n)
		}
		out = append(out, contestant.New(c, e.bench.Path(".")))
	}
	if len(out) == 0 {
		return nil, errors.New("no contestants configured in bench.yaml")
	}
	return out, nil
}

// ---------- commands ----------

func cmdScenarios(e *env) error {
	ss, err := e.scenarios("all")
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SCENARIO\tREAL INCIDENT\tEXPECTED CATEGORY")
	for _, s := range ss {
		fmt.Fprintf(tw, "%s\t%s %s: %s\t%s\n", s.ID, s.Incident.Company, s.Incident.Date, s.Incident.Name, s.Answer.Category)
	}
	return tw.Flush()
}

func cmdValidate(e *env) error {
	ss, err := e.scenarios("all")
	if err != nil {
		return err
	}
	for _, c := range e.bench.Contestants {
		if len(c.Command) > 0 {
			fmt.Printf("contestant %-18s command: %s\n", c.Name, strings.Join(c.Command, " "))
		} else {
			fmt.Printf("contestant %-18s url: %s\n", c.Name, c.URL)
		}
	}
	fmt.Printf("%d scenarios valid for target %q (%d categories)\n", len(ss), e.target.Name, len(e.cats))
	return nil
}

func cmdSetup(ctx context.Context, e *env, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	force := fs.Bool("force", false, "regenerate all certificates")
	_ = fs.Parse(args) // ExitOnError: Parse exits instead of returning an error
	k, err := kube.New(e.target.KubeContext, e.target.Namespace)
	if err != nil {
		return err
	}
	written, err := certs.Ensure(ctx, k.CS, e.target.Namespace, e.target.Setup, *force)
	if err != nil {
		return err
	}
	if len(written) == 0 {
		fmt.Println("setup: nothing to do (secrets exist)")
	} else {
		fmt.Printf("setup: wrote secrets %s\n", strings.Join(written, ", "))
	}
	return nil
}

func cmdHealth(ctx context.Context, e *env) error {
	r, err := e.runner(nil, runner.Options{Out: os.Stdout})
	if err != nil {
		return err
	}
	ok, why := r.HealthOnce(ctx)
	if !ok {
		return fmt.Errorf("unhealthy: %s", why)
	}
	fmt.Println("healthy")
	return nil
}

func cmdRun(ctx context.Context, e *env, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cs := fs.String("contestants", "all", "comma-separated contestant names, or all")
	sc := fs.String("scenarios", "all", "comma-separated scenario ids, or all")
	runs := fs.Int("runs", 1, "runs per scenario")
	pre := fs.Duration("pre-window", 5*time.Minute, "healthy time before injection included in the incident window")
	observe := fs.Duration("observe", 0, "override every scenario's observe time")
	timeout := fs.Duration("timeout", 0, "override every scenario's investigation timeout")
	out := fs.String("out", "", "results directory (default results/<timestamp>)")
	_ = fs.Parse(args) // ExitOnError: Parse exits instead of returning an error

	scens, err := e.scenarios(*sc)
	if err != nil {
		return err
	}
	conts, err := e.contestants(*cs)
	if err != nil {
		return err
	}
	dir := *out
	if dir == "" {
		dir = filepath.Join(e.bench.Path(e.bench.Results), time.Now().UTC().Format("20060102-150405"))
	}
	r, err := e.runner(conts, runner.Options{
		Runs: *runs, PreWindow: *pre, Observe: *observe, InvestigateTimeout: *timeout, Out: os.Stdout,
	})
	if err != nil {
		return err
	}
	fmt.Printf("results -> %s\n", dir)
	meta, err := r.Run(ctx, scens, dir)
	if err != nil {
		return err
	}
	if err := writeReport(dir, meta, scens); err != nil {
		return err
	}
	fmt.Printf("\nreport: %s\n", filepath.Join(dir, "report.md"))
	if meta.Aborted != "" {
		return fmt.Errorf("run aborted: %s", meta.Aborted)
	}
	return nil
}

func writeReport(dir string, meta *record.Meta, scens []*scenario.Scenario) error {
	recs, err := record.Read(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, "report.md"))
	if err != nil {
		return err
	}
	defer f.Close()
	report.Write(f, meta, recs, scens)
	return nil
}

func cmdReport(args []string, cfgPath string) error {
	if len(args) != 1 {
		return errors.New("usage: incidentbench report <results-dir>")
	}
	dir := args[0]
	var meta *record.Meta
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	switch {
	case errors.Is(err, os.ErrNotExist): // the report omits its header line
	case err != nil:
		return err
	default:
		meta = &record.Meta{}
		if err := json.Unmarshal(b, meta); err != nil {
			return fmt.Errorf("%s/meta.json: %w", dir, err)
		}
	}
	// Results can be reported away from their checkout, so missing scenarios
	// only cost the report its incident links. Say so instead of hiding it.
	var scens []*scenario.Scenario
	e, err := load(cfgPath, "")
	if err == nil {
		scens, err = e.scenarios("all")
	}
	if err != nil { // the report still renders, only without incident links
		fmt.Fprintf(os.Stderr, "warning: report without scenario details: %v\n", err)
	}
	if err := writeReport(dir, meta, scens); err != nil {
		return err
	}
	fmt.Println(filepath.Join(dir, "report.md"))
	return nil
}

func cmdInject(ctx context.Context, e *env, args []string) (err error) {
	fs := flag.NewFlagSet("inject", flag.ExitOnError)
	hold := fs.Duration("hold", 0, "revert after this long (default: wait for Ctrl-C)")
	_ = fs.Parse(args) // ExitOnError: Parse exits instead of returning an error
	if fs.NArg() != 1 {
		return errors.New("usage: incidentbench inject [--hold 5m] <scenario>")
	}
	ss, err := e.scenarios(fs.Arg(0))
	if err != nil {
		return err
	}
	s := ss[0]
	r, err := e.runner(nil, runner.Options{Out: os.Stdout})
	if err != nil {
		return err
	}
	undo, at, err := r.Inject(ctx, s)
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if rerr := r.Revert(rctx, s, undo); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revert: %w", rerr))
			return
		}
		fmt.Printf("%s reverted at %s\n", s.ID, time.Now().Format("15:04:05"))
	}()
	if err != nil {
		return err
	}
	fmt.Printf("%s injected at %s (%s %s). ", s.ID, at.Local().Format("15:04:05"), s.Incident.Company, s.Incident.Date)
	if *hold > 0 {
		fmt.Printf("Reverting in %s.\n", *hold)
		select {
		case <-ctx.Done():
		case <-time.After(*hold):
		}
	} else {
		fmt.Println("Press Ctrl-C to revert.")
		<-ctx.Done()
	}
	return nil
}

// cmdChecks prints the target's health checks and every scenario's PromQL
// checks, rendered, as recording rules. `promtool check rules` then parses
// them all without a cluster.
func cmdChecks(e *env) error {
	ss, err := e.scenarios("all")
	if err != nil {
		return err
	}
	type rule struct {
		Record string `json:"record"`
		Expr   string `json:"expr"`
	}
	type group struct {
		Name  string `json:"name"`
		Rules []rule `json:"rules"`
	}
	health := group{Name: "target-health"}
	for i, c := range e.target.Health.Checks {
		health.Rules = append(health.Rules, rule{fmt.Sprintf("health:check_%d", i), c.Query})
	}
	groups := []group{health}
	for _, s := range ss {
		g := group{Name: s.ID}
		for i, c := range s.Checks {
			if c.Query != "" {
				name := strings.ReplaceAll(s.ID, "-", "_") // record names are metric names
				g.Rules = append(g.Rules, rule{fmt.Sprintf("check:%s:%d", name, i), c.Query})
			}
		}
		if len(g.Rules) > 0 {
			groups = append(groups, g)
		}
	}
	b, err := json.MarshalIndent(map[string]any{"groups": groups}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b)) // JSON is valid YAML, which promtool reads
	return nil
}

func cmdVerify(ctx context.Context, e *env, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	runs := fs.Int("runs", 3, "runs per scenario")
	stable := fs.Duration("stable", 5*time.Minute, "how long the target must be healthy before each injection")
	observe := fs.Duration("observe", 0, "override every scenario's observe time")
	recovery := fs.Duration("recovery", 5*time.Minute, "how long the target may take to recover after revert")
	_ = fs.Parse(args) // ExitOnError: Parse exits instead of returning an error
	if fs.NArg() != 1 {
		return errors.New("usage: incidentbench verify [--runs 3] [--stable 5m] <scenario,...|all>")
	}
	scens, err := e.scenarios(fs.Arg(0))
	if err != nil {
		return err
	}
	r, err := e.runner(nil, runner.Options{Observe: *observe, Out: os.Stdout})
	if err != nil {
		return err
	}
	passed := map[string]int{}
	for run := 1; run <= *runs; run++ {
		for _, s := range scens {
			fmt.Printf("%s  %s (run %d/%d)\n", time.Now().Format("15:04:05"), s.ID, run, *runs)
			results, err := r.Verify(ctx, s, *stable, *recovery)
			ok := true
			for _, c := range results {
				fmt.Printf("  %-4s  %-45s %s\n", c.Status, c.Name, c.Detail)
				ok = ok && c.Status != runner.Fail
			}
			if err != nil {
				return fmt.Errorf("%s run %d: %w", s.ID, run, err)
			}
			if ok {
				passed[s.ID]++
			}
		}
	}
	fmt.Println("\nsummary:")
	failed := 0
	for _, s := range scens {
		fmt.Printf("  %-45s %d/%d runs passed\n", s.ID, passed[s.ID], *runs)
		if passed[s.ID] < *runs {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d scenarios failed verification", failed, len(scens))
	}
	return nil
}

func cmdInvestigate(ctx context.Context, e *env, args []string) error {
	fs := flag.NewFlagSet("investigate", flag.ExitOnError)
	name := fs.String("contestant", "", "contestant name from bench.yaml")
	lookback := fs.Duration("lookback", 15*time.Minute, "incident window length, ending now")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long the contestant may take")
	alert := fs.String("alert", "ManualInvestigation", "trigger alertname")
	summary := fs.String("summary", "An engineer asked for an investigation of the last few minutes.", "trigger summary")
	_ = fs.Parse(args) // ExitOnError: Parse exits instead of returning an error
	if *name == "" {
		return errors.New("--contestant is required")
	}
	conts, err := e.contestants(*name)
	if err != nil {
		return err
	}
	r, err := e.runner(conts, runner.Options{Out: os.Stdout})
	if err != nil {
		return err
	}
	now := time.Now()
	req := r.BuildRequest(scenario.Trigger{Alertname: *alert, Severity: "warning", Summary: *summary},
		now.Add(-*lookback), now, now.Add(*timeout))
	cctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	res := conts[0].Investigate(cctx, req, os.Stderr)
	fmt.Fprintf(os.Stderr, "\nstatus: %s %s (%.0fs)\n", res.Status, res.Error, res.Duration.Seconds())
	if len(res.Raw) > 0 {
		var pretty any
		if json.Unmarshal(res.Raw, &pretty) == nil {
			b, _ := json.MarshalIndent(pretty, "", "  ") // pretty was just decoded from JSON, so it re-encodes
			fmt.Println(string(b))
		} else {
			fmt.Println(string(res.Raw))
		}
	}
	if res.Status != record.StatusOK {
		return fmt.Errorf("contestant did not return a valid diagnosis")
	}
	return nil
}
