package dockerfile

import (
	"strings"
	"testing"
)

// What is compiled depends on the arguments a Dockerfile takes, and never on the commit.
func TestRecipe(t *testing.T) {
	const text = "ARG BASE=debian\nFROM $BASE\nARG LIBPQ=15 KILD_GIT_COMMIT_SHA\nARG VERSION\nRUN install-libpq $LIBPQ\n"
	recipe := func(text string, args map[string]string) string { all, _ := Recipe(text, args); return all }
	one := recipe(text, map[string]string{"LIBPQ": "15", "KILD_GIT_COMMIT_SHA": "0a1b", "VERSION": "v1-0a1b", "OTHER": "1"})
	if two := recipe(text, map[string]string{"LIBPQ": "15", "KILD_GIT_COMMIT_SHA": "2c3d", "VERSION": "v1-2c3d", "OTHER": "2"}); two != one {
		t.Errorf("another commit: %s\n%s", one, two)
	}
	for name, v := range map[string]string{"LIBPQ": "16", "BASE": "alpine"} {
		args := map[string]string{"LIBPQ": "15", "KILD_GIT_COMMIT_SHA": "0a1b", "VERSION": "v1-0a1b"}
		if args[name] = v; recipe(text, args) == one {
			t.Errorf("%s does not count", name)
		}
	}
}

// What pnpm's store depends on is the system alone, not an address that each pull request
// has for itself.
func TestSystem(t *testing.T) {
	const text = "ARG BASE=debian\nFROM $BASE\nARG LIBPQ=15\nARG NEXT_PUBLIC_URL\nRUN apt-get install -y \\\n  libpq-dev=${LIBPQ}\nRUN pnpm install\n"
	system := func(text string, args map[string]string) string { _, s := Recipe(text, args); return s }
	one := system(text, map[string]string{"NEXT_PUBLIC_URL": "https://a"})
	if system(text+"EXPOSE 3000\n", map[string]string{"NEXT_PUBLIC_URL": "https://pr-7"}) != one {
		t.Error("another address or step counts")
	}
	for name, two := range map[string]string{"base": system(text, map[string]string{"BASE": "alpine"}), "version": system(text, map[string]string{"LIBPQ": "16"}),
		"its default": system(strings.ReplaceAll(text, "15", "16"), nil), "package": system(strings.ReplaceAll(text, "libpq-dev", "libssl-dev"), nil)} {
		if two == one {
			t.Errorf("the %s does not count", name)
		}
	}
}
