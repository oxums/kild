package update

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"

	"github.com/lu2000luk/kild/core/initsys"
)

// Release is one published version.
type Release struct {
	Version   string    `json:"version"`
	Channel   string    `json:"channel" enum:"stable,beta,nightly"`
	Notes     string    `json:"notes,omitempty" doc:"Release notes (Markdown)."`
	URL       string    `json:"url,omitempty" doc:"The release page, for people."`
	Published time.Time `json:"published,omitzero"`
}

// Source finds releases and their files. The layout matches scripts/install.sh:
//
//	<base>/v<version>/kild_<version>_linux_<arch>.tar.gz  the binary at the archive root
//	<base>/v<version>/SHA256SUMS                          "<sha256>  <file>" lines
//	<base>/v<version>/SHA256SUMS.sigstore.json            cosign bundle (or .sig + .pem)
//	<base>/v<version>/NOTES.md                            release notes (mirrors, optional)
//	<base>/<channel>.txt                                  the channel's version (mirrors)
//	<base>/releases.json                                  {"releases":[{"version","published"}]}: every
//	                                                      release with its time, for update.stable_delay
//
// With no base URL, GitHub releases of update.github.repo are used and the
// channels come from the release list (one API call per check).
type Source struct {
	Base   string // "": GitHub
	Repo   string
	API    string
	Client *http.Client
}

// DefaultBaseURL is the download site the release workflow published this
// build to (-X …/core/update.DefaultBaseURL=…); empty means GitHub releases.
var DefaultBaseURL string

// NewSource reads the trusted settings (environment and defaults only).
func NewSource() *Source {
	r := trustedConfig()
	c := config.Instance
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	base := SetBaseURL.Get(r, c)
	if base == "" {
		base = DefaultBaseURL
	}
	return &Source{
		Base:   strings.TrimRight(base, "/"),
		Repo:   SetGitHubRepo.Get(r, c),
		API:    strings.TrimRight(SetGitHubAPI.Get(r, c), "/"),
		Client: &http.Client{Transport: t, Timeout: SetHTTPTimeout.Get(r, c)},
	}
}

// tokenFix says where a GitHub token goes on this host's init system.
func tokenFix() string {
	fix, cmd := initsys.Host().SetEnv("kild", "GITHUB_TOKEN=<token>")
	return fix + " (" + cmd + ")"
}

// trustedConfig resolves defaults and KILD_* environment variables only (see trusted).
func trustedConfig() *config.Resolver { return config.NewResolver(nil, nil) }

// DownloadBase is the URL release directories hang off.
func (s *Source) DownloadBase() string {
	if s.Base != "" {
		return s.Base
	}
	return "https://github.com/" + s.Repo + "/releases/download"
}

// Dir is the URL of version's release directory.
func (s *Source) Dir(version string) string { return s.DownloadBase() + "/v" + version }

// ArchiveName is the release archive for arch.
func ArchiveName(version, arch string) string {
	return "kild_" + version + "_linux_" + arch + ".tar.gz"
}

// Latest is the newest release channel offers.
func (s *Source) Latest(ctx context.Context, channel string) (Release, error) {
	return s.LatestAged(ctx, channel, 0, time.Now())
}

