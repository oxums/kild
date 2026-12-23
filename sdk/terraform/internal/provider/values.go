package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strconv"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Every resource works on plain Go values (map[string]any, []any, string, bool,
// float64, nil) and not on a struct per resource: most of their attributes come
// from Kild's settings schemas, which this code does not know.

// unknown stands for a value Terraform knows only after the apply.
type unknown struct{}

func fromTF(v tftypes.Value) any {
	switch {
	case !v.IsKnown():
		return unknown{}
	case v.IsNull():
		return nil
	}
	var s string
	var b bool
	n := new(big.Float)
	var l []tftypes.Value
	var m map[string]tftypes.Value
	switch {
	case v.As(&s) == nil:
		return s
	case v.As(&b) == nil:
		return b
	case v.As(&n) == nil:
		f, _ := n.Float64()
		return f
	case v.As(&l) == nil:
		out := make([]any, len(l))
		for i := range l {
			out[i] = fromTF(l[i])
		}
		return out
	case v.As(&m) == nil:
		out := make(map[string]any, len(m))
		for k := range m {
			out[k] = fromTF(m[k])
		}
		return out
	}
	return nil
}

func fromTFMap(v tftypes.Value) map[string]any {
	m, _ := fromTF(v).(map[string]any)
	return m
}

func hasUnknown(v any) bool {
	switch t := v.(type) {
	case unknown:
		return true
	case []any:
		return slices.ContainsFunc(t, hasUnknown)
	case map[string]any:
		for _, x := range t {
			if hasUnknown(x) {
				return true
			}
		}
	}
	return false
}

