package api

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oxums/kild/core/workflows"
)

// TestWorkflowMaskMissesNothing: an app may write a secret anywhere, also into the name of a step. What is
// still there after the mask is what Kild itself makes and what names the code. A new field belongs to one of the two.
func TestWorkflowMaskMissesNothing(t *testing.T) {
	const secret = "sealed-value-of-the-shop"
	var fill func(v reflect.Value)
	fill = func(v reflect.Value) {
		switch {
		case v.Type() == reflect.TypeFor[time.Time]():
		case v.Type() == reflect.TypeFor[json.RawMessage]():
			v.SetBytes([]byte(`"` + secret + `"`))
		case v.Kind() == reflect.String:
			v.SetString(secret)
		case v.Kind() == reflect.Pointer:
			v.Set(reflect.New(v.Type().Elem()))
			fill(v.Elem())
		case v.Kind() == reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			fill(v.Index(0))
		case v.Kind() == reflect.Struct:
			for i := range v.NumField() {
				fill(v.Field(i))
			}
		}
	}
	var d workflows.WorkflowRunDetail
	fill(reflect.ValueOf(&d).Elem())
	workflowMask{&redactor{mask: "[X]", values: []string{secret}}}.detail(&d)

	var shown []string
	var look func(at string, v any)
	look = func(at string, v any) {
		switch v := v.(type) {
		case string:
			if strings.Contains(v, secret) {
				shown = append(shown, strings.TrimPrefix(at, "."))
			}
		case []any:
			for _, x := range v {
				look(at, x)
			}
		case map[string]any:
			for k, x := range v {
				look(at+"."+k, x)
			}
		}
	}
	var out any
	if err := json.Unmarshal(mustJSON(d), &out); err != nil {
		t.Fatal(err)
	}
	look("", out)
	slices.Sort(shown)
	want := []string{"deploymentId", "environmentId", "id", "originId", "parentId", "serviceId", "serviceName", "status",
		"timeline.kind", "timeline.runId", "timeline.runStatus", "timeline.state", "timeline.workflow", "traceId", "turn.by", "turn.per", "turn.running", "undo", "workflow"}
	if !slices.Equal(shown, want) {
		t.Errorf("the secret is shown in\n%v, want only\n%v", shown, want)
	}
}
