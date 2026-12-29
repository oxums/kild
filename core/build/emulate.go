package build

import (
	"fmt"
	"runtime"

	"github.com/lu2000luk/kild/core/config"
)

var setEmulate = config.NewBool("build.nodes.emulate", true, buildScopes, buildGroup,
	config.Desc("Build for other processors", "A service that runs on another processor than this server's needs an image for that one. Kild builds it here under emulation (QEMU), which comes with BuildKit, so nothing has to be installed. Compiling is several times slower that way. Off: such a build fails and says so. It does not count for GitHub Actions, GitLab CI and Forgejo, which build on their own machines."))

// Emulates says whether machines of another processor may build an image.
func Emulates(cfg *config.Resolver, chain config.Chain) bool { return setEmulate.Get(cfg, chain) }

// Emulate says whether this server may build for the processor arch, and why not.
func Emulate(cfg *config.Resolver, chain config.Chain, arch string) error {
	if arch == runtime.GOARCH || setEmulate.Get(cfg, chain) {
		return nil
	}
	on := "kild config set " + setEmulate.Key + " true"
	switch r := cfg.Resolve(setEmulate.Key, chain); { // where it was turned off
	case r.Locked != "":
		on = "changing it in " + r.Locked + " and restarting kild"
	case r.Ref != nil && r.Ref.Scope != config.ScopeInstance:
		on += " --scope " + string(r.Ref.Scope) + " --id " + r.Ref.ID
	}
	return fmt.Errorf("the image is for %s and this server is %s, and building for another processor is turned off (build.nodes.emulate). Turn it on with %s", arch, runtime.GOARCH, on)
}
