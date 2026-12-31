package coding

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/gitauth"
)

var scpURL = regexp.MustCompile(`^[^/@\s]+@([^:/\s]+):(.+)$`)

// splitRepo takes apart what people paste: a name, a clone URL, or the address of any page of a repository.
// host is "" for a name. An address may go on after the repository (acme/web/pulls), which only its forge can tell
// from a group in a group.
func splitRepo(text string) (host, path string) {
	path = strings.TrimSpace(text)
	if m := scpURL.FindStringSubmatch(path); m != nil && !strings.Contains(path, "://") {
		host, path = m[1], m[2]
	} else {
		if first, _, _ := strings.Cut(path, "/"); !strings.Contains(path, "://") && strings.Contains(first, ".") && strings.Count(strings.Trim(path, "/"), "/") >= 2 {
			path = "https://" + path // github.com/acme/web
		}
		if u, err := url.Parse(path); err == nil && u.Host != "" {
			host, path = u.Hostname(), u.Path
		}
	}
	path = strings.Trim(path, "/")
	if host != "" {
		path, _, _ = strings.Cut(path, "/-/") // GitLab has every page of a repository behind it
	}
	return strings.ToLower(host), strings.TrimSuffix(path, ".git")
}

// RepoHost is the host that a repository's address names, or "" for a name.
func RepoHost(text string) string {
	host, _ := splitRepo(text)
	return host
}

// cloneAuth is git's option that signs in to the host a repository is cloned
// from, for one command.
func cloneAuth(cred *sourcev1.IssueCloneCredentialsResponse) string {
	k, v, ok := gitauth.Header(cred.CloneUrl, cred.Username, cred.Password)
	if !ok {
		return ""
	}
	return " -c " + shellQuote(k+"="+v)
}

// Pick finds the source provider and the full name of a repository somebody
// typed, pasted or picked. want is the provider they picked it from, or "".
// may says whether they may use one: no other is asked, so nobody learns from
// it what is there. Every one that can open pull requests is asked whether
// the repository is its own.
func (s *Service) Pick(ctx context.Context, env Env, want, text string, may func(source string) error) (source, repository string, err error) {
	if !Enabled(s.Config, env.chain()) {
		return "", "", errOff
	}
	host, repo := splitRepo(text)
	bad := fmt.Errorf("%w: %q is not a repository: give it as owner/name (acme/web), or paste its URL", store.ErrInvalid, text)
	if host == "" && !repoName.MatchString(repo) {
		return "", "", bad
	}
	able, down := []string{want}, []string(nil)
	if want == "" {
		if able, down, err = s.able(ctx); err != nil {
			return "", "", err
		}
	}
	var denied error
	able = slices.DeleteFunc(able, func(id string) bool {
		no := may(id)
		denied = cmp.Or(denied, no)
		return no != nil
	})
	if len(able) == 0 {
		return "", "", denied
	}
	if host == "" && len(able) == 1 {
		return able[0], repo, nil
	}
	asks := []string{repo}
	if parts := strings.Split(repo, "/"); host != "" && len(parts) > 2 { // the address of a page, unless there are groups in groups
		asks = append(asks, strings.Join(parts[:2], "/"))
	}
	asks = slices.DeleteFunc(asks, func(r string) bool { return !repoName.MatchString(r) })
	if len(asks) == 0 {
		return "", "", bad
	}
	var failed error // of the provider whose host it is
	for _, id := range able {
		c, err := s.Sources.Source(id)
		if err != nil {
			if want != "" {
				return "", "", fmt.Errorf("%w: %s is not running (%w): start it in Settings → Components", store.ErrInvalid, id, err)
			}
			continue
		}
		for _, repo := range asks {
			ask := repo
			if host != "" {
				ask = "https://" + host + "/" + repo
			}
			res, err := c.Validate(ctx, connect.NewRequest(&sourcev1.ValidateRequest{Repository: ask}))
			if err != nil {
				failed = cmp.Or(failed, fmt.Errorf("%s could not look for %s: %w", id, repo, err))
				continue
			}
			errs := res.Msg.GetDiagnostics().GetErrors()
			if len(errs) == 0 {
				return id, repo, nil
			}
			if errs[0].Code != "format" { // format: not one of its addresses
				failed = cmp.Or(failed, fmt.Errorf("%w: %s", store.ErrInvalid, errs[0].Message))
			}
		}
	}
	switch {
	case host == "":
		return able[0], repo, nil // nobody knows it: the first one says why when it clones
	case failed != nil:
		return "", "", failed
	case len(down) > 0:
		return "", "", fmt.Errorf("%w: no source provider that runs opens pull requests on %s, and %s does not run. Start it in Settings → Components, or connect %s there", store.ErrInvalid, host, strings.Join(down, ", "), host)
	case denied != nil:
		return "", "", denied
	}
	return "", "", fmt.Errorf("%w: no source provider here opens pull requests on %s. Connect it in Settings → Components (g/github, g/gitlab or g/gitea with the address of %s), or pick a repository from the list", store.ErrInvalid, host, host)
}
