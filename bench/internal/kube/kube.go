// Package kube wraps client-go for the few things the runner does to a cluster:
// apply/patch/delete arbitrary objects through the dynamic client, snapshot
// objects before a scenario touches them, restore them afterwards, run a
// command in a pod, and wait for Deployments to become healthy.
package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

// Contestants read managedFields to see who changed an object and when. A
// manager named after the bench would point straight at the injected fault, so
// every write is recorded under the name kubectl gives the same operation, as
// if an operator had made the change by hand.
const (
	managerApply   = "kubectl" // kubectl apply --server-side
	managerPatch   = "kubectl-patch"
	managerReplace = "kubectl-replace"
	managerCreate  = "kubectl-create"
	managerRollout = "kubectl-rollout"
)

// userAgent is kubectl's. The API server derives a default field manager from
// it for writes that name none, such as the Secrets `incidentbench setup`
// creates through the typed client.
const userAgent = "kubectl/v1.31.4 (linux/amd64) kubernetes/a78aa47"

type Client struct {
	Namespace string
	cfg       *rest.Config
	dyn       dynamic.Interface
	mapper    meta.ResettableRESTMapper
	CS        kubernetes.Interface
}

// New builds a client from the default kubeconfig, using kubeContext if set.
func New(kubeContext, namespace string) (*Client, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{CurrentContext: kubeContext}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig (context %q): %w", kubeContext, err)
	}
	return newForConfig(cfg, namespace)
}

func newForConfig(cfg *rest.Config, namespace string) (*Client, error) {
	cfg.QPS, cfg.Burst = 20, 40
	cfg.UserAgent = userAgent
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(cs.Discovery()))
	return &Client{Namespace: namespace, cfg: cfg, dyn: dyn, mapper: mapper, CS: cs}, nil
}

// Ref identifies a namespaced object. APIVersion may be empty for common kinds.
// An empty Namespace means the client's namespace (the target's).
type Ref struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace,omitempty"`
}

func (r Ref) String() string {
	if r.Namespace != "" {
		return r.Namespace + "/" + r.Kind + "/" + r.Name
	}
	return r.Kind + "/" + r.Name
}

var defaultVersions = map[string]string{
	"ConfigMap": "v1", "Secret": "v1", "Service": "v1", "Pod": "v1", "Endpoints": "v1",
	"Deployment": "apps/v1", "StatefulSet": "apps/v1", "DaemonSet": "apps/v1",
}

func (c *Client) resource(apiVersion, kind, namespace string) (dynamic.ResourceInterface, error) {
	if apiVersion == "" {
		apiVersion = defaultVersions[kind]
		if apiVersion == "" {
			return nil, fmt.Errorf("kind %s needs an explicit apiVersion", kind)
		}
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, err
	}
	m, err := c.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version)
	if err != nil {
		// CRDs installed after the client was built need a fresh discovery.
		c.mapper.Reset()
		if m, err = c.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version); err != nil {
			return nil, fmt.Errorf("resolve %s %s: %w", apiVersion, kind, err)
		}
	}
	if namespace == "" {
		namespace = c.Namespace
	}
	return c.dyn.Resource(m.Resource).Namespace(namespace), nil
}

// Get returns nil, nil when the object does not exist.
func (c *Client) Get(ctx context.Context, r Ref) (*unstructured.Unstructured, error) {
	res, err := c.resource(r.APIVersion, r.Kind, r.Namespace)
	if err != nil {
		return nil, err
	}
	obj, err := res.Get(ctx, r.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

// ParseManifests splits a (possibly multi-document) YAML manifest into objects.
func ParseManifests(b []byte) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
	var out []*unstructured.Unstructured
	for {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if len(m) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: m})
	}
	return out, nil
}

func RefOf(o *unstructured.Unstructured) Ref {
	return Ref{APIVersion: o.GetAPIVersion(), Kind: o.GetKind(), Name: o.GetName(), Namespace: o.GetNamespace()}
}

// Apply server-side-applies an object into its own namespace, or the client's
// when it names none.
func (c *Client) Apply(ctx context.Context, o *unstructured.Unstructured) error {
	if o.GetNamespace() == "" {
		// Defaulting to the target's namespace would put the object where
		// contestants look. Scenarios name the namespace on purpose.
		return fmt.Errorf("apply %s: no namespace", RefOf(o))
	}
	res, err := c.resource(o.GetAPIVersion(), o.GetKind(), o.GetNamespace())
	if err != nil {
		return err
	}
	data, err := json.Marshal(o.Object)
	if err != nil {
		return err
	}
	force := true
	_, err = res.Patch(ctx, o.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: managerApply, Force: &force})
	if err != nil {
		return fmt.Errorf("apply %s: %w", RefOf(o), err)
	}
	return nil
}

// Patch applies a merge, strategic-merge or JSON patch (YAML or JSON input).
func (c *Client) Patch(ctx context.Context, r Ref, patchType string, patch []byte) error {
	return c.patch(ctx, r, patchType, patch, managerPatch)
}

