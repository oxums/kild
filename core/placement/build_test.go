package placement

import "testing"

// A machine of the image's processor that is busy is waited for, however free one is
// that would have to emulate it. An idle one of the same processor takes the build.
func TestBusyIsBetterThanEmulated(t *testing.T) {
	const gib = 1 << 30
	for _, strategy := range []string{BuildAuto, BuildRoom} {
		r := BuildRequest{Arch: "amd64", Emulate: true, Memory: gib, List: BuildList{Name: "L", Some: true, Pool: []string{"fast", "other", "arm"}, Strategy: strategy, Resources: 1, Cache: 1, Processor: 1}}
		fast := BuildMachine{ID: "fast", Arch: "amd64", AtOnce: 1, MemoryFree: 32 * gib, CPUFree: 16}
		arm := BuildMachine{ID: "arm", Arch: "arm64", AtOnce: 1, MemoryFree: 30 * gib, CPUFree: 15}
		if c := DecideBuild(r, []BuildMachine{fast, arm}); c.Node != "fast" {
			t.Fatalf("%s: %+v", strategy, c)
		}
		fast.Running = 1
		if c := DecideBuild(r, []BuildMachine{fast, arm}); c.Node != "" || !c.Busy || c.Next != "fast" {
			t.Errorf("%s: it does not wait: %+v", strategy, c)
		}
		if c := DecideBuild(r, []BuildMachine{fast, arm, {ID: "other", Arch: "amd64", AtOnce: 1, MemoryFree: 2 * gib, CPUFree: 1}}); c.Node != "other" {
			t.Errorf("%s: an idle one of the same processor: %+v", strategy, c)
		}
	}
}
