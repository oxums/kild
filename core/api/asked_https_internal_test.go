package api

import (
	"net/http/httptest"
	"testing"
)

func TestAskedHTTPS(t *testing.T) {
	for _, c := range []struct {
		header, value string
		want          bool
	}{
		{"X-Test", "", false},
		{"X-Forwarded-Proto", "https", true},
		{"X-Forwarded-Proto", "http", false},
		{"Cf-Visitor", `{"scheme":"https"}`, true},
		{"Cf-Visitor", `{"scheme":"http"}`, false},
		{"Origin", "https://kild.example.com", true},
		{"Origin", "https://other.example.com", false},
		{"Origin", "http://kild.example.com", false},
		{"Referer", "https://kild.example.com/p/1", true},
		{"Referer", "https://kild.example.com.evil.test/", false},
	} {
		r := httptest.NewRequest("GET", "http://kild.example.com/v1/x", nil)
		r.Header.Set(c.header, c.value)
		if got := askedHTTPS(r); got != c.want {
			t.Errorf("%s: %s = %v, want %v", c.header, c.value, got, c.want)
		}
	}
}