func (c *Client) patch(ctx context.Context, r Ref, patchType string, patch []byte, manager string) error {
	res, err := c.resource(r.APIVersion, r.Kind, r.Namespace)
	if err != nil {
		return err
	}
	var pt types.PatchType
	switch patchType {
	case "", "merge":
		pt = types.MergePatchType
	case "strategic":
		pt = types.StrategicMergePatchType
	case "json":
		pt = types.JSONPatchType
	default:
		return fmt.Errorf("unknown patch type %q", patchType)
	}
	js, err := utilyaml.ToJSON(patch)
	if err != nil {
		return fmt.Errorf("patch for %s is not valid YAML/JSON: %w", r, err)
	}
	if _, err := res.Patch(ctx, r.Name, pt, js, metav1.PatchOptions{FieldManager: manager}); err != nil {
		return fmt.Errorf("patch %s: %w", r, err)
	}
	return nil
}

func (c *Client) Delete(ctx context.Context, r Ref) error {
	res, err := c.resource(r.APIVersion, r.Kind, r.Namespace)
	if err != nil {
		return err
	}
	err = res.Delete(ctx, r.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Copy replaces top-level fields of `to` with those of `from`.
func (c *Client) Copy(ctx context.Context, from, to Ref, fields []string) error {
	src, err := c.Get(ctx, from)
	if err != nil || src == nil {
		return fmt.Errorf("copy source %s: not found (%v)", from, err)
	}
	dst, err := c.Get(ctx, to)
	if err != nil || dst == nil {
		return fmt.Errorf("copy target %s: not found (%v)", to, err)
	}
	for _, f := range fields {
		v, ok := src.Object[f]
		if !ok {
			return fmt.Errorf("copy: %s has no field %q", from, f)
		}
		dst.Object[f] = v
	}
	res, err := c.resource(to.APIVersion, to.Kind, to.Namespace)
	if err != nil {
		return err
	}
	_, err = res.Update(ctx, dst, metav1.UpdateOptions{FieldManager: managerReplace})
	return err
}

// Restart does what `kubectl rollout restart` does: bump a pod-template annotation.
func (c *Client) Restart(ctx context.Context, r Ref) error {
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
		time.Now().UTC().Format(time.RFC3339))
	return c.patch(ctx, r, "merge", []byte(patch), managerRollout)
}

// ---------- snapshot / restore ----------

// Snapshot is an object as it was before a scenario touched it. Obj is nil if
// the object did not exist (so restoring means deleting it).
type Snapshot struct {
	Ref Ref
	Obj *unstructured.Unstructured
}

func (c *Client) Snapshot(ctx context.Context, refs []Ref) ([]Snapshot, error) {
	seen := map[string]bool{}
	var out []Snapshot
	for _, r := range refs {
		key := r.APIVersion + "|" + r.String() // String includes the namespace
		if seen[key] {
			continue
		}
		seen[key] = true
		o, err := c.Get(ctx, r)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", r, err)
		}
		out = append(out, Snapshot{Ref: r, Obj: o})
	}
	return out, nil
}

// Restore puts every snapshotted object back, in reverse order, and returns all
// errors joined. It keeps going after a failure: a half-restored cluster is worse.
func (c *Client) Restore(ctx context.Context, snaps []Snapshot) error {
	var errs []error
	for i := len(snaps) - 1; i >= 0; i-- {
		if err := c.restoreOne(ctx, snaps[i]); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", snaps[i].Ref, err))
		}
	}
	return errors.Join(errs...)
}

func (c *Client) restoreOne(ctx context.Context, s Snapshot) error {
	cur, err := c.Get(ctx, s.Ref)
	if err != nil {
		return err
	}
	if s.Obj == nil {
		if cur != nil {
			return c.Delete(ctx, s.Ref)
		}
		return nil
	}
	res, err := c.resource(s.Ref.APIVersion, s.Ref.Kind, s.Ref.Namespace)
	if err != nil {
		return err
	}
	clean := s.Obj.DeepCopy()
	for _, f := range []string{"resourceVersion", "uid", "creationTimestamp", "managedFields", "generation", "deletionTimestamp"} {
		unstructured.RemoveNestedField(clean.Object, "metadata", f)
	}
	unstructured.RemoveNestedField(clean.Object, "status")
	if cur == nil {
		if clean.GetKind() == "Service" { // a recreated Service gets a fresh ClusterIP
			unstructured.RemoveNestedField(clean.Object, "spec", "clusterIP")
			unstructured.RemoveNestedField(clean.Object, "spec", "clusterIPs")
		}
		_, err = res.Create(ctx, clean, metav1.CreateOptions{FieldManager: managerCreate})
		return err
	}
	clean.SetResourceVersion(cur.GetResourceVersion())
	_, err = res.Update(ctx, clean, metav1.UpdateOptions{FieldManager: managerReplace})
	return err
}

// ---------- readiness ----------

