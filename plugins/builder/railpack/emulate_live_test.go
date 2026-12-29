//go:build linux

package railpack

// Builds for another processor (F11 of docs/36, D391) with a real BuildKit and
// nothing registered with the kernel: sh scripts/test-emulated-builds.sh

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/emulation"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/plugins/builder/dockerfile"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const hub = "mirror.gcr.io/library/" // Docker's own images, without the limits of Docker Hub and of public.ecr.aws

// machine is what uname -m says there.
var machine = map[string]string{"amd64": "x86_64", "arm64": "aarch64"}

func TestEmulatedBuilds(t *testing.T) {
	if os.Getenv("KILD_TEST_EMULATED_BUILDS") == "" {
		t.Skip("it fetches BuildKit and images: sh scripts/test-emulated-builds.sh")
	}
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
	if h := emulation.Here(emulation.Dir)[other]; h.Usable() {
		t.Fatalf("the kernel emulates %s already (%s), so this would prove nothing", other, h.Name)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("/var/tmp", "kild-em") // short: a unix socket is in there
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // the daemon outlives the builder on purpose
		b, _ := os.ReadFile(filepath.Join(dir, "_buildkit", "buildkitd.pid"))
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGTERM)
			time.Sleep(2 * time.Second)
		}
		_ = os.RemoveAll(dir)
	})
	client := func(name string, factory sdk.Factory) builderv1connect.BuilderServiceClient {
		p, err := factory(&sdk.Env{InstanceID: name, StateDir: filepath.Join(dir, name), Logger: slog.New(slog.NewTextHandler(t.Output(), nil))})
		if err == nil {
			err = p.Configure(ctx, json.RawMessage(`{"daemonStartSeconds":60,"maxParallel":8,"mirrors":false,"emulatorHangSeconds":15}`))
		}
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		p.Mount(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return builderv1connect.NewBuilderServiceClient(srv.Client(), srv.URL)
	}
	files, rail := client("d", dockerfile.New), client("r", New)
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	// build gives what the log said and which platform the pushed image is for.
	build := func(t *testing.T, c builderv1connect.BuilderServiceClient, name, platform string, src *builderv1.Source) (log, made string, err error) {
		t.Helper()
		// A new ID for each try: a build that ended is played back to whoever asks for its ID again.
		req := &builderv1.BuildRequest{BuildId: name + strconv.FormatInt(time.Now().UnixNano(), 36), Source: src, ImageRef: host + "/kild/" + name + ":a"}
		if platform != "" {
			req.Platforms = []string{"linux/" + platform}
		}
		began := time.Now()
		st, err := c.Build(ctx, connect.NewRequest(req))
		if err != nil {
			return "", "", err
		}
		defer func() { _ = st.Close() }()
		for st.Receive() {
			if s := st.Msg().GetLog().GetText(); s != "" {
				t.Log(s)
				log += s + "\n"
			}
			if r := st.Msg().GetResult(); r != nil {
				made = strings.Join(r.Platforms, " ")
			}
		}
		t.Logf("%s took %s: %v", name, time.Since(began).Round(time.Second), st.Err())
		return log, made, st.Err()
	}
	inline := func(text string) *builderv1.Source { return &builderv1.Source{DockerfileInline: text} }
	is := `RUN test "$(uname -m)" = ` + machine[other] + "\n"

	t.Run("apps", func(t *testing.T) {
		for name, text := range map[string]string{
			// Compiled under emulation, and by the machine's own compiler for the other processor: both start there.
			"go": "FROM " + hub + "golang:1.26-alpine AS slow\nWORKDIR /src\nCOPY <<EOF main.go\npackage main\nimport \"runtime\"\nfunc main() { println(\"hello from \" + runtime.GOARCH) }\nEOF\n" +
				is + "RUN go build -o /app main.go\n" +
				"FROM --platform=$BUILDPLATFORM " + hub + "golang:1.26-alpine AS fast\nARG TARGETARCH\nWORKDIR /src\nCOPY --from=slow /src/main.go .\n" +
				`RUN test "$(uname -m)" = ` + machine[runtime.GOARCH] + "\nRUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -o /app main.go\n" +
				"FROM " + hub + "alpine:3.20\nCOPY --from=slow /app /slow\nCOPY --from=fast /app /fast\n" + is + "RUN /slow && /fast\n",
			"node": "FROM " + hub + "node:24-alpine\nWORKDIR /app\n" + is + "RUN npm init -y && npm install --no-fund --no-audit is-odd\n" +
				`RUN node -e "console.log('hello from', process.arch, require('is-odd')(3))"` + "\n",
			"python": "FROM " + hub + "python:3.13-alpine\n" + is + "RUN pip install --no-cache-dir six\n" + `RUN python -c "import platform, six; print('hello from', platform.machine())"` + "\n",
			// The recipes of guides/build-machines.mdx for compilers that need more than one variable.
			"rust": "FROM --platform=$BUILDPLATFORM " + hub + "rust:1.92-alpine AS build\nARG TARGETARCH\nWORKDIR /src\nCOPY <<EOF src/main.rs\nfn main() { println!(\"hello from {}\", std::env::consts::ARCH) }\nEOF\n" +
				"COPY <<EOF Cargo.toml\n[package]\nname = \"my-app\"\nversion = \"0.1.0\"\nedition = \"2024\"\nEOF\n" +
				"RUN case $TARGETARCH in amd64) cpu=x86_64 ;; arm64) cpu=aarch64 ;; *) exit 1 ;; esac; target=$cpu-unknown-linux-musl; rustup target add $target && " +
				"RUSTFLAGS=\"-C linker=rust-lld\" cargo build --release --target $target && cp target/$target/release/my-app /app\n" +
				"FROM " + hub + "alpine:3.20\nCOPY --from=build /app /app\n" + is + "RUN /app\n",
			"dotnet": "FROM --platform=$BUILDPLATFORM mcr.microsoft.com/dotnet/sdk:10.0-alpine AS build\nARG TARGETARCH\nWORKDIR /src\n" +
				"RUN dotnet new console -n my-app -o . && dotnet publish -a $TARGETARCH -o /app\n" +
				"FROM " + hub + "alpine:3.20\nCOPY --from=build /app /app\nRUN test \"$(od -An -tx1 -j18 -N1 /app/my-app | tr -d ' ')\" = " + map[string]string{"amd64": "3e", "arm64": "b7"}[other] + " && echo hello from /app\n",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				log, made, err := build(t, files, name, other, inline(text))
				for try := 1; try < 6 && err != nil && strings.Contains(err.Error(), "429 Too Many Requests"); try++ {
					time.Sleep(time.Duration(try) * 10 * time.Second) // the registry's limit, which all runners share
					log, made, err = build(t, files, name, other, inline(text))
				}
				if err != nil || made != "linux/"+other || !strings.Contains(log, "hello from ") {
					t.Fatalf("%v, an image for %q", err, made)
				}
			})
		}
		t.Run("railpack", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("it runs without root at the same time, and both would use /tmp/railpack")
			}
			t.Parallel()
			_, made, err := build(t, rail, "railpack", other, app(t, dir))
			if err != nil || made != "linux/"+other {
				t.Fatalf("%v, an image for %q", err, made)
			}
		})
	})

	t.Run("a crash", func(t *testing.T) {
		// As the step's only program it never ends, and Kild stops it. Below a shell it ends with the code of the signal.
		_, _, err := build(t, files, "hang", other, inline("FROM "+hub+"alpine:3.20\nRUN kill -SEGV $$\n"))
		if err == nil || !strings.Contains(err.Error(), "A program crashed under emulation: this step ran for "+other) || !strings.Contains(err.Error(), "emulatorHangSeconds") {
			t.Errorf("a step that hangs: %v", err)
		}
		const crash = "RUN sh -c 'kill -SEGV $$'; exit $?\n"
		if _, _, err := build(t, files, "crash", other, inline("FROM "+hub+"alpine:3.20\n"+crash)); err == nil || !strings.Contains(err.Error(), "A program crashed under emulation (exit code 139): this step ran for "+other) {
			t.Errorf("under emulation: %v", err)
		}
		if _, _, err := build(t, files, "crash-own", other, inline("FROM --platform=$BUILDPLATFORM "+hub+"alpine:3.20 AS b\n"+crash+"FROM "+hub+"alpine:3.20\nCOPY --from=b /etc/passwd /x\n")); err == nil || strings.Contains(err.Error(), "crashed under emulation") {
			t.Errorf("on the machine's own processor: %v", err)
		}
	})
	t.Run("a base image for one processor", func(t *testing.T) {
		if _, made, err := build(t, files, "lone", "", inline("FROM "+hub+"alpine:3.20\nRUN touch /x\n")); err != nil || made != "linux/"+runtime.GOARCH {
			t.Fatalf("%v, an image for %q", err, made)
		}
		log, _, err := build(t, files, "on-lone", other, inline("FROM "+host+"/kild/lone:a\nRUN echo it ran\n"))
		if err == nil || !strings.Contains(err.Error(), "/kild/lone:a has no "+other+" build. Start FROM an image that has one") || strings.Contains(log, "it ran\n") {
			t.Errorf("%v", err)
		}
	})
}

// app is a small Node app as an archive.
func app(t *testing.T, dir string) *builderv1.Source {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, text := range map[string]string{
		"package.json": `{"name":"hello","version":"1.0.0","scripts":{"build":"node -e \"console.log(process.arch)\"","start":"node index.js"},"dependencies":{"is-odd":"3.0.1"}}`,
		"index.js":     `require("http").createServer((_, r) => r.end(String(require("is-odd")(3)))).listen(process.env.PORT || 3000)`,
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(text))
	}
	_ = tw.Close()
	_ = gz.Close()
	file := filepath.Join(dir, "app.tar.gz")
	if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b.Bytes())
	return &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: "file://" + file, Digest: "sha256:" + hex.EncodeToString(sum[:])}}}
}
