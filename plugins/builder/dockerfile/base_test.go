package dockerfile

import (
	"slices"
	"testing"
)

// TestBaseRefs covers the base image list of a Dockerfile (D204): global ARGs
// and build-arg overrides, stage aliases, scratch, unresolved variables,
// implicit latest, pinned digests and duplicates.
func TestBaseRefs(t *testing.T) {
	text := `# syntax=docker/dockerfile:1
ARG GO=1.26
ARG DISTRO
ARG UNSET
FROM --platform=$BUILDPLATFORM golang:${GO} AS build
ARG LATE=ignored
RUN go build -o /app .
FROM build AS test
FROM ${DISTRO:-debian}:bookworm-slim AS run
FROM node@sha256:aaaa
FROM scratch
FROM $UNSET_NOT_DECLARED
FROM golang:${GO}
FROM localhost:5000/team/app
FROM registry.example.com:5000/base:2 as Final
FROM final
`
	got := BaseRefs(text, map[string]string{"GO": "1.27"})
	var refs []string
	for _, b := range got {
		refs = append(refs, b.GetRef()+"|"+b.GetDigest())
	}
	want := []string{
		"golang:1.27|",
		"debian:bookworm-slim|",
		"node|sha256:aaaa",
		"localhost:5000/team/app:latest|",
		"registry.example.com:5000/base:2|",
	}
	if !slices.Equal(refs, want) {
		t.Fatalf("BaseRefs:\n got %q\nwant %q", refs, want)
	}

	if got := BaseRefs("FROM ${IMG}\n", nil); len(got) != 0 {
		t.Fatalf("an unresolved reference is skipped, got %v", got)
	}
	if got := BaseRefs("ARG IMG=alpine\nFROM ${IMG:+busybox}\n", nil); len(got) != 1 || got[0].GetRef() != "busybox:latest" {
		t.Fatalf("${X:+alt} gives alt when X is set, got %v", got)
	}
}
