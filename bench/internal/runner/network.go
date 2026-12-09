package runner

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"

	"incidentbench/internal/kube"
	"incidentbench/internal/scenario"
)

// network runs a network step: in every running pod of the step's role, the
// network agent on that pod's node adds the fault inside the pod's network
// namespace. Nothing is written to the Kubernetes API, so the target's
// namespace holds no trace of the tool.
//
// A partition's rules sit in the role's pods and match the peer pods' IPs.
// Traffic to a Service's ClusterIP is translated to a pod IP on the node,
// outside the client pod's network namespace, so the role's side is the one
// that sees the peers' real addresses.
func (r *Runner) network(ctx context.Context, st *scenario.NetworkStep) error {
	pods, err := r.rolePods(ctx, st.Role)
	if err != nil {
		return err
	}
	if len(pods) == 0 {
		return fmt.Errorf("role %s has no running pods", st.Role)
	}
	var args []string
	switch {
	case st.Loss != nil:
		args = []string{"loss", strconv.Itoa(st.Loss.Percent), strconv.Itoa(st.Loss.Correlation)}
	case st.Block != nil:
		peers, err := r.rolePods(ctx, st.Block.Peer)
		if err != nil {
			return err
		}
		if len(peers) == 0 {
			return fmt.Errorf("role %s has no running pods", st.Block.Peer)
		}
		if st.Block.Mode == scenario.BlockOne {
			peers = []kube.Pod{peers[rand.IntN(len(peers))]}
		}
		args = []string{"block"}
		for _, p := range peers {
			args = append(args, p.IP)
		}
	}
	return r.netfault(ctx, pods, args...)
}

// clearNetwork removes network faults from every running pod of role. It
// succeeds on pods that have none, so Revert can run it whatever the inject
// got through.
func (r *Runner) clearNetwork(ctx context.Context, role string) error {
	pods, err := r.rolePods(ctx, role)
	if err != nil {
		return fmt.Errorf("clear network faults of %s: %w", role, err)
	}
	if err := r.netfault(ctx, pods, "clear"); err != nil {
		return fmt.Errorf("clear network faults of %s: %w", role, err)
	}
	return nil
}

func (r *Runner) rolePods(ctx context.Context, role string) ([]kube.Pod, error) {
	wl, ok := r.Target.Roles()[role]
	if !ok {
		return nil, fmt.Errorf("target has no role %q", role)
	}
	return r.Kube.RunningPods(ctx, "", wl.Selector())
}

// netfault runs `netfault <cmd> <pod-uid> <args>` for each pod, in the agent
// pod on that pod's node, and returns every failure.
func (r *Runner) netfault(ctx context.Context, pods []kube.Pod, args ...string) error {
	if len(pods) == 0 {
		return nil
	}
	agent := r.Target.NetworkAgent
	if agent == nil {
		return fmt.Errorf("target %q sets no network_agent", r.Target.Name)
	}
	agents, err := r.Kube.RunningPods(ctx, agent.Namespace, agent.Selector())
	if err != nil {
		return fmt.Errorf("network agent: %w", err)
	}
	onNode := map[string]string{}
	for _, a := range agents {
		onNode[a.Node] = a.Name
	}
	var errs []error
	for _, p := range pods {
		a, ok := onNode[p.Node]
		if !ok {
			errs = append(errs, fmt.Errorf("pod %s: no running network agent (%s in %s) on node %s", p.Name, agent.Selector(), agent.Namespace, p.Node))
			continue
		}
		cmd := append([]string{"netfault", args[0], p.UID}, args[1:]...)
		if _, err := r.Kube.Exec(ctx, agent.Namespace, a, cmd); err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}
