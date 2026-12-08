// Package kube wraps client-go for the few things the runner does to a cluster:
// apply/patch/delete arbitrary objects (including Chaos Mesh CRDs) through the
// dynamic client, snapshot objects before a scenario touches them, restore them
// afterwards, and wait for Deployments to become healthy.
package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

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
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

const fieldManager = "incidentbench"

type Client struct {
	Namespace string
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
	cfg.QPS, cfg.Burst = 20, 40
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(cs.Discovery()))
	return &Client{Namespace: namespace, dyn: dyn, mapper: mapper, CS: cs}, nil
}

// Ref identifies a namespaced object. APIVersion may be empty for common kinds.
type Ref struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

func (r Ref) String() string { return r.Kind + "/" + r.Name }

var defaultVersions = map[string]string{
	"ConfigMap": "v1", "Secret": "v1", "Service": "v1", "Pod": "v1", "Endpoints": "v1",
	"Deployment": "apps/v1", "StatefulSet": "apps/v1", "DaemonSet": "apps/v1",
}

func (c *Client) resource(apiVersion, kind string) (dynamic.ResourceInterface, error) {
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
		// CRDs installed after the client was built (Chaos Mesh) need a fresh discovery.
		c.mapper.Reset()
		if m, err = c.mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version); err != nil {
			return nil, fmt.Errorf("resolve %s %s: %w", apiVersion, kind, err)
		}
	}
	return c.dyn.Resource(m.Resource).Namespace(c.Namespace), nil
}

// Get returns nil, nil when the object does not exist.
func (c *Client) Get(ctx context.Context, r Ref) (*unstructured.Unstructured, error) {
	res, err := c.resource(r.APIVersion, r.Kind)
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
	return Ref{APIVersion: o.GetAPIVersion(), Kind: o.GetKind(), Name: o.GetName()}
}

// Apply server-side-applies an object into the client's namespace.
func (c *Client) Apply(ctx context.Context, o *unstructured.Unstructured) error {
	o = o.DeepCopy()
	o.SetNamespace(c.Namespace)
	res, err := c.resource(o.GetAPIVersion(), o.GetKind())
	if err != nil {
		return err
	}
	data, err := json.Marshal(o.Object)
	if err != nil {
		return err
	}
	force := true
	_, err = res.Patch(ctx, o.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	if err != nil {
		return fmt.Errorf("apply %s: %w", RefOf(o), err)
	}
	return nil
}

// Patch applies a merge, strategic-merge or JSON patch (YAML or JSON input).
func (c *Client) Patch(ctx context.Context, r Ref, patchType string, patch []byte) error {
	res, err := c.resource(r.APIVersion, r.Kind)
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
	if _, err := res.Patch(ctx, r.Name, pt, js, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("patch %s: %w", r, err)
	}
	return nil
}

func (c *Client) Delete(ctx context.Context, r Ref) error {
	res, err := c.resource(r.APIVersion, r.Kind)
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
	res, err := c.resource(to.APIVersion, to.Kind)
	if err != nil {
		return err
	}
	_, err = res.Update(ctx, dst, metav1.UpdateOptions{FieldManager: fieldManager})
	return err
}

// Restart does what `kubectl rollout restart` does: bump a pod-template annotation.
func (c *Client) Restart(ctx context.Context, r Ref) error {
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
		time.Now().UTC().Format(time.RFC3339))
	return c.Patch(ctx, r, "merge", []byte(patch))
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
		key := r.APIVersion + "|" + r.String()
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
	res, err := c.resource(s.Ref.APIVersion, s.Ref.Kind)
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
		_, err = res.Create(ctx, clean, metav1.CreateOptions{FieldManager: fieldManager})
		return err
	}
	clean.SetResourceVersion(cur.GetResourceVersion())
	_, err = res.Update(ctx, clean, metav1.UpdateOptions{FieldManager: fieldManager})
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