// toTF makes a value of type t.
func toTF(t tftypes.Type, v any) (tftypes.Value, error) {
	switch v.(type) {
	case nil:
		return tftypes.NewValue(t, nil), nil
	case unknown:
		return tftypes.NewValue(t, tftypes.UnknownValue), nil
	}
	if t.Is(tftypes.DynamicPseudoType) {
		return infer(v)
	}
	bad := func() (tftypes.Value, error) {
		return tftypes.Value{}, fmt.Errorf("the server sent %T where %s belongs", v, t)
	}
	list := func(elem func(i int) tftypes.Type) ([]tftypes.Value, error) {
		out := []tftypes.Value{} // empty is not null
		rv := reflect.ValueOf(v)
		if rv.Kind() != reflect.Slice {
			_, err := bad()
			return nil, err
		}
		for i := range rv.Len() {
			x, err := toTF(elem(i), rv.Index(i).Interface())
			if err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, nil
	}
	switch tt := t.(type) {
	case tftypes.List:
		l, err := list(func(int) tftypes.Type { return tt.ElementType })
		if err != nil {
			return tftypes.Value{}, err
		}
		return tftypes.NewValue(t, l), nil
	case tftypes.Set:
		l, err := list(func(int) tftypes.Type { return tt.ElementType })
		if err != nil {
			return tftypes.Value{}, err
		}
		return tftypes.NewValue(t, l), nil
	case tftypes.Map:
		m, ok := v.(map[string]any)
		if !ok {
			return bad()
		}
		out := map[string]tftypes.Value{}
		for k, x := range m {
			e, err := toTF(tt.ElementType, x)
			if err != nil {
				return tftypes.Value{}, err
			}
			out[k] = e
		}
		return tftypes.NewValue(t, out), nil
	case tftypes.Object:
		m, ok := v.(map[string]any)
		if !ok {
			return bad()
		}
		out := map[string]tftypes.Value{}
		for k, at := range tt.AttributeTypes {
			e, err := toTF(at, m[k])
			if err != nil {
				return tftypes.Value{}, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = e
		}
		return tftypes.NewValue(t, out), nil
	}
	x, err := infer(v)
	if err != nil {
		return x, err
	}
	if !x.Type().Is(t) {
		return bad()
	}
	return x, nil
}

// infer makes the value a configuration would have written: objects and tuples, never maps and lists.
func infer(v any) (tftypes.Value, error) {
	switch t := v.(type) {
	case nil:
		return tftypes.NewValue(tftypes.DynamicPseudoType, nil), nil
	case string:
		return tftypes.NewValue(tftypes.String, t), nil
	case bool:
		return tftypes.NewValue(tftypes.Bool, t), nil
	case int:
		return infer(float64(t))
	case float64: // through its shortest text, as Terraform reads 0.1 from a file
		n, _, err := big.ParseFloat(strconv.FormatFloat(t, 'g', -1, 64), 10, 512, big.ToNearestEven)
		if err != nil {
			return tftypes.Value{}, err
		}
		return tftypes.NewValue(tftypes.Number, n), nil
	case []any:
		vals, types := make([]tftypes.Value, len(t)), make([]tftypes.Type, len(t))
		for i := range t {
			x, err := infer(t[i])
			if err != nil {
				return x, err
			}
			vals[i], types[i] = x, x.Type()
		}
		return tftypes.NewValue(tftypes.Tuple{ElementTypes: types}, vals), nil
	case map[string]any:
		vals, types := map[string]tftypes.Value{}, map[string]tftypes.Type{}
		for k := range t {
			x, err := infer(t[k])
			if err != nil {
				return x, err
			}
			vals[k], types[k] = x, x.Type()
		}
		return tftypes.NewValue(tftypes.Object{AttributeTypes: types}, vals), nil
	}
	return tftypes.Value{}, fmt.Errorf("no Terraform value for %T", v)
}

// with replaces some attributes of raw and leaves every other value as it is,
// to its last digit: Terraform compares what comes back with what it planned.
func with(raw tftypes.Value, set map[string]any) (tftypes.Value, error) {
	obj, ok := raw.Type().(tftypes.Object)
	if !ok {
		return raw, fmt.Errorf("not an object: %s", raw.Type())
	}
	vals := map[string]tftypes.Value{}
	if raw.IsNull() {
		for k, t := range obj.AttributeTypes {
			vals[k] = tftypes.NewValue(t, nil)
		}
	} else if err := raw.As(&vals); err != nil {
		return raw, err
	}
	for k, v := range set {
		t, ok := obj.AttributeTypes[k]
		if !ok {
			return raw, fmt.Errorf("no attribute %s", k)
		}
		x, err := toTF(t, v)
		if err != nil {
			return raw, fmt.Errorf("%s: %w", k, err)
		}
		vals[k] = x
	}
	return tftypes.NewValue(obj, vals), nil
}

// contained reports whether the server's value says what mine says. What Kild
// adds (a generated host name, a default) is no difference.
func contained(mine, server any) bool {
	switch m := mine.(type) {
	case nil:
		return true
	case map[string]any:
		s, ok := server.(map[string]any)
		if !ok && server != nil {
			return false
		}
		for k, v := range m {
			if !contained(v, s[k]) {
				return false
			}
		}
		return true
	case []any:
		s, ok := server.([]any)
		if !ok && server != nil || len(s) != len(m) {
			return false
		}
		for i := range m {
			if !contained(m[i], s[i]) {
				return false
			}
		}
		return true
	case string:
		return m == str(server) && (m == "" || server != nil)
	}
	return reflect.DeepEqual(mine, server)
}

// clean leaves out what is null: a null in the configuration is a value that was not written.
func clean(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			if x != nil {
				out[k] = clean(x)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = clean(t[i])
		}
		return out
	}
	return v
}

// patchOf is the merge patch that sets everything next says, and takes away what only prior said.
func patchOf(prior, next map[string]any) map[string]any {
	out := map[string]any{}
	for k, n := range next {
		nm, ok := n.(map[string]any)
		if !ok {
			out[k] = n
			continue
		}
		pm, _ := prior[k].(map[string]any)
		out[k] = patchOf(pm, nm)
	}
	for k := range prior {
		if _, ok := next[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

// applied is cur after such a patch.
func applied(cur, patch map[string]any) map[string]any {
	out := maps.Clone(cur)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range patch {
		switch m := obj(v); {
		case v == nil:
			delete(out, k)
		case m != nil:
			out[k] = applied(obj(out[k]), m)
		default:
			out[k] = v
		}
	}
	return out
}

func str(v any) string { s, _ := v.(string); return s }

func strs(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			out = append(out, str(x))
		}
	}
	slices.Sort(out)
	return out
}

func anys(l []string) []any {
	out := make([]any, len(l))
	for i := range l {
		out[i] = l[i]
	}
	return out
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

// plain is v as JSON would give it back.
func plain(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}
