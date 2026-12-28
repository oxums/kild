package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestNodesEmulation(t *testing.T) {
	const at, list = "/v1/nodes/node-1/emulation", "/v1/nodes/emulation"
	state := func(x obj) obj {
		return obj{"node": "nd_1", "name": "node-1", "architecture": "arm64", "emulators": []obj{with(obj{"architecture": "amd64", "state": "off", "services": []obj{}}, x), {"architecture": "riscv64", "state": "off", "services": []obj{}}}}
	}
	all := func(m obj) obj { return obj{"machines": []obj{m}} }
	on := state(obj{"state": "on", "by": "kild", "version": "10.2.3", "services": []obj{{"name": "shop"}}})
	blocked := state(obj{"state": "blocked", "detail": "This machine is a container.", "fix": "Install QEMU around it.", "command": "sudo apt-get install -y qemu-user-static"})

	f := newFakeKild(t, map[string]http.HandlerFunc{"POST " + at + "/amd64": reply(state(obj{"state": "installing"})), "GET " + list: reply(all(on))})
	_, errOut, err := runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "add", "x86_64")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "add", errOut, "node-1 runs amd64 images now")

	f = newFakeKild(t, map[string]http.HandlerFunc{"POST " + at + "/amd64": reply(state(obj{"state": "installing"})), "GET " + list: reply(all(blocked))})
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "add", "amd64")
	hasAll(t, "blocked", errorText(t, err, "emulation_blocked"), "This machine is a container.", "Install QEMU around it.", "sudo apt-get")
	out, _, err := runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1")
	if err != nil {
		t.Fatal(err)
	}
	hasAll(t, "show", out, "arm64", "This machine is a container.", "sudo apt-get install")

	// Off: the server names what needs it, and without a yes nothing is confirmed.
	asked := 0
	f = newFakeKild(t, map[string]http.HandlerFunc{"GET " + list: reply(all(state(nil))), "DELETE " + at + "/amd64": func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Query().Get("confirm") == "true" {
			reply(state(nil))(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusPreconditionRequired)
		reply(obj{"status": 428, "code": "confirmation_required", "title": "Services need it", "detail": "shop runs emulated on node-1 and stops working without it. Repeat the request with ?confirm=true to turn it off all the same."})(w, r)
	}})
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "remove", "amd64")
	if text := errorText(t, err, "confirmation_required"); !strings.Contains(text, "shop runs emulated on node-1") || strings.Contains(text, "?confirm") || !strings.Contains(text, "kild nodes emulation node-1 remove amd64 --yes") || asked != 1 {
		t.Errorf("asked %d times: %s", asked, text)
	}
	if _, _, err = runPlacement(t.Context(), t, f, false, true, nodeEmulationCommand(), "node-1", "remove", "amd64"); err != nil || asked != 2 {
		t.Errorf("--yes: %v, asked %d times", err, asked)
	}

	// Nothing needs it: the first request did it, and there is no second one.
	asked = 0
	f = newFakeKild(t, map[string]http.HandlerFunc{"GET " + list: reply(all(state(nil))), "DELETE " + at + "/amd64": func(w http.ResponseWriter, r *http.Request) { asked++; reply(state(nil))(w, r) }})
	if _, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "remove", "amd64"); err != nil || asked != 1 {
		t.Errorf("nothing needs it: %v, asked %d times", err, asked)
	}

	// A machine that went away says nothing about the processor: the wait ends with why.
	f = newFakeKild(t, map[string]http.HandlerFunc{"POST " + at + "/amd64": reply(state(obj{"state": "installing"})), "GET " + list: reply(all(obj{"name": "node-1", "emulators": []obj{}, "detail": "node-1 is not connected."}))})
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "add", "amd64")
	hasAll(t, "away", errorText(t, err, "emulation_unknown"), "node-1 is not connected.")

	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "add", "sparc")
	hasAll(t, "another processor", errorText(t, err, "invalid"), "amd64, arm64 and riscv64")
	_, _, err = runPlacement(t.Context(), t, f, false, false, nodeEmulationCommand(), "node-1", "add")
	hasAll(t, "half a command", errorText(t, err, "invalid"), "kild nodes emulation node-1 add amd64")
}