// LatestAged is Latest, skipping stable releases published less than minAge
// before now (update.stable_delay). A release without a known time is never
// held. When every candidate is held it returns a CodeHeld error.
func (s *Source) LatestAged(ctx context.Context, channel string, minAge time.Duration, now time.Time) (Release, error) {
	var (
		best  Release
		bestV Version
		found bool
		held  *Release
	)
	consider := func(r Release) {
		v, ok := ParseVersion(r.Version)
		if !ok || !channelAllows(channel, v.Channel()) {
			return
		}
		if minAge > 0 && v.Channel() == "stable" && !r.Published.IsZero() && now.Sub(r.Published) < minAge {
			if held == nil || v.Compare(mustVersion(held.Version)) > 0 {
				held = &r
			}
			return
		}
		if !found || v.Compare(bestV) > 0 {
			r.Version, r.Channel = v.Raw, v.Channel()
			best, bestV, found = r, v, true
		}
	}
	if s.Base == "" {
		rels, err := s.github(ctx)
		if err != nil {
			return Release{}, err
		}
		for _, r := range rels {
			consider(r)
		}
	} else if list, err := s.history(ctx, now); err == nil {
		for _, r := range list {
			r.URL = s.Dir(strings.TrimPrefix(r.Version, "v"))
			consider(r)
		}
	} else if !IsCode(err, CodeNoRelease) {
		return Release{}, err
	} else {
		for _, ch := range []string{"stable", "beta", "nightly"} {
			if !channelAllows(channel, ch) {
				continue
			}
			b, err := s.fetch(ctx, pointerURL(ctx, s.Base+"/"+ch+".txt", now), 1<<10)
			if IsCode(err, CodeNoRelease) {
				continue // a mirror need not publish every channel
			}
			if err != nil {
				return Release{}, err
			}
			ver := strings.TrimPrefix(strings.TrimSpace(firstLine(b)), "v")
			consider(Release{Version: ver, URL: s.Dir(ver)})
		}
	}
	if s.Base != "" {
		if found {
			if notes, err := s.fetch(ctx, s.Dir(best.Version)+"/NOTES.md", 256<<10); err == nil {
				best.Notes = string(notes)
			}
		}
	}
	if !found && held != nil {
		wait := held.Published.Add(minAge).Sub(now).Round(time.Minute)
		return Release{}, &Error{Code: CodeHeld, What: "kild " + held.Version + " is newer, but too new to offer yet",
			Why: "stable releases are offered " + minAge.String() + " after they come out (update.stable_delay); this one in " + wait.String(),
			Fix: "wait, or install it now: sudo kild update --version " + held.Version}
	}
	if !found {
		where := s.DownloadBase()
		if s.Base != "" {
			where = s.Base + "/" + channel + ".txt"
		}
		return Release{}, &Error{Code: CodeNoRelease, What: "no " + channel + " release of kild was found",
			Why: "nothing at " + where + " names a " + channel + " version",
			Fix: "pick another channel (update.channel) or check update.base_url; releases: https://github.com/" + s.Repo + "/releases"}
	}
	return best, nil
}

func mustVersion(s string) Version { v, _ := ParseVersion(s); return v }

type scheduledKey struct{}

// Scheduled marks ctx as an automatic check (see pointerURL).
func Scheduled(ctx context.Context) context.Context {
	return context.WithValue(ctx, scheduledKey{}, true)
}

// pointerURL adds ?date= to a file that changes between releases, so a CDN cache
// cannot hide a new one: scheduled checks use the UTC day (one fresh copy a day),
// manual ones the Unix time rounded down to the minute.
func pointerURL(ctx context.Context, u string, now time.Time) string {
	d := strconv.FormatInt(now.Truncate(time.Minute).Unix(), 10)
	if auto, _ := ctx.Value(scheduledKey{}).(bool); auto {
		d = now.UTC().Format("2006-01-02")
	}
	return u + "?date=" + d
}

