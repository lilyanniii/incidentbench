package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	remotecommandconsts "k8s.io/apimachinery/pkg/util/remotecommand"

	"incidentbench/internal/config"
	"incidentbench/internal/scenario"
)

// clusterAPI serves the pods of a small target and its network agent, the
// target's Events, and pod exec. It records every command exec'd in an agent
// pod, which is what the node agent would run.
type clusterAPI struct {
	mu       sync.Mutex
	pods     map[string][]corev1.Pod // namespace -> pods
	events   []corev1.Event          // in the target's namespace
	failExec bool                    // every exec exits 1
	execs    []exec
}

type exec struct {
	pod string
	cmd []string
}

func pod(ns, name, node, ip string, labels map[string]string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name), Labels: labels},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

func newClusterAPI() *clusterAPI {
	svc, dep, agent := map[string]string{"app": "svc"}, map[string]string{"app": "dep"}, map[string]string{"app": "netfault"}
	return &clusterAPI{pods: map[string][]corev1.Pod{
		"inference": {
			pod("inference", "svc-a", "n1", "10.0.0.1", svc),
			pod("inference", "svc-b", "n2", "10.0.0.2", svc),
			pod("inference", "dep-a", "n1", "10.0.1.1", dep),
			pod("inference", "dep-b", "n2", "10.0.1.2", dep),
		},
		"agent": {
			pod("agent", "netfault-n1", "n1", "172.18.0.2", agent),
			pod("agent", "netfault-n2", "n2", "172.18.0.3", agent),
		},
	}}
}

func (f *clusterAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// /api/v1/namespaces/<ns>/<resource>[/<name>[/<subresource>]]
	if len(parts) == 7 && parts[4] == "pods" && parts[6] == "exec" {
		f.exec(w, r, parts[5], r.URL.Query()["command"])
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if len(parts) != 5 || parts[2] != "namespaces" {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		return
	}
	var list any
	switch ns, res := parts[3], parts[4]; res {
	case "pods":
		sel := r.URL.Query().Get("labelSelector")
		var items []corev1.Pod
		for _, p := range f.pods[ns] {
			k, v, _ := strings.Cut(sel, "=")
			if sel == "" || p.Labels[k] == v {
				items = append(items, p)
			}
		}
		list = corev1.PodList{Items: items}
	case "events":
		list = corev1.EventList{Items: f.events}
	default: // the other lists the leak checks read: nothing there
		list = map[string]any{"items": []any{}}
	}
	if err := json.NewEncoder(w).Encode(list); err != nil {
		panic(err) // a test fake: the types above always encode
	}
}

// exec records the command and answers like a kubelet: an exit status on the
// SPDY error stream once the client has opened its streams.
func (f *clusterAPI) exec(w http.ResponseWriter, r *http.Request, pod string, cmd []string) {
	f.mu.Lock()
	f.execs = append(f.execs, exec{pod, cmd})
	fail := f.failExec
	f.mu.Unlock()

	if _, err := httpstream.Handshake(r, w, []string{remotecommandconsts.StreamProtocolV4Name}); err != nil {
		return
	}
	streams := make(chan httpstream.Stream, 3)
	conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, _ <-chan struct{}) error {
		streams <- s
		return nil
	})
	if conn == nil {
		return
	}
	defer conn.Close()
	var errStream httpstream.Stream
	for range 3 { // error, stdout and stderr: Exec opens no stdin
		if s := <-streams; s.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
			errStream = s
		}
	}
	status := metav1.Status{Status: metav1.StatusSuccess}
	if fail {
		status = metav1.Status{Status: metav1.StatusFailure, Reason: remotecommandconsts.NonZeroExitCodeReason,
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: remotecommandconsts.ExitCodeCauseType, Message: "1"}}}}
	}
	b, err := json.Marshal(status)
	if err != nil {
		panic(err) // a test fake: a Status always encodes
	}
	if _, err := errStream.Write(b); err != nil {
		panic(err)
	}
}

