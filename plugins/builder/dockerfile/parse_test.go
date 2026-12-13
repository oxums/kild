package dockerfile

import (
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	p := Parse(`# syntax=docker/dockerfile:1
FROM golang:1.26 AS build
RUN go build \
    -o /out/app .
EXPOSE 9999
FROM node:22.11-alpine
ARG NPM_TOKEN
EXPOSE 3000/tcp 8080
USER node
ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["node", "server.js"]
`)
	if p.Language != "node" || p.LanguageVersion != "22.11" {
		t.Errorf("language %q %q", p.Language, p.LanguageVersion)
	}
	if !slices.Equal(p.Ports, []uint32{3000, 8080}) {
		t.Errorf("ports %v: only the final stage counts", p.Ports)
	}
	if p.StartCommand != "docker-entrypoint.sh node server.js" {
		t.Errorf("start %q", p.StartCommand)
	}
	if len(p.Steps) != 9 || p.Steps[1].Command != "go build -o /out/app ." {
		t.Errorf("steps %v", p.Steps)
	}
	w := strings.Join(p.Warnings, "|")
	if !strings.Contains(w, "NPM_TOKEN") || strings.Contains(w, "root") || strings.Contains(w, "not pinned") {
		t.Errorf("warnings %q", w)
	}
	if w := strings.Join(Parse("FROM ubuntu\nCMD bash\n").Warnings, "|"); !strings.Contains(w, "not pinned") || !strings.Contains(w, "root") || !strings.Contains(w, "no port") {
		t.Errorf("warnings for a bare Dockerfile: %q", w)
	}
}
