package dockerfile

import "testing"

// What is compiled depends on the arguments a Dockerfile takes, and never on the commit.
func TestRecipe(t *testing.T) {
	const text = "ARG BASE=debian\nFROM $BASE\nARG LIBPQ=15 KILD_GIT_COMMIT_SHA\nARG VERSION\nRUN install-libpq $LIBPQ\n"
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