func (f *clusterAPI) takeExecs() []exec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.execs
	f.execs = nil
	return out
}

func newNetworkRunner(t *testing.T, f *clusterAPI) *Runner {
	r := newTestRunner(t, f, "true")
	r.Target.Workloads = []config.Workload{
		{Name: "svc", Kind: "StatefulSet", Role: "service", Labels: map[string]string{"app": "svc"}},
		{Name: "dep", Kind: "StatefulSet", Role: "dependency", Labels: map[string]string{"app": "dep"}},
	}
	r.Target.NetworkAgent = &config.NetworkAgent{Namespace: "agent", Labels: map[string]string{"app": "netfault"}}
	return r
}

func networkScenario(st scenario.NetworkStep) *scenario.Scenario {
	return &scenario.Scenario{ID: "net", Incident: scenario.Incident{Name: "net"},
		Trigger: scenario.Trigger{Alertname: "A", Summary: "s"},
		Inject:  []scenario.Step{{Network: &st}},
		Answer:  scenario.Answer{Category: "config_change", Components: []string{"dep"}}}
}

func cmds(execs []exec) []string {
	var out []string
	for _, e := range execs {
		out = append(out, e.pod+": "+strings.Join(e.cmd, " "))
	}
	slices.Sort(out)
	return out
}

// Loss runs in every pod of the role, through the agent on that pod's node,
// and revert clears every pod of the role.
func TestLossIsAddedInEveryPodAndRevertClearsIt(t *testing.T) {
	f := newClusterAPI()
	r := newNetworkRunner(t, f)
	s := networkScenario(scenario.NetworkStep{Role: "dependency", Loss: &scenario.Loss{Percent: 35, Correlation: 25}})

	undo, _, err := r.Inject(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"netfault-n1: netfault loss uid-dep-a 35 25",
		"netfault-n2: netfault loss uid-dep-b 35 25",
	}
	if got := cmds(f.takeExecs()); !slices.Equal(got, want) {
		t.Errorf("inject ran %q, want %q", got, want)
	}

	if err := r.Revert(context.Background(), s, undo); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"netfault-n1: netfault clear uid-dep-a",
		"netfault-n2: netfault clear uid-dep-b",
	}
	if got := cmds(f.takeExecs()); !slices.Equal(got, want) {
		t.Errorf("revert ran %q, want %q", got, want)
	}
}

// A partition blocks the peer pods' IPs inside each pod of the role: all of
// them, or one.
func TestBlockCutsOffAllPeersOrOne(t *testing.T) {
	f := newClusterAPI()
	r := newNetworkRunner(t, f)

	all := networkScenario(scenario.NetworkStep{Role: "dependency", Block: &scenario.Block{Peer: "service", Mode: scenario.BlockAll}})
	if _, _, err := r.Inject(context.Background(), all); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"netfault-n1: netfault block uid-dep-a 10.0.0.1 10.0.0.2",
		"netfault-n2: netfault block uid-dep-b 10.0.0.1 10.0.0.2",
	}
	if got := cmds(f.takeExecs()); !slices.Equal(got, want) {
		t.Errorf("block all ran %q, want %q", got, want)
	}

	one := networkScenario(scenario.NetworkStep{Role: "dependency", Block: &scenario.Block{Peer: "service", Mode: scenario.BlockOne}})
	seen := map[string]bool{}
	for range 20 {
		if _, _, err := r.Inject(context.Background(), one); err != nil {
			t.Fatal(err)
		}
		execs := f.takeExecs()
		if len(execs) != 2 {
			t.Fatalf("block one ran %q, want one command per dependency pod", cmds(execs))
		}
		peer := execs[0].cmd[3:]
		if len(peer) != 1 || !slices.Equal(execs[1].cmd[3:], peer) {
			t.Fatalf("block one ran %q, want the same single peer IP in every pod", cmds(execs))
		}
		seen[peer[0]] = true
	}
	if !seen["10.0.0.1"] || !seen["10.0.0.2"] {
		t.Errorf("block one picked %v over 20 runs, want each service pod at some point", seen)
	}
}

