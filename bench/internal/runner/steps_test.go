package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"incidentbench/internal/scenario"
)

// Inject snapshots only what refs returns, and Revert restores only those
// snapshots. A step kind that runSteps executes but refs skips leaves its
// fault in the cluster for every later scenario. This test builds one Step per
// field of scenario.Step, so a new step kind fails here until refs handles it.
func TestEveryStepKindIsSnapshotted(t *testing.T) {
	dir := t.TempDir()
	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m\n"
	if err := os.WriteFile(filepath.Join(dir, "m.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Runner{}
	kinds := map[string]string{}
	st := reflect.TypeOf(scenario.Step{})
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		var step scenario.Step
		v := reflect.ValueOf(&step).Elem().Field(i)
		switch f.Type.Kind() {
		case reflect.String: // a file in the scenario folder
			v.SetString("m.yaml")
		case reflect.Pointer:
			p := reflect.New(f.Type.Elem())
			fillStrings(p.Elem())
			v.Set(p)
		default:
			t.Fatalf("Step.%s has type %s; extend this test to build it", f.Name, f.Type)
		}

		k := step.Kind()
		if k == "" {
			t.Errorf("Step.%s: Kind() returns \"\"", f.Name)
		} else if prev, dup := kinds[k]; dup {
			t.Errorf("Step.%s and Step.%s both report Kind() %q", prev, f.Name, k)
		}
		kinds[k] = f.Name

		refs, err := r.refs(&scenario.Scenario{Dir: dir, Inject: []scenario.Step{step}})
		if err != nil || len(refs) == 0 {
			t.Errorf("Step.%s: refs returned %v, %v; Inject would not snapshot what it touches", f.Name, refs, err)
		}
	}
}

// fillStrings sets every string field, nested structs included, so each
// ObjRef in the step names an object.
func fillStrings(v reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		switch f := v.Field(i); f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Struct:
			fillStrings(f)
		}
	}
}
