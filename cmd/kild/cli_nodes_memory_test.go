package main

import (
	"net/http"
	"testing"
)

// TestNodesSwap: who manages a machine's swap, what each service has there, and what to do without any.
func TestNodesSwap(t *testing.T) {
	const get, patch = "GET /v1/instance/memory", "PATCH /v1/nodes/x64"
	const gib = 1 << 30
	view := obj{"host": obj{"totalBytes": 16 * gib, "availableBytes": 2 * gib}, "state": "short", "reason": "programs waited for memory 15% of the last 10 s", "order": []obj{},
		"steps": []obj{{"at": "2026-12-31T10:00:00Z", "kind": "reclaim", "text": "Took back memory that services did not use", "freedBytes": gib}},
		"swap": obj{"managedBy": "kild", "totalBytes": 4 * gib, "freeBytes": 3 * gib,
			"areas": []obj{{"name": "/swapfile", "device": "nvme", "speed": "fast", "sizeBytes": 4 * gib, "usedBytes": gib}},
			"services": []obj{
				{"name": "worker", "priority": "low", "setting": "auto", "usedBytes": gib, "limitBytes": gib / 2, "over": true},
				{"name": "db", "priority": "critical", "setting": "off", "usedBytes": 0, "limitBytes": 0},
				{"name": "web", "priority": "normal", "setting": "auto", "usedBytes": 0, "limitBytes": -1, "later": "Its container component changes limits only with a deployment"},
			}}}
	f := newFakeKild(t, map[string]http.HandlerFunc{
		patch: reply(obj{"id": "nd_1", "name": "x64"}),
		get: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("node") == "x64" {
				reply(view)(w, r)
				return
			}
			reply(obj{"host": obj{"totalBytes": gib, "availableBytes": gib}, "state": "fine", "steps": []obj{}, "order": []obj{},
				"swap": obj{"managedBy": "kild", "totalBytes": 0, "freeBytes": 0, "areas": []obj{}, "services": []obj{}, "suggestion": obj{"text": "It helps in bad moments.", "command": "sudo swapon /swapfile"}}})(w, r)
		},
	})
	out, _, err := runPlacement(t.Context(), t, f, false, false, nodeSwapCommand(), "x64", "System")
	if err != nil || f.count(patch) != 1 || f.body(t, patch)["swap"] != "system" {
		t.Fatalf("%v, asked %d times", err, f.count(patch))
	}
	hasAll(t, "swap", out, "Short of memory: programs waited", "3.0 GiB of 4.0 GiB free", "/swapfile", "fast, not encrypted", "above that until it comes back", "none", "any amount", "only with a deployment", "Took back memory", "kild nodes swap x64 system")
	if _, _, err = runPlacement(t.Context(), t, f, false, false, nodeSwapCommand(), "x64"); err != nil || f.count(patch) != 1 || f.count(get) != 2 {
		t.Errorf("only looking: %v, changed %d times", err, f.count(patch))
	}
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeSwapCommand(), "x64", "windows")
	hasAll(t, "nobody", errorText(t, err, "invalid"), "kild, system, or default", "kild nodes swap x64 kild")
	out, _, err = runPlacement(t.Context(), t, f, false, false, nodeMemoryCommand())
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "without swap", out, "Enough memory", "This machine has no swap", "sudo swapon /swapfile")
}
