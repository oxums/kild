package api

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The mock backend (web/src/mock) reads the same config schemas from a JSON
// mirror, so offline and real forms can't drift. Refresh it with
// KILD_UPDATE_MOCK=1 go test ./core/api -run TestMockSchemaMirror.
const mockSchemas = "../../web/src/mock/schemas.gen.json"

func TestMockSchemaMirror(t *testing.T) {
	want := map[string]json.RawMessage{"service": serviceSchema, "database": databaseSchema, "volume": volumeSchema, "static": staticSchema, "kv": kvSchema, "vm": vmSchema}
	if os.Getenv("KILD_UPDATE_MOCK") == "1" {
		b, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mockSchemas, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	b, err := os.ReadFile(mockSchemas)
	if err != nil {
		t.Fatalf("%v (run with KILD_UPDATE_MOCK=1 to create it)", err)
	}
	var got, exp any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	w, _ := json.Marshal(want)
	_ = json.Unmarshal(w, &exp)
	if !reflect.DeepEqual(got, exp) {
		t.Fatalf("%s is stale: run KILD_UPDATE_MOCK=1 go test ./core/api -run TestMockSchemaMirror", mockSchemas)
	}
}
