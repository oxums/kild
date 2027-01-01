package tracectx

import (
	"net/http"
	"reflect"
	"testing"
)

func TestHeaders(t *testing.T) {
	got := map[string]string{}
	Headers(got, Response, http.Header{"Content-Type": {"text/html"}, "Set-Cookie": {"a=secret"}, "Vary": {"a", "b"}}, Names("Content-Type, set-cookie,vary, x-kild-token,etag"))
	if want := map[string]string{"http.response.header.content-type": "text/html", "http.response.header.vary": "a, b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