// history reads <base>/releases.json; CodeNoRelease when the mirror has none.
func (s *Source) history(ctx context.Context, now time.Time) ([]Release, error) {
	b, err := s.fetch(ctx, pointerURL(ctx, s.Base+"/releases.json", now), 4<<20)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Releases []Release `json:"releases"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, &Error{Code: CodeNetwork, Err: err, What: "the release list could not be read",
			Why: s.Base + "/releases.json is not valid JSON: " + err.Error(), Fix: "check the file (curl -fsS " + s.Base + "/releases.json); the release workflow writes it"}
	}
	return doc.Releases, nil
}

type ghRelease struct {
	Tag        string    `json:"tag_name"`
	Draft      bool      `json:"draft"`
	Body       string    `json:"body"`
	HTMLURL    string    `json:"html_url"`
	Published  time.Time `json:"published_at"`
	Prerelease bool      `json:"prerelease"`
}

func (s *Source) github(ctx context.Context) ([]Release, error) {
	b, err := s.fetch(ctx, s.API+"/repos/"+s.Repo+"/releases?per_page=50", 8<<20)
	if err != nil {
		return nil, err
	}
	var list []ghRelease
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, &Error{Code: CodeNetwork, Err: err, What: "the GitHub release list could not be read",
			Why: err.Error(), Fix: "retry later; a proxy may have replaced the answer (curl -fsS " + s.API + "/repos/" + s.Repo + "/releases)"}
	}
	out := make([]Release, 0, len(list))
	for _, r := range list {
		if !r.Draft {
			out = append(out, Release{Version: strings.TrimPrefix(r.Tag, "v"), Notes: r.Body, URL: r.HTMLURL, Published: r.Published})
		}
	}
	return out, nil
}

// Notes is version's release with its notes: NOTES.md on a mirror, the release body on GitHub.
func (s *Source) Notes(ctx context.Context, version string) (Release, error) {
	version = strings.TrimPrefix(version, "v")
	if s.Base != "" {
		b, err := s.fetch(ctx, s.Dir(version)+"/NOTES.md", 256<<10)
		if err != nil {
			return Release{}, err
		}
		return Release{Version: version, Notes: string(b), URL: s.Dir(version)}, nil
	}
	rels, err := s.github(ctx)
	if err != nil {
		return Release{}, err
	}
	for _, r := range rels {
		if r.Version == version {
			return r, nil
		}
	}
	return Release{}, &Error{Code: CodeNoRelease, What: "no release notes for kild " + version,
		Why: "the newest 50 releases of " + s.Repo + " on GitHub do not include v" + version,
		Fix: "read them on https://github.com/" + s.Repo + "/releases"}
}

// Sums downloads version's SHA256SUMS and returns file name → sha256, plus the raw file.
func (s *Source) Sums(ctx context.Context, version string) (map[string]string, []byte, error) {
	raw, err := s.fetch(ctx, s.Dir(version)+"/SHA256SUMS", 1<<20)
	if err != nil {
		return nil, nil, err
	}
	return ParseSums(raw), raw, nil
}

// ParseSums reads "<sha256>  <file>" lines (sha256sum's output, "*" binary marker allowed).
func ParseSums(raw []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return out
}

// fetch GETs a small file. A 404 is CodeNoRelease; other failures say why.
func (s *Source) fetch(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &Error{Code: CodeBadRequest, Err: err, What: "bad release URL " + url, Why: err.Error(),
			Fix: "set update.base_url to an http(s) URL, e.g. KILD_UPDATE_BASE_URL=https://releases.example.com/kild"}
	}
	if strings.HasPrefix(url, s.API+"/") {
		req.Header.Set("Accept", "application/vnd.github+json")
		if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, netErr(url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, &Error{Code: CodeNoRelease, What: "not found: " + url, Why: "the release server answered 404",
			Fix: "check the version (kild update check) and update.base_url"}
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) && strings.HasPrefix(url, s.API+"/"):
		return nil, &Error{Code: CodeNetwork, What: "GitHub refused the release list (rate limit)",
			Why: "anonymous GitHub API calls are limited to 60 an hour per address, and this address used them up",
			Fix: "wait an hour, or give the server a token: " + tokenFix()}
	case resp.StatusCode != http.StatusOK:
		return nil, &Error{Code: CodeNetwork, What: fmt.Sprintf("the release server answered %s for %s", resp.Status, url),
			Why: "it is down, or update.base_url points at the wrong place", Fix: "retry later, or check: curl -fsSI " + url}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, netErr(url, err)
	}
	if int64(len(b)) > maxBytes {
		return nil, &Error{Code: CodeNetwork, What: url + " is larger than expected", Why: fmt.Sprintf("over %d bytes: not a release file", maxBytes),
			Fix: "check update.base_url points at a kild release mirror"}
	}
	return b, nil
}

func netErr(url string, err error) *Error {
	host := url
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host, _, _ = strings.Cut(host, "/")
	e := &Error{Code: CodeNetwork, Err: err, What: "cannot reach the release server " + host, Why: err.Error(),
		Fix: "check the network and proxy (HTTPS_PROXY is honoured): curl -fsSI " + url + ". Offline hosts: copy the release over and run sudo kild update apply --file kild_<version>_linux_<arch>.tar.gz"}
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.As(err, &dns):
		e.Why = "the name " + dns.Name + " does not resolve (no internet, or DNS is broken)"
	case errors.As(err, &ne) && ne.Timeout():
		e.Why = "no answer in time (update.http.timeout); a firewall may drop the traffic"
	}
	return e
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(s)
}
