package source

import (
	"bytes"
	"strings"
	"testing"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Linux takes no argument over 128 KiB (MAX_ARG_STRLEN), and a RUN line is one
// argument of sh -c; Kild takes no inline Dockerfile over 64 KiB by default
// (deploy.build.dockerfile_inline_max_bytes, core/deploy).
const (
	maxArg    = 128 << 10
	maxInline = 64 << 10
)

// TestLargeFunctionBuilds: the Dockerfile stays small whatever the function's
// size, because its files go beside it (edge case 1). The deploy side is in
// core/deploy (TestFunctionFilesReachTheBuilder), the build in the presets job.
func TestLargeFunctionBuilds(t *testing.T) {
	for _, preset := range Presets {
		for _, size := range []int{200 << 10, 5 << 20} {
			m := sample(preset)
			m.Files = append(m.Files, &functionv1.File{Path: "data/large.txt", Content: bytes.Repeat([]byte("0123456789abcde\n"), size/16)})
			df, err := Dockerfile(&Config{}, m, 8080)
			if err != nil {
				t.Fatal(err)
			}
			if len(df) > maxInline {
				t.Errorf("%s: the Dockerfile of %d KB of files is %d bytes, over the %d an inline Dockerfile may have", preset, size>>10, len(df), maxInline)
			}
			for _, step := range strings.Split(strings.ReplaceAll(df, "\\\n", ""), "\n") {
				if len(step) >= maxArg {
					t.Errorf("%s: a RUN line of %d bytes: sh gets no argument over %d", preset, len(step), maxArg)
				}
			}
		}
	}
}