// A pod whose node has no agent cannot be faulted, and cannot be cleared
// either: both must fail loudly.
func TestNetworkStepFailsWithoutAnAgentOnThePodsNode(t *testing.T) {
	f := newClusterAPI()
	f.pods["agent"] = f.pods["agent"][:1] // no agent on n2
	r := newNetworkRunner(t, f)
	s := networkScenario(scenario.NetworkStep{Role: "dependency", Loss: &scenario.Loss{Percent: 10}})
	undo, _, err := r.Inject(context.Background(), s)
	if err == nil || !strings.Contains(err.Error(), "no running network agent") || !strings.Contains(err.Error(), "n2") {
		t.Fatalf("Inject = %v, want a missing-agent error naming node n2", err)
	}
	if err := r.Revert(context.Background(), s, undo); err == nil || !strings.Contains(err.Error(), "dep-b") {
		t.Fatalf("Revert = %v, want an error naming pod dep-b", err)
	}
}

// A clear that fails may leave the fault in place, so the run stops.
func TestRunAbortsWhenClearingTheNetworkFails(t *testing.T) {
	f := newClusterAPI()
	r := newNetworkRunner(t, f)
	f.failExec = true
	first := networkScenario(scenario.NetworkStep{Role: "dependency", Loss: &scenario.Loss{Percent: 10}})
	second := configPush("second")
	dir := t.TempDir()
	meta, err := r.Run(context.Background(), []*scenario.Scenario{first, second}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(meta.Aborted, "revert") || !strings.Contains(meta.Aborted, "clear network faults of dependency") {
		t.Errorf("meta.Aborted = %q, want the failed network clear", meta.Aborted)
	}
	for _, rec := range readResults(t, dir) {
		if rec.Scenario == "second" {
			t.Errorf("scenario %q ran after a failed revert", rec.Scenario)
		}
	}
}

// The leak check fails on an Event about any object outside the core and apps
// API groups. The Event below is the one Chaos Mesh emitted into the target's
// namespace for its per-pod PodNetworkChaos, which a contestant cited as
// evidence; Kubernetes' own Events about pods and Deployments pass.
func TestVerifyFailsOnEventsAboutForeignObjects(t *testing.T) {
	event := func(apiVersion, kind, name string) corev1.Event {
		return corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s.%d", name, time.Now().UnixNano()), Namespace: "inference"},
			InvolvedObject: corev1.ObjectReference{APIVersion: apiVersion, Kind: kind, Name: name, Namespace: "inference"}}
	}
	kubernetes := []corev1.Event{
		event("v1", "Pod", "dep-a"),
		event("apps/v1", "Deployment", "dep"),
		event("apps/v1", "ReplicaSet", "dep-5d4f"),
	}
	chaosMesh := event("chaos-mesh.org/v1alpha1", "PodNetworkChaos", "feature-store-684bf99576-msvd5")

	for _, c := range []struct {
		name   string
		events []corev1.Event
		want   CheckStatus
	}{
		{"Kubernetes' own events", kubernetes, Pass},
		{"a Chaos Mesh event", append(slices.Clone(kubernetes), chaosMesh), Fail},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newClusterAPI()
			f.events = c.events
			r := newNetworkRunner(t, f)
			s := networkScenario(scenario.NetworkStep{Role: "dependency", Loss: &scenario.Loss{Percent: 10}})
			results, err := r.Verify(context.Background(), s, time.Millisecond, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			const name = "no events about objects outside core and apps"
			i := slices.IndexFunc(results, func(c CheckResult) bool { return c.Name == name })
			if i < 0 {
				t.Fatalf("no %q check in %+v", name, results)
			}
			if got := results[i]; got.Status != c.want {
				t.Errorf("%s = %s (%s), want %s", name, got.Status, got.Detail, c.want)
			}
		})
	}
}
