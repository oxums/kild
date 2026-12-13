package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

// TestRunHelperProcess is the child `kild run` starts in TestRunInjectsResolved:
// it exits 0 only when the environment holds the resolved values and no secret.
func TestRunHelperProcess(t *testing.T) {
	if os.Getenv("KILD_TEST_RUN_CHILD") != "1" {
		t.Skip("child process only")
	}
	_, leaked := os.LookupEnv("KILD_TEST_SECRET")
	if os.Getenv("DATABASE_URL") != "postgres://db.internal:5432/app" || os.Getenv("KILD_SERVICE_NAME") != "api" || leaked {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestRunInjectsResolved(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/resources/res_1/variables/resolved" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"variables": []map[string]any{
				{"name": "DATABASE_URL", "value": "postgres://db.internal:5432/app", "build": true, "run": true},
				{"name": "KILD_SERVICE_NAME", "value": "api", "run": true},
				{"name": "KILD_TEST_SECRET", "secret": true, "run": true},
			},
			"warnings": []string{},
		})
	})
	s := &service{c: c, id: "res_1", name: "api"}
	rv, err := fetchResolved(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILD_TEST_RUN_CHILD", "1")
	t.Setenv("DATABASE_URL", "stale-local-value") // the service's value must win without --keep-local
	if err := runWithVariables(s, rv, []string{os.Args[0], "-test.run=^TestRunHelperProcess$"}, false); err != nil {
		t.Fatalf("child saw the wrong environment: %v", err)
	}
}
