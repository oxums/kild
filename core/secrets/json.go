package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
)

// SealJSON seals the values at the JSON pointers paths of the object doc,
// each bound to adPrefix+pointer, and leaves the rest of doc readable. A
// sealed value replaces the original JSON value with a string. Missing, null
// and already sealed values are left alone. It returns doc unchanged (same
// bytes) when nothing was sealed, and how many values it sealed.
func SealJSON(ctx context.Context, s Sealer, ks KeyStore, scope Scope, adPrefix string, doc []byte, paths []string) (json.RawMessage, int, error) {
	if len(doc) == 0 || len(paths) == 0 {
		return doc, 0, nil
	}
	root, err := decode(doc)
	if err != nil {
		return nil, 0, err
	}
	n := 0
	for _, p := range paths {
		parent, key, v, ok := lookup(root, p)
		if !ok || v == nil {
			continue
		}
		if str, isStr := v.(string); isStr && IsSealed(str) {
			continue
		}
		plain, err := json.Marshal(v)
		if err != nil {
			return nil, 0, err
		}
		sealed, err := s.Seal(ctx, ks, scope, adPrefix+p, plain)
		if err != nil {
			return nil, 0, err
		}
		if parent == nil {
			root = sealed
		} else {
			parent[key] = sealed
		}
		n++
	}
	if n == 0 {
		return doc, 0, nil
	}
	out, err := json.Marshal(root)
	return out, n, err
}

// OpenJSON replaces every sealed string found in doc's objects with its
// plaintext JSON value, using adPrefix+pointer as associated data. doc is
// returned unchanged when nothing is sealed.
func OpenJSON(ctx context.Context, s Sealer, ks KeyStore, adPrefix string, doc []byte) (json.RawMessage, error) {
	if !bytes.Contains(doc, []byte(Prefix)) {
		return doc, nil
	}
	root, err := decode(doc)
	if err != nil {
		return nil, err
	}
	var walk func(v any, ptr string) (any, error)
	walk = func(v any, ptr string) (any, error) {
		switch t := v.(type) {
		case string:
			if !IsSealed(t) {
				return v, nil
			}
			plain, err := s.Open(ctx, ks, adPrefix+ptr, t)
			if err != nil {
				return nil, err
			}
			return decode(plain)
		case map[string]any:
			for k, child := range t {
				nv, err := walk(child, ptr+"/"+escapePtr(k))
				if err != nil {
					return nil, err
				}
				t[k] = nv
			}
		}
		return v, nil
	}
	if root, err = walk(root, ""); err != nil {
		return nil, err
	}
	return json.Marshal(root)
}

// SealedPointers lists the pointers of sealed strings in doc, without decrypting.
func SealedPointers(doc []byte) []string {
	if !bytes.Contains(doc, []byte(Prefix)) {
		return nil
	}
	root, err := decode(doc)
	if err != nil {
		return nil
	}
	var out []string
	var walk func(v any, ptr string)
	walk = func(v any, ptr string) {
		switch t := v.(type) {
		case string:
			if IsSealed(t) {
				out = append(out, ptr)
			}
		case map[string]any:
			for k, child := range t {
				walk(child, ptr+"/"+escapePtr(k))
			}
		}
	}
	walk(root, "")
	return out
}

func decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber() // keep numbers exactly as written
	var v any
	err := d.Decode(&v)
	return v, err
}

// lookup finds the value at an RFC 6901 pointer through objects. parent is
// nil for the root pointer "".
func lookup(root any, ptr string) (parent map[string]any, key string, v any, ok bool) {
	if ptr == "" {
		return nil, "", root, true
	}
	cur := root
	parts := strings.Split(strings.TrimPrefix(ptr, "/"), "/")
	for i, raw := range parts {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return nil, "", nil, false
		}
		k := strings.NewReplacer("~1", "/", "~0", "~").Replace(raw)
		if cur, ok = m[k]; !ok {
			return nil, "", nil, false
		}
		if i == len(parts)-1 {
			return m, k, cur, true
		}
	}
	return nil, "", nil, false
}

func escapePtr(s string) string { return strings.NewReplacer("~", "~0", "/", "~1").Replace(s) }
