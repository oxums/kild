// Package gitauth signs git in to the one host that a repository is cloned from.
package gitauth

import (
	"encoding/base64"
	"net/url"
)

// Header is a git setting that sends user and password to the host of cloneURL
// and to no other, such as one that the repository's .lfsconfig or .gitmodules
// names. ok is false for a URL without a host, like one of SSH.
// https://git-scm.com/docs/git-config#Documentation/git-config.txt-httplturlgt
func Header(cloneURL, user, password string) (key, value string, ok bool) {
	u, err := url.Parse(cloneURL)
	if err != nil || u.Host == "" || password == "" {
		return "", "", false
	}
	return "http." + u.Scheme + "://" + u.Host + "/.extraHeader", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password)), true
}
