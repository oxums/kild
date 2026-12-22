package index

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

// Flag turns the whole index off: no list, no downloads, no automatic updates.
var Flag = flags.Define("component-index", true, flags.Beta, "Component index",
	"Browse and install components others publish, from a signed list. Off: only built-in components and package files you add yourself.")

// OfficialURL and OfficialKey are Kild's own index. Empty until its repository and key exist (Q9);
// Kild then says so instead of asking a server that is not there.
var (
	OfficialURL = ""
	OfficialKey = ""
)

var (
	setURLs = config.NewString("component.index.urls", "official", config.CheckedBy(func(s string) error { _, err := parseSources(s); return err }),
		config.Desc("Component indexes", "Where components can be installed from, separated by commas or new lines. Each is official, or the https address of an index.json (or a folder on this server) followed by its public key: https://example.com/index.json RWQ… Only add an index whose owner you trust: what it lists runs on this server."))
	setRefresh = config.NewDuration("component.index.refresh", 24*time.Hour, config.UnitOf("ms"), config.Range(0, 30*24*3600_000), config.ZeroMeans("Never"),
		config.Desc("Check for new components", "How often the indexes are read again. Never: only when you press Check now."))
	setRetry = config.NewDuration("component.index.retry", 30*time.Minute, config.UnitOf("ms"), config.Range(60_000, 24*3600_000), config.IsAdvanced(),
		config.Desc("Try a failed check again after", "How long to wait after an index could not be read."))
	setGrace = config.NewDuration("component.index.expiry_grace", 7*24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3600_000), config.IsAdvanced(),
		config.Desc("Grace after an index expires", "How long an expired list is used without a warning. After that Kild says it may be frozen, stops automatic updates from it, and asks before it installs from it."))
	setSkew = config.NewDuration("component.index.clock_skew", 10*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3600_000), config.IsAdvanced(),
		config.Desc("Clock difference allowed", "An index made further in the future than this is refused."))
	setRevoked = config.NewEnum("component.index.revoked_action", "warn", []string{"warn", "stop"},
		config.Desc("When an installed version is revoked", "warn: a red banner and a notification; it keeps running, because stopping a router takes your sites down. stop: its instances are stopped as well."))
	setAuto = config.NewBool("component.index.auto_update", false,
		config.Desc("Update components automatically", "Install new versions from the index on their own. Never one that asks for more permissions, that comes with a replaced signing key that was only reviewed, or that failed before; never a pinned component."))
	setAutoDelay = config.NewDuration("component.index.auto_update_delay", 12*time.Hour, config.UnitOf("ms"), config.Range(0, 60*24*3600_000), config.IsAdvanced(),
		config.Desc("Wait before an automatic update", "How old a version must be, so a bad one is noticed and withdrawn first. A fix for a revoked version does not wait."))
	setMirror = config.NewString("component.index.mirror", "", config.CheckedBy(func(s string) error {
		if s != "" && httpsURL(s) == "" && !filepath.IsAbs(s) {
			return fmt.Errorf("%q must be an https address or the full path of a folder", s)
		}
		return nil
	}),
		config.Desc("Package mirror", "An https address or a folder that is asked first for packages, by checksum: <mirror>/<sha256>.kpkg. A mirror cannot change a package: its checksum and signature are checked anyway."))
	setMaxIndex = config.NewInt("component.index.max_bytes", 8<<20, config.UnitOf("bytes"), config.Range(1<<10, 256<<20), config.IsAdvanced(),
		config.Desc("Largest index", "An index file larger than this is not read further."))
	setFetchTimeout = config.NewDuration("component.index.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Index timeout", "How long reading an index may take."))
	setDownloadTimeout = config.NewDuration("component.index.download_timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(10_000, 24*3600_000), config.IsAdvanced(),
		config.Desc("Download timeout", "How long downloading a package from one address may take. After that the next address is tried."))
	setStall = config.NewDuration("component.index.stall_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Stalled download", "A download that receives nothing for this long is given up."))
	setRedirects = config.NewInt("component.index.max_redirects", 5, config.Range(0, 20), config.IsAdvanced(),
		config.Desc("Redirects followed", "How many redirects a download may take. Each must be https and lead to a public address."))
	setStart = config.NewDuration("component.index.start_timeout", time.Minute, config.UnitOf("ms"), config.Range(1000, 3600_000), config.IsAdvanced(),
		config.Desc("Time an updated component gets to start", "If its instances do not serve again within this time, Kild goes back to the version before."))
	setSettle = config.NewDuration("component.index.settle", 10*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced(),
		config.Desc("Time an updated component must stay up", "An update counts as done once the instances have served for this long without a crash."))
	setProgress = config.NewDuration("component.index.progress_interval", 250*time.Millisecond, config.UnitOf("ms"), config.Range(50, 10_000), config.IsAdvanced(),
		config.Desc("Download progress interval", "How often the progress of a download is sent to open dashboards."))
)

// source is one configured index.
type source struct {
	Official bool
	Location string // https address of index.json, or a folder
	Key      component.MinisignKey
}

// id names a source by its key: the floor belongs to who signs, not to where the file is.
func (s source) id() string { return shortHash([]byte(s.Key.String())) }

func (s source) folder() bool { return !strings.HasPrefix(s.Location, "https://") }

// parseSources reads component.index.urls. An official index that does not exist yet has no Location.
func parseSources(v string) ([]source, error) {
	var out []source
	seen := map[string]bool{}
	for _, item := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		src := source{Official: item == "official", Location: OfficialURL}
		key := OfficialKey
		if !src.Official {
			i := strings.LastIndexAny(item, " \t")
			if i < 0 {
				return nil, fmt.Errorf("%q has no public key. Write the address or folder, a space, and the index's key (RW…), which its owner publishes", item)
			}
			src.Location, key = strings.TrimSpace(item[:i]), item[i+1:]
			if httpsURL(src.Location) == "" && !filepath.IsAbs(src.Location) {
				return nil, fmt.Errorf("%q must be an https address or the full path of a folder on this server", src.Location)
			}
			if !src.folder() && strings.ContainsAny(src.Location, "?#") {
				return nil, fmt.Errorf("%q must end with the file: the signature is read from the same address with .minisig after it, so ? and # cannot be in it", src.Location)
			}
		}
		if src.Location != "" {
			k, err := component.ParseMinisignKey(key)
			if err != nil {
				return nil, err
			}
			src.Key = k
		}
		if seen[src.id()] {
			return nil, fmt.Errorf("%q is listed twice (the same key)", item)
		}
		seen[src.id()] = true
		out = append(out, src)
	}
	return out, nil
}
