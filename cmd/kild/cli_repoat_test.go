package main

import "testing"

func TestRepoAt(t *testing.T) {
	for in, want := range map[string][2]string{
		"acme/web":                           {"acme/web", ""},
		"acme/web@fix/login":                 {"acme/web", "fix/login"},
		"git@github.com:acme/web.git":        {"git@github.com:acme/web.git", ""},
		"git@github.com:acme/web@main":       {"git@github.com:acme/web", "main"},
		"ssh://git@git.local/acme/web":       {"ssh://git@git.local/acme/web", ""},
		"https://gitlab.com/a/b/c@release/1": {"https://gitlab.com/a/b/c", "release/1"},
		"web":                                {"web", ""},
	} {
		if r, b := repoAt(in); r != want[0] || b != want[1] {
			t.Errorf("%q is %q at %q", in, r, b)
		}
	}
}
