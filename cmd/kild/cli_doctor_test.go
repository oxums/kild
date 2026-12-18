package main

import (
	"context"
	"errors"
	"testing"

	"github.com/lu2000luk/kild/core/doctor"
)

func TestOfferFixes(t *testing.T) {
	checks := []doctor.Check{
		{Title: "Memory", Status: doctor.Warn, Command: "swap", Offer: doctor.OfferYes},
		{Title: "Port 80", Status: doctor.Warn, Command: "stop nginx", Offer: doctor.OfferNo},
		{Title: "cgroup v2", Status: doctor.Fail, Command: "grub", Offer: doctor.OfferNone}, // needs a reboot: never asked
		{Title: "Disk", Status: doctor.OK, Command: "prune", Offer: doctor.OfferYes},        // ok: nothing to fix
		{Title: "KVM", Status: doctor.Warn, Command: "modprobe", Offer: doctor.OfferYes},
	}
	var asked []string
	var defs []bool
	ask := func(_, title string, def bool) (bool, error) {
		asked, defs = append(asked, title), append(defs, def)
		return title != "Run the fix for Port 80 now?", nil
	}
	var runs []string
	run := func(_ context.Context, cmd string) (int, error) {
		runs = append(runs, cmd)
		if cmd == "modprobe" {
			return 1, nil // failed: not counted, the run goes on
		}
		return 0, nil
	}
	n, err := offerFixes(context.Background(), checks, ask, run)
	if err != nil || n != 1 {
		t.Fatalf("offerFixes = %d, %v; want 1 fix that succeeded", n, err)
	}
	if len(asked) != 3 || defs[0] != true || defs[1] != false || defs[2] != true {
		t.Fatalf("asked %q with defaults %v; want Memory (yes), Port 80 (no), KVM (yes)", asked, defs)
	}
	if len(runs) != 2 || runs[0] != "swap" || runs[1] != "modprobe" {
		t.Fatalf("ran %q; want swap and modprobe (Port 80 declined)", runs)
	}

	// An aborted prompt (Ctrl-C) stops at once.
	abort := errors.New("user aborted")
	runs = nil
	_, err = offerFixes(context.Background(), checks, func(string, string, bool) (bool, error) { return false, abort }, run)
	if !errors.Is(err, abort) || len(runs) != 0 {
		t.Fatalf("after an abort: err %v, ran %q", err, runs)
	}
}
