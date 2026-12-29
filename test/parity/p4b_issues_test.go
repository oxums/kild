package parity

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// Errors, grouped (docs/36, D375) through the public API: a service that throws
// while it starts prints a trace through c/fake, and it is found on the
// deployment that brought it.

type parityIssue struct {
	ID, Type, Message, File, Status string
	Count                           int64
	FirstIn, ReturnedIn             *struct{ ID string }
}

func TestIssuesNewInDeployment(t *testing.T) {
	c := item(t, "issues.deployment")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"restartPolicy": "never"}, nil)
	p.deployOne(t, id)
	p.update(t, id, map[string]any{"config": map[string]any{"simulateCrash": true}})
	p.apply(t, true, "this one throws")
	bad := p.waitStatus(t, id, "flagged as a failed deploy", func(s status) bool { return s.LastDeployFailed }).FailedDeploymentID

	var brought struct{ Items []parityIssue }
	eventually(t, func() string { return "the deployment brought no error: " + toJSON(brought) }, func() bool {
		c.ok(t, "GET", "/v1/deployments/"+bad+"/issues", nil, &brought)
		brought.Items = crashes(brought.Items)
		return len(brought.Items) == 1
	})
	i := brought.Items[0]
	if i.Type != "Error" || !strings.Contains(i.Message, "simulated crash") || i.File != "/app/server.js" || i.FirstIn == nil || i.FirstIn.ID != bad {
		t.Fatalf("the error: %+v", i)
	}

	// Resolved, and deployed again with the error still in it: it is back, as the same one.
	path := "/v1/projects/" + p.ID + "/issues/" + i.ID
	c.ok(t, "PATCH", path, map[string]any{"status": "resolved", "resolvedIn": bad}, nil)
	c.ok(t, "POST", "/v1/resources/"+id+"/redeploy", nil, nil)
	eventually(t, func() string { return "a resolved error did not come back: " + toJSON(i) }, func() bool {
		c.ok(t, "GET", path, nil, &i)
		return i.Status == "open"
	})
	if i.Count < 2 || i.ReturnedIn == nil || i.ReturnedIn.ID == bad {
		t.Fatalf("back: %+v", i)
	}
	var all struct{ Items []parityIssue }
	if c.ok(t, "GET", "/v1/projects/"+p.ID+"/issues?status=all", nil, &all); len(crashes(all.Items)) != 1 {
		t.Fatalf("one error is not one entry: %+v", all.Items)
	}
}

// crashes leaves out the errors c/fake makes up for its logs ("connection reset by peer").
func crashes(items []parityIssue) []parityIssue {
	return slices.DeleteFunc(slices.Clone(items), func(i parityIssue) bool { return !strings.Contains(i.Message, "simulated crash") })
}

func TestIssuesOpenTelemetry(t *testing.T) {
	c := item(t, "issues.otlp")
	p := newProject(t, c)
	id := p.service(t, "api", nil, nil)
	p.deployOne(t, id)
	o := otlpOf(t, c, id)
	// Longer than telemetry.otlp.max_value_length: the cause at the end must be read all the same.
	stack := "java.lang.RuntimeException: loading orders failed\n" + strings.Repeat("\tat org.springframework.web.Filter.doFilter(Filter.java:101)\n", 100) +
		"Caused by: java.sql.SQLException: no route to host\n\tat com.shop.Db.open(Db.java:17)"
	send := func(at time.Time) {
		req := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", "api")}},
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{TimeUnixNano: uint64(at.UnixNano()), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR,
				Body:       &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "request failed"}},
				Attributes: []*commonpb.KeyValue{str("exception.type", "java.lang.RuntimeException"), str("exception.message", "loading orders failed"), str("exception.stacktrace", stack)}}}}},
		}}}
		if code, body := o.post(t, "/v1/logs", "application/x-protobuf", o.auth(), mustProto(t, req)); code != 200 {
			t.Fatalf("OTLP logs: %d %s", code, body)
		}
	}
	send(time.Now())
	send(time.Now())
	var pg struct{ Items []parityIssue }
	eventually(t, func() string { return "OpenTelemetry's exception is not listed: " + toJSON(pg) }, func() bool {
		c.ok(t, "GET", "/v1/projects/"+p.ID+"/issues?service="+id, nil, &pg)
		return len(pg.Items) == 1 && pg.Items[0].Count == 2
	})
	if i := pg.Items[0]; i.Type != "java.sql.SQLException" || i.File != "Db.java" {
		t.Fatalf("the innermost error names it: %+v", i)
	}
}

// TestIssuesFromSDK sends what a Vite app in Chromium sent with Sentry's SDK (core/issues/envelope/testdata), with
// nothing but the DSN Kild shows.
func TestIssuesFromSDK(t *testing.T) {
	c := item(t, "issues.sdk")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	p.deployOne(t, id)
	var k struct {
		Key    string
		Number int64
	}
	path := "/v1/services/" + id + "/errors-key"
	c.ok(t, "POST", path, map[string]any{"enabled": true}, &k)
	event, err := os.ReadFile("../../core/issues/envelope/testdata/recorded/browser-1.body")
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, key string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, c.base+path+"?sentry_key="+key, bytes.NewReader(event))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "https://shop.example.com")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	at := fmt.Sprintf("/api/%d/envelope/", k.Number)
	if got := send("POST", at, strings.Repeat("0", 32)); got != http.StatusForbidden {
		t.Fatalf("a wrong key: %d", got)
	}
	if got := send("POST", at, k.Key); got != http.StatusOK {
		t.Fatalf("the error: %d", got)
	}
	if got := send("GET", "/v1/projects", k.Key); got != http.StatusUnauthorized {
		t.Fatalf("the key opens the API: %d", got)
	}
	var all struct{ Items []parityIssue }
	eventually(t, func() string { return "the error is not listed: " + toJSON(all) }, func() bool {
		c.ok(t, "GET", "/v1/projects/"+p.ID+"/issues", nil, &all)
		all.Items = slices.DeleteFunc(all.Items, func(i parityIssue) bool { return i.Type != "TypeError" }) // c/fake makes up others
		return len(all.Items) == 1
	})
	if i := all.Items[0]; i.Count != 1 {
		t.Fatalf("%+v", i)
	}
	c.ok(t, "POST", path, map[string]any{"enabled": false}, nil)
	if got := send("POST", at, k.Key); got != http.StatusNotFound {
		t.Fatalf("turned off: %d", got)
	}
}
