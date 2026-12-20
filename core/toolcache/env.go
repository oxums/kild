package toolcache

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// File is a settings file a tool reads.
type File struct {
	ID      string `json:"id" doc:"The build secret id it is mounted under in Kild's builds (RUN --mount=type=secret,id=<id>,target=<path>)."`
	Path    string `json:"path" doc:"Where the tool looks for it."`
	Content string `json:"content"`
}

// Setup is how one tool reaches the gateway: variables, files and notes.
type Setup struct {
	Tool  string            `json:"tool"`
	Name  string            `json:"name"`
	URL   string            `json:"url" doc:"The tool's cache URL at the gateway."`
	Vars  map[string]string `json:"vars,omitempty"`
	Files []File            `json:"files,omitempty"`
	Notes []string          `json:"notes,omitempty"`
}

// SetupFor returns the settings for tool against the gateway at base (the
// server's URL, no trailing slash) with token. writes: the token may write.
func SetupFor(tool, base, token string, writes bool, project string) Setup {
	t, _ := Lookup(tool)
	u := strings.TrimRight(base, "/") + Base + tool
	s := Setup{Tool: tool, Name: t.Name, URL: u, Vars: map[string]string{}}
	http := strings.HasPrefix(u, "http://")
	switch tool {
	case "turbo":
		s.Vars["TURBO_API"] = u
		s.Vars["TURBO_TOKEN"] = token
		s.Vars["TURBO_TEAM"] = project
	case "nx":
		s.Vars["NX_SELF_HOSTED_REMOTE_CACHE_SERVER"] = u
		s.Vars["NX_SELF_HOSTED_REMOTE_CACHE_ACCESS_TOKEN"] = token
	case "bazel":
		upload := ""
		if !writes {
			upload = "build --remote_upload_local_results=false\n"
		}
		s.Files = []File{{ID: "kild_bazelrc", Path: "/etc/bazel.bazelrc (or add the lines to .bazelrc)",
			Content: "build --remote_cache=" + u + "\nbuild --remote_header=Authorization=Bearer " + token + "\nbuild --remote_local_fallback\n" + upload}}
		s.Notes = append(s.Notes, "Bazel prints a warning and builds locally when the cache cannot be reached.")
	case "gradle":
		insecure := ""
		if http {
			insecure = "\n            allowInsecureProtocol = true"
		}
		s.Files = []File{{ID: "kild_gradle_init", Path: "~/.gradle/init.d/kild-cache.gradle",
			Content: fmt.Sprintf(`gradle.settingsEvaluated { settings ->
    settings.buildCache {
        remote(HttpBuildCache) {
            url = '%s/'
            push = %t%s
            credentials {
                username = 'kild'
                password = '%s'
            }
        }
    }
}
`, u, writes, insecure, token)}}
		s.Notes = append(s.Notes, "Turn on caching with org.gradle.caching=true in gradle.properties (or --build-cache).")
	case "maven":
		s.Vars["MAVEN_OPTS"] = fmt.Sprintf("-Dmaven.build.cache.remote.enabled=true -Dmaven.build.cache.remote.url=%s -Dmaven.build.cache.remote.server.id=kild-cache -Dmaven.build.cache.remote.save.enabled=%t", u, writes)
		s.Files = []File{{ID: "kild_maven_settings", Path: "~/.m2/settings.xml (merge the <server> entry)",
			Content: "<settings>\n  <servers>\n    <server>\n      <id>kild-cache</id>\n      <username>kild</username>\n      <password>" + token + "</password>\n    </server>\n  </servers>\n</settings>\n"}}
		s.Notes = append(s.Notes, "Needs the maven-build-cache-extension in .mvn/extensions.xml.")
	case "ccache":
		s.Vars["CCACHE_REMOTE_STORAGE"] = u + "|bearer-token=" + token
		if !http {
			s.Notes = append(s.Notes, "ccache's HTTP storage does not speak HTTPS: set toolcache.endpoint to an http:// address of this server that the build reaches (a private network), or use a ccache remote storage helper.")
		}
		s.Notes = append(s.Notes, "ccache 4.4 or newer.")
	case "sccache":
		s.Vars["SCCACHE_WEBDAV_ENDPOINT"] = u
		s.Vars["SCCACHE_WEBDAV_TOKEN"] = token
		s.Vars["SCCACHE_WEBDAV_DISABLE_CREATE_DIR"] = "true" // no PROPFIND and MKCOL before every write
		if !writes {
			s.Vars["SCCACHE_WEBDAV_RW_MODE"] = "READ_ONLY"
		}
	case "go":
		s.Vars["GOCACHEPROG"] = "kild cacheprog"
		s.Vars["KILD_CACHE_URL"] = u
		s.Vars["KILD_CACHE_TOKEN"] = token
		s.Notes = append(s.Notes, "Go 1.24 or newer, with the kild CLI on the PATH. Entries are kept in a local directory too, so a cache that cannot be reached only slows the first build.")
	}
	return s
}

