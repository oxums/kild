package main

import (
	"context"
	"io"
	"net/http"
	"testing"
)

func TestFetchPreviews(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/prj_1/previews" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"previews":[{"environmentId":"env_9","name":"pr-7","number":7,"headSha":"0123456789","fork":true,"state":"awaiting_approval","urls":[]}],"settings":{"enabled":true,"baseEnvironment":"production"}}`)
	})
	ps, on, err := fetchPreviews(context.Background(), c, "prj_1")
	if err != nil || !on || len(ps) != 1 || ps[0].Number != 7 || !ps[0].Fork || ps[0].State != "awaiting_approval" {
		t.Fatalf("got %+v on=%v err=%v", ps, on, err)
	}
	if shortSHA(ps[0].HeadSHA) != "0123456" || shortSHA("abc") != "abc" {
		t.Fatal("shortSHA")
	}
}
