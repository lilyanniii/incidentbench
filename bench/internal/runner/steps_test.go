package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"incidentbench/internal/scenario"
)

// Revert undoes only what plan records: the objects to restore and the roles
// whose network to clear. A step kind that runSteps executes but plan skips
// leaves its fault in the cluster for every later scenario. This test builds
// one Step per field of scenario.Step, so a new step kind fails here until
// plan gives it an undo.
func TestEveryStepKindHasAnUndo(t *testing.T) {
	dir := t.TempDir()
	manifest := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: m\n"
	if err := os.WriteFile(filepath.Join(dir, "m.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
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

		refs, roles, err := plan(&scenario.Scenario{Dir: dir, Inject: []scenario.Step{step}})
		if err != nil || len(refs)+len(roles) == 0 {
			t.Errorf("Step.%s: plan returned %v, %v, %v; Revert would not undo it", f.Name, refs, roles, err)
		}
	}
}

// fillStrings sets every string field, nested structs included, so each
// ObjRef in the step names an object and a network step names a role.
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