// Build is what decides a build's token.
type Build struct {
	Workspace, Project, Environment, Deployment string
	PR                                          string // the pull request number; "" when not one
	Fork                                        bool
	Protected                                   bool // the environment is protected
	Timeout                                     time.Duration
}

// ScopesFor applies the poisoning rule (D231): forks get nothing; pull
// requests read their own scope then shared and write their own; other
// builds write shared, unless toolcache.shared_write is "protected" and the
// environment is not, which then write a scope of the environment's own.
func (s *Service) ScopesFor(b Build) (read []string, write, why string) {
	switch {
	case b.Fork:
		return nil, "", "fork pull requests get no tool cache, so they can neither read the project's entries nor poison them"
	case b.PR != "":
		return []string{PRScope(b.PR), ScopeShared}, PRScope(b.PR), ""
	case SetSharedWrite.Get(s.o.Config, Chain(b.Workspace, b.Project)) == "protected" && !b.Protected:
		own := "env-" + b.Environment
		return []string{own, ScopeShared}, own, ""
	}
	return []string{ScopeShared}, ScopeShared, ""
}

// ForBuild returns the build secrets that set up every enabled tool, and
// log lines saying what was injected or why not. A problem only means the
// build runs without tool caches.
func (s *Service) ForBuild(ctx context.Context, b Build, base string) (map[string]string, []string) {
	chain := Chain(b.Workspace, b.Project)
	if !SetEnabled.Get(s.o.Config, chain) {
		return nil, nil
	}
	read, write, why := s.ScopesFor(b)
	if why != "" {
		return nil, []string{"Tool caches skipped: " + why + "."}
	}
	in, err := s.Pick(ctx, chain)
	if err != nil {
		return nil, []string{"Tool caches skipped: " + err.Error() + "."}
	}
	if ep := strings.TrimRight(SetEndpoint.Get(s.o.Config, config.Instance), "/"); ep != "" {
		base = ep
	}
	if base == "" {
		return nil, []string{"Tool caches skipped: Kild has no public URL builds can reach. Set toolcache.endpoint (or server.public_url)."}
	}
	var tools []string
	for _, t := range Tools {
		if t.InBuilds && t.enabled.Get(s.o.Config, chain) {
			tools = append(tools, t.ID)
		}
	}
	if len(tools) == 0 {
		return nil, nil
	}
	tok := s.Mint(Claims{Workspace: b.Workspace, Project: b.Project, Instance: in.ID, Read: read, Write: write, Tools: tools,
		Subject: b.Deployment, Expires: s.o.now().Add(b.Timeout + SetBuildGrace.Get(s.o.Config, config.Instance)).Unix()})
	out := map[string]string{"KILD_CACHE_TOKEN": tok}
	for _, id := range tools {
		st := SetupFor(id, base, tok, true, b.Project)
		for k, v := range st.Vars {
			out[k] = v
		}
		for _, f := range st.Files {
			out[f.ID] = f.Content
		}
	}
	names := make([]string, len(tools))
	for i, id := range tools {
		t, _ := Lookup(id)
		names[i] = t.Name
	}
	sort.Strings(names)
	return out, []string{fmt.Sprintf("Tool caches: %s, reading %s and writing %q (build secrets: TURBO_TOKEN, kild_bazelrc and the others; see the docs to mount them)", strings.Join(names, ", "), strings.Join(read, " then "), write)}
}