// DeploymentReady reports whether a Deployment has finished rolling out with
// every replica available.
func (c *Client) DeploymentReady(ctx context.Context, name string) (bool, string, error) {
	d, err := c.CS.AppsV1().Deployments(c.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, "", err
	}
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	st := d.Status
	ok := st.ObservedGeneration >= d.Generation && st.UpdatedReplicas == want &&
		st.ReadyReplicas == want && st.AvailableReplicas == want && st.Replicas == want
	return ok, fmt.Sprintf("%s ready %d/%d updated %d", name, st.ReadyReplicas, want, st.UpdatedReplicas), nil
}

// CrashLoopingPods lists pods matching a label selector that have a container
// in CrashLoopBackOff. An empty selector matches every pod in the namespace.
func (c *Client) CrashLoopingPods(ctx context.Context, selector string) ([]string, error) {
	pods, err := c.CS.CoreV1().Pods(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Waiting != nil && strings.Contains(cs.State.Waiting.Reason, "CrashLoop") {
				out = append(out, p.Name)
			}
		}
	}
	return out, nil
}

// DeletePods deletes the named pods, ignoring any already gone. Revert uses it
// to skip CrashLoopBackOff's exponential backoff.
func (c *Client) DeletePods(ctx context.Context, names []string) error {
	var errs []error
	for _, n := range names {
		if err := c.CS.CoreV1().Pods(c.Namespace).Delete(ctx, n, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ---------- pods ----------

// Pod is a running pod, with what the runner needs to fault its network.
type Pod struct {
	Name string
	UID  string
	Node string
	IP   string
}

// RunningPods lists the pods matching selector in namespace (the client's when
// empty) that are running and not being deleted.
func (c *Client) RunningPods(ctx context.Context, namespace, selector string) ([]Pod, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	list, err := c.CS.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	var out []Pod
	for _, p := range list.Items {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			out = append(out, Pod{Name: p.Name, UID: string(p.UID), Node: p.Spec.NodeName, IP: p.Status.PodIP})
		}
	}
	return out, nil
}

// Exec runs a command in a pod's default container. On a non-zero exit the
// error carries the command's output.
func (c *Client) Exec(ctx context.Context, namespace, pod string, cmd []string) (string, error) {
	req := c.CS.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Command: cmd, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	ex, err := remotecommand.NewSPDYExecutor(c.cfg, http.MethodPost, req.URL())
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &out}); err != nil {
		return out.String(), fmt.Errorf("exec %s in %s/%s: %w: %s", strings.Join(cmd, " "), namespace, pod, err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

// ---------- verification ----------
// These read the cluster the way a contestant would, so `incidentbench verify`
// can check what a scenario leaves behind.

// PodLogs returns the logs of every container of every pod matching selector,
// concatenated. Without previous it reads lines since the given time; with
// previous it reads each container's last terminated instance. A container
// that has no such logs yet (still starting, never crashed) is skipped.
func (c *Client) PodLogs(ctx context.Context, selector string, since time.Time, previous bool) (string, error) {
	pods, err := c.CS.CoreV1().Pods(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var errs []error
	for _, p := range pods.Items {
		for _, ct := range p.Spec.Containers {
			opts := &corev1.PodLogOptions{Container: ct.Name, Previous: previous}
			if !previous {
				t := metav1.NewTime(since)
				opts.SinceTime = &t
			}
			raw, err := c.CS.CoreV1().Pods(c.Namespace).GetLogs(p.Name, opts).DoRaw(ctx)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", p.Name, ct.Name, err))
				continue
			}
			b.Write(raw)
		}
	}
	if b.Len() == 0 && len(errs) > 0 {
		return "", errors.Join(errs...)
	}
	return b.String(), nil
}

// FieldManagers lists every field manager recorded on the objects a contestant
// usually inspects, each as "manager (Kind/name)".
func (c *Client) FieldManagers(ctx context.Context) ([]string, error) {
	var out []string
	add := func(kind string, m metav1.ObjectMeta) {
		for _, f := range m.ManagedFields {
			out = append(out, fmt.Sprintf("%s (%s/%s)", f.Manager, kind, m.Name))
		}
	}
	core, ns, opts := c.CS.CoreV1(), c.Namespace, metav1.ListOptions{}
	cms, err := core.ConfigMaps(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, o := range cms.Items {
		add("ConfigMap", o.ObjectMeta)
	}
	secrets, err := core.Secrets(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, o := range secrets.Items {
		add("Secret", o.ObjectMeta)
	}
	svcs, err := core.Services(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, o := range svcs.Items {
		add("Service", o.ObjectMeta)
	}
	pods, err := core.Pods(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, o := range pods.Items {
		add("Pod", o.ObjectMeta)
	}
	deps, err := c.CS.AppsV1().Deployments(ns).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	for _, o := range deps.Items {
		add("Deployment", o.ObjectMeta)
	}
	return out, nil
}

// EventObjects returns the object each Event in the namespace is about.
func (c *Client) EventObjects(ctx context.Context) ([]Ref, error) {
	evs, err := c.CS.CoreV1().Events(c.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]Ref, 0, len(evs.Items))
	for _, e := range evs.Items {
		o := e.InvolvedObject
		out = append(out, Ref{APIVersion: o.APIVersion, Kind: o.Kind, Name: o.Name, Namespace: o.Namespace})
	}
	return out, nil
}
