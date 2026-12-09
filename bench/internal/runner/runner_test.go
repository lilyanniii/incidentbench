package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"incidentbench/internal/config"
	"incidentbench/internal/contestant"
	"incidentbench/internal/kube"
	"incidentbench/internal/prom"
	"incidentbench/internal/protocol"
	"incidentbench/internal/record"
	"incidentbench/internal/scenario"
)

// fakeAPI serves one ConfigMap, cfg, that scenarios patch and Revert restores
// with a PUT. With failRestore set, the PUT fails as an unreachable API would.
type fakeAPI struct {
	mu          sync.Mutex
	cm          string
	failRestore bool
}

const goodCM = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cfg","namespace":"inference","resourceVersion":"1"},"data":{"rules":"good"}}`

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch p := r.URL.Path; {
	case p == "/api":
		io.WriteString(w, `{"kind":"APIVersions","versions":["v1"]}`)
	case p == "/apis":
		io.WriteString(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`)
	case p == "/api/v1":
		io.WriteString(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[
 {"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","patch","update"]},
 {"name":"pods","singularName":"pod","namespaced":true,"kind":"Pod","verbs":["get","list","delete"]}]}`)
	case strings.HasSuffix(p, "/pods"):
		io.WriteString(w, `{"kind":"PodList","apiVersion":"v1","items":[]}`)
	case strings.HasSuffix(p, "/configmaps/cfg"):
		switch r.Method {
		case http.MethodPatch:
			f.cm = strings.Replace(goodCM, `"good"`, `"BAD"`, 1)
		case http.MethodPut:
			if f.failRestore {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"etcdserver: request timed out","code":500}`)
				return
			}
			f.cm = goodCM
		}
		io.WriteString(w, f.cm)
	default:
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
	}
}

// newTestRunner wires a Runner to a fake API server and one command contestant.
func newTestRunner(t *testing.T, f http.Handler, cmd ...string) *Runner {
	t.Helper()
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	err := os.WriteFile(kc, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "`+ts.URL+`"}}]
users: [{name: u, user: {}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kc)
	k, err := kube.New("x", "inference")
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{
		Target: &config.Target{Name: "t", Namespace: "inference",
			Workloads: []config.Workload{{Name: "svc", Kind: "StatefulSet", Role: "service", Labels: map[string]string{"app": "svc"}}},
			Health:    config.Health{StableFor: config.Duration{Duration: time.Millisecond}}},
		Kube: k, Prom: prom.New("http://127.0.0.1:1"),
		Categories:  []protocol.Category{{ID: "config_change"}, {ID: protocol.NoFault}},
		Contestants: []contestant.Contestant{contestant.New(config.Contestant{Name: "agent", Command: cmd}, ".")},
		Opts:        Options{Runs: 1, Observe: time.Millisecond, InvestigateTimeout: time.Minute, Out: io.Discard},
	}
}

func configPush(id string) *scenario.Scenario {
	return &scenario.Scenario{ID: id, Incident: scenario.Incident{Name: id},
		Trigger: scenario.Trigger{Alertname: "A", Summary: "s"},
		Inject:  []scenario.Step{{Patch: &scenario.PatchStep{ObjRef: scenario.ObjRef{Kind: "ConfigMap", Name: "cfg"}, Inline: `{"data":{"rules":"BAD"}}`}}},
		Answer:  scenario.Answer{Category: "config_change", Components: []string{"cfg"}}}
}

const rightAnswer = `echo '{"root_cause":{"category":"config_change","component":"cfg","description":"d"},"summary":"s","evidence":[]}'`

func readResults(t *testing.T, dir string) []record.Record {
	t.Helper()
	recs, err := record.Read(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// A failed revert leaves the fault in the cluster, so no later scenario may run
// on top of it.
func TestRunAbortsWhenRevertFails(t *testing.T) {
	r := newTestRunner(t, &fakeAPI{cm: goodCM, failRestore: true}, "sh", "-c", rightAnswer)
	dir := t.TempDir()
	meta, err := r.Run(context.Background(), []*scenario.Scenario{configPush("first"), configPush("second")}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(meta.Aborted, "revert") {
		t.Errorf("meta.Aborted = %q, want the revert failure", meta.Aborted)
	}
	for _, rec := range readResults(t, dir) {
		if rec.Scenario == "second" {
			t.Errorf("scenario %q ran on a cluster whose revert failed: %+v", rec.Scenario, rec)
		}
	}
}

// startedMarker returns a contestant command that creates a file and then hangs,
// and a func that waits for that file, so a test can interrupt mid-investigation.
func startedMarker(t *testing.T) (cmd []string, waitStarted func()) {
	mark := filepath.Join(t.TempDir(), "started")
	return []string{"sh", "-c", "touch " + mark + "; sleep 30"}, func() {
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(mark); err == nil {
				return
			}
		}
		t.Error("contestant never started")
	}
}

// An operator's Ctrl-C is the harness stopping, not the contestant failing.
func TestInterruptDuringInvestigationIsAHarnessError(t *testing.T) {
	cmd, waitStarted := startedMarker(t)
	r := newTestRunner(t, &fakeAPI{cm: goodCM}, cmd...)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { waitStarted(); cancel() }()
	dir := t.TempDir()
	meta, err := r.Run(ctx, []*scenario.Scenario{configPush("only")}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Aborted != "interrupted" {
		t.Errorf("meta.Aborted = %q, want %q", meta.Aborted, "interrupted")
	}
	recs := readResults(t, dir)
	if len(recs) != 1 || recs[0].Status != record.StatusHarnessError {
		t.Errorf("records = %+v, want one %s", recs, record.StatusHarnessError)
	}
}

// A contestant that answered before the interrupt keeps its answer: it saw the
// same incident as everyone else.
func TestInterruptKeepsAnswersGivenBeforeIt(t *testing.T) {
	cmd, waitStarted := startedMarker(t)
	r := newTestRunner(t, &fakeAPI{cm: goodCM}, cmd...)
	r.Contestants = append(r.Contestants, contestant.New(config.Contestant{Name: "fast", Command: []string{"sh", "-c", rightAnswer}}, "."))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { waitStarted(); time.Sleep(500 * time.Millisecond); cancel() }()
	dir := t.TempDir()
	if _, err := r.Run(ctx, []*scenario.Scenario{configPush("only")}, dir); err != nil {
		t.Fatal(err)
	}
	got := map[string]record.Status{}
	for _, rec := range readResults(t, dir) {
		got[rec.Contestant] = rec.Status
	}
	if got["agent"] != record.StatusHarnessError || got["fast"] != record.StatusOK {
		t.Errorf("statuses = %v, want agent=%s fast=%s", got, record.StatusHarnessError, record.StatusOK)
	}
}

// An interrupt while the fault develops, on the last scenario, still marks the
// run aborted.
func TestInterruptWhileObservingMarksTheRunAborted(t *testing.T) {
	f := &fakeAPI{cm: goodCM}
	r := newTestRunner(t, f, "sh", "-c", rightAnswer)
	r.Opts.Observe = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // cancel once the fault is in
		for ctx.Err() == nil {
			f.mu.Lock()
			injected := strings.Contains(f.cm, "BAD")
			f.mu.Unlock()
			if injected {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	meta, err := r.Run(ctx, []*scenario.Scenario{configPush("only")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if meta.Aborted != "interrupted" {
		t.Errorf("meta.Aborted = %q, want %q", meta.Aborted, "interrupted")
	}
}

// verify stops on a failed revert instead of verifying the next scenario on a
// cluster that may still hold the fault.
func TestVerifyFailsWhenRevertFails(t *testing.T) {
	r := newTestRunner(t, &fakeAPI{cm: goodCM, failRestore: true}, "true")
	_, err := r.Verify(context.Background(), configPush("only"), time.Millisecond, time.Second)
	if err == nil || !strings.Contains(err.Error(), "revert") {
		t.Fatalf("Verify = %v, want the revert failure", err)
	}
}
