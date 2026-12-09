package kube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

// apiServer is just enough of the Kubernetes API for the client's write paths:
// discovery for a few kinds and an in-memory object store. It records every
// request so the test can see exactly what a contestant could later read back
// from managedFields.
type apiServer struct {
	mu       sync.Mutex
	objects  map[string][]byte // URL path -> object JSON
	requests []request
}

type request struct{ method, path, userAgent, fieldManager string }

var discovery = map[string]string{
	"/api": `{"kind":"APIVersions","versions":["v1"]}`,
	"/apis": `{"kind":"APIGroupList","apiVersion":"v1","groups":[
		{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}},
		{"name":"chaos-mesh.org","versions":[{"groupVersion":"chaos-mesh.org/v1alpha1","version":"v1alpha1"}],"preferredVersion":{"groupVersion":"chaos-mesh.org/v1alpha1","version":"v1alpha1"}}]}`,
	"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","patch","update","create","delete"]},
		{"name":"secrets","singularName":"secret","namespaced":true,"kind":"Secret","verbs":["get","patch","update","create","delete"]},
		{"name":"services","singularName":"service","namespaced":true,"kind":"Service","verbs":["get","patch","update","create","delete"]}]}`,
	"/apis/apps/v1": `{"kind":"APIResourceList","groupVersion":"apps/v1","resources":[
		{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","patch","update","create","delete"]}]}`,
	"/apis/chaos-mesh.org/v1alpha1": `{"kind":"APIResourceList","groupVersion":"chaos-mesh.org/v1alpha1","resources":[
		{"name":"networkchaos","singularName":"networkchaos","namespaced":true,"kind":"NetworkChaos","verbs":["get","patch","update","create","delete"]}]}`,
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request{r.Method, r.URL.Path, r.UserAgent(), r.URL.Query().Get("fieldManager")})
	w.Header().Set("Content-Type", "application/json")
	if body, ok := discovery[r.URL.Path]; ok {
		io.WriteString(w, body)
		return
	}
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		if b, ok := s.objects[path]; ok {
			w.Write(b)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
	case http.MethodDelete:
		delete(s.objects, path)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
	case http.MethodPost: // create: the object's name is in the body, not the path
		b, _ := io.ReadAll(r.Body) // a test fake: a short read fails the assertions below
		var o unstructured.Unstructured
		if err := json.Unmarshal(b, &o.Object); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.objects[path+"/"+o.GetName()] = b
		w.Write(b)
	default: // PATCH and PUT: store the body, or keep the old object for a merge patch
		b, _ := io.ReadAll(r.Body) // a test fake: a short read fails the assertions below
		if strings.Contains(r.Header.Get("Content-Type"), "merge-patch") {
			if old, ok := s.objects[path]; ok {
				b = old
			}
		}
		s.objects[path] = b
		w.Write(b)
	}
}

func obj(apiVersion, kind, ns, name string) []byte {
	b, _ := json.Marshal(map[string]any{ // a literal map always marshals
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns, "resourceVersion": "1"},
		"data":     map[string]any{"k": "v"},
	})
	return b
}

// Every write the runner makes must read back like an operator's kubectl
// command. A field manager or user agent naming the bench would show up in
// managedFields and point a contestant straight at the injected fault.
func TestWritesLookLikeKubectl(t *testing.T) {
	srv := &apiServer{objects: map[string][]byte{
		"/api/v1/namespaces/inference/configmaps/cfg":        obj("v1", "ConfigMap", "inference", "cfg"),
		"/api/v1/namespaces/inference/secrets/tls":           obj("v1", "Secret", "inference", "tls"),
		"/api/v1/namespaces/inference/secrets/tls-expired":   obj("v1", "Secret", "inference", "tls-expired"),
		"/api/v1/namespaces/inference/services/dep":          obj("v1", "Service", "inference", "dep"),
		"/apis/apps/v1/namespaces/inference/deployments/api": obj("apps/v1", "Deployment", "inference", "api"),
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c, err := newForConfig(&rest.Config{Host: ts.URL}, "inference")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	chaos, err := ParseManifests([]byte("apiVersion: chaos-mesh.org/v1alpha1\nkind: NetworkChaos\nmetadata:\n  name: p\n  namespace: chaos-mesh\n"))
	if err != nil {
		t.Fatal(err)
	}
	svc := Ref{Kind: "Service", Name: "dep"}
	nc := RefOf(chaos[0])
	snaps, err := c.Snapshot(ctx, []Ref{svc, nc, {Kind: "ConfigMap", Name: "cfg"}})
	if err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		name string
		run  func() error
	}{
		{"apply", func() error { return c.Apply(ctx, chaos[0]) }},
		{"patch", func() error {
			return c.Patch(ctx, Ref{Kind: "ConfigMap", Name: "cfg"}, "merge", []byte(`{"data":{"k":"bad"}}`))
		}},
		{"restart", func() error { return c.Restart(ctx, Ref{Kind: "Deployment", Name: "api"}) }},
		{"copy", func() error {
			return c.Copy(ctx, Ref{Kind: "Secret", Name: "tls-expired"}, Ref{Kind: "Secret", Name: "tls"}, []string{"data"})
		}},
		{"delete", func() error { return c.Delete(ctx, svc) }},
		{"restore", func() error { return c.Restore(ctx, snaps) }},
	}
	for _, st := range steps {
		if err := st.run(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if _, ok := srv.objects["/api/v1/namespaces/inference/services/dep"]; !ok {
		t.Error("restore did not recreate the deleted Service")
	}
	if _, ok := srv.objects["/apis/chaos-mesh.org/v1alpha1/namespaces/chaos-mesh/networkchaos/p"]; ok {
		t.Error("restore did not delete the experiment it applied in chaos-mesh")
	}
	writes := 0
	for _, r := range srv.requests {
		if !strings.HasPrefix(r.userAgent, "kubectl/") {
			t.Errorf("%s %s: user agent %q, want kubectl's", r.method, r.path, r.userAgent)
		}
		if r.method == http.MethodGet || r.method == http.MethodDelete {
			continue
		}
		writes++
		if !strings.HasPrefix(r.fieldManager, "kubectl") {
			t.Errorf("%s %s: field manager %q, want a kubectl one", r.method, r.path, r.fieldManager)
		}
	}
	// apply, patch, restart, copy, then restore: a create for the Service and an update for the ConfigMap.
	if writes < 6 {
		t.Errorf("saw %d writes, want at least 6; the test is not exercising every write path", writes)
	}
}

// An object with no namespace would otherwise land wherever the client points,
// which is the target's namespace, where contestants look.
func TestApplyRefusesObjectsWithNoNamespace(t *testing.T) {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "chaos-mesh.org/v1alpha1", "kind": "NetworkChaos", "metadata": map[string]any{"name": "x"},
	}}
	err := (&Client{Namespace: "inference"}).Apply(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "no namespace") {
		t.Fatalf("Apply = %v, want a no-namespace error", err)
	}
}
