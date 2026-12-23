package component

import (
	"fmt"
	"strings"
)

// Tier is a component's published support tier (D99), computed from where it
// comes from and the stability it declares, never typed by hand:
//
//	official      built into Kild (conformance-tested in CI) or a package signed with Kild's release key
//	verified      a package signed with a publisher key the admin trusts
//	community     a package loaded without a trusted signature (component.packages.allow_unsigned)
//	experimental  anything that declares stability "experimental", whatever its source
//
// Modelled on the Terraform Registry's tiers (official, partner, community)
// and Grafana's plugin signatures (unsigned plugins refused unless allowed).
type Tier string

const (
	TierOfficial     Tier = "official"
	TierVerified     Tier = "verified"
	TierCommunity    Tier = "community"
	TierExperimental Tier = "experimental"
)

// Tiers lists every tier with what it promises, for docs and the UI legend.
var Tiers = []struct {
	Tier    Tier   `json:"tier"`
	Title   string `json:"title"`
	Promise string `json:"promise"`
}{
	{TierOfficial, "Official", "Made by Kild: tested in CI against the conformance suite for its kind, supported with each release."},
	{TierVerified, "Verified", "Signed by a publisher whose key this instance trusts. The publisher supports it; Kild checks its contracts when it loads."},
	{TierCommunity, "Community", "Loaded without a trusted signature because unsigned packages are allowed. Nobody vouched for it."},
	{TierExperimental, "Experimental", "Declared experimental by its author: may change or break between versions."},
}

// TierFor is the tier of a component from pkg (nil: built in) declaring stability.
func TierFor(pkg *PackageRef, stability string) Tier {
	return tierOf(Definition{Package: pkg}, stability)
}

func tierOf(def Definition, stability string) Tier {
	switch {
	case stability == "experimental":
		return TierExperimental
	case def.Package == nil, def.Package.Signer == "official":
		return TierOfficial
	case def.Package.Signer == "trusted", def.Package.Signer == "index":
		return TierVerified
	}
	return TierCommunity
}

// explain turns a failure of an instance into what happened, why, and how to
// fix it, for components whose failures the generic message leaves unclear:
// drop-in packages, native libraries, and components nothing provides.
func (in *instance) explain(err error) error {
	def := in.def
	msg := err.Error()
	switch {
	case def.Factory == nil && def.Binary == "" && def.Mode == ModeProcess:
		why := "no built-in component or loaded drop-in package provides it"
		for _, p := range in.h.Packages() {
			if p.ID == def.ID && p.State == PackageRejected {
				why = p.Error
			}
		}
		return permanent(fmt.Errorf("component %s is not available: %s. Put its .kpkg in %s and rescan (Components → Packages), or delete this instance", def.ID, why, in.h.PackagesDir()))
	case def.Package == nil:
		return err
	case def.Mode == ModeNative && strings.HasPrefix(msg, "crashed"):
		return fmt.Errorf("%w. The native library of %s (package %s) crashed its shim host; Kild kept running and restarts it with backoff. "+
			"Read the lines above for the cause, then update the package or stop this instance", err, def.ID, def.Package.File)
	case def.Mode == ModeWasm && strings.HasPrefix(msg, "crashed"):
		return fmt.Errorf("%w. Only %s stopped: it runs in a sandbox of its own, and Kild starts it again with backoff. Read its log for the cause, or report it to %s",
			err, def.ID, orDefault(def.Package.Publisher, "its publisher"))
	case strings.HasPrefix(msg, "crashed"):
		return fmt.Errorf("%w. %s (package %s %s) exited on its own; Kild restarts it with backoff. Read its log for the cause, or report it to %s",
			err, def.ID, def.Package.File, def.Package.Version, orDefault(def.Package.Publisher, "its publisher"))
	case strings.HasPrefix(msg, "exited before the handshake"), strings.HasPrefix(msg, "spawn "), strings.HasPrefix(msg, "no handshake"):
		return fmt.Errorf("%w. %s", err, startHint(def.Mode))
	}
	return fmt.Errorf("%w (%s, package %s %s)", err, def.ID, def.Package.File, def.Package.Version)
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
