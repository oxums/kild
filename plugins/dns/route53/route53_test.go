package route53_test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	"github.com/lu2000luk/kild/plugins/dns/route53"
	"github.com/lu2000luk/kild/test/conformance"
)

// emulator stands in for Route 53's REST XML API with the shapes of its API
// reference (ListHostedZonesResponse, ListResourceRecordSetsResponse,
// ChangeResourceRecordSetsRequest, ErrorResponse). It checks the request is
// SigV4-signed for route53 in us-east-1, writes wildcards back as \052 and
// refuses a DELETE that does not name the set exactly, as Route 53 does. No
// real account is used.
type emulator struct {
	mu   sync.Mutex
	sets map[string]*set // "name.|TYPE"
	fail string          // an error code to answer with
}

type value struct {
	Value string `xml:"Value"`
}

type set struct {
	Name    string  `xml:"Name"`
	Type    string  `xml:"Type"`
	TTL     uint32  `xml:"TTL"`
	Records []value `xml:"ResourceRecords>ResourceRecord"`
}

func (e *emulator) error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><ErrorResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>r1</RequestId></ErrorResponse>`, code, msg)
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDTEST/") || !strings.Contains(auth, "/us-east-1/route53/aws4_request") || r.Header.Get("X-Amz-Date") == "" {
		e.error(w, 403, "InvalidClientTokenId", "The security token included in the request is invalid.")
		return
	}
	switch e.fail {
	case "Throttling":
		e.error(w, 400, "Throttling", "Rate exceeded")
		return
	case "RequestExpired":
		e.error(w, 400, "RequestExpired", "Request has expired.")
		return
	case "AccessDenied":
		if r.Method == http.MethodPost {
			e.error(w, 403, "AccessDenied", "User: arn:aws:iam::1:user/kild is not authorized to perform: route53:ChangeResourceRecordSets")
			return
		}
	}
	path := strings.TrimPrefix(r.URL.Path, "/2013-04-01")
	w.Header().Set("Content-Type", "text/xml")
	switch {
	case path == "/hostedzone":
		_, _ = fmt.Fprint(w, `<?xml version="1.0"?><ListHostedZonesResponse><HostedZones><HostedZone><Id>/hostedzone/Z1</Id><Name>example.com.</Name><Config><PrivateZone>false</PrivateZone></Config></HostedZone><HostedZone><Id>/hostedzone/Z2</Id><Name>internal.example.</Name><Config><PrivateZone>true</PrivateZone></Config></HostedZone></HostedZones><IsTruncated>false</IsTruncated><MaxItems>100</MaxItems></ListHostedZonesResponse>`)
	case strings.HasPrefix(path, "/hostedzone/Z1/rrset") && r.Method == http.MethodGet:
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><ListResourceRecordSetsResponse><ResourceRecordSets>`)
		keys := make([]string, 0, len(e.sets))
		for k := range e.sets {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			s := *e.sets[k]
			s.Name = strings.ReplaceAll(s.Name, "*", `\052`)
			out, _ := xml.Marshal(struct {
				XMLName xml.Name `xml:"ResourceRecordSet"`
				set
			}{set: s})
			b.Write(out)
		}
		b.WriteString(`</ResourceRecordSets><IsTruncated>false</IsTruncated><MaxItems>300</MaxItems></ListResourceRecordSetsResponse>`)
		_, _ = fmt.Fprint(w, b.String())
	case path == "/hostedzone/Z1/rrset/" && r.Method == http.MethodPost:
		var req struct {
			Changes []struct {
				Action string `xml:"Action"`
				Set    set    `xml:"ResourceRecordSet"`
			} `xml:"ChangeBatch>Changes>Change"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			e.error(w, 400, "InvalidInput", err.Error())
			return
		}
		next := map[string]*set{}
		for k, v := range e.sets {
			next[k] = v
		}
		for _, c := range req.Changes {
			k := c.Set.Name + "|" + c.Set.Type
			if c.Set.Type == "TXT" && !strings.HasPrefix(c.Set.Records[0].Value, `"`) {
				e.error(w, 400, "InvalidChangeBatch", "Invalid Resource Record: FATAL problem: InvalidCharacterString (Value should be enclosed in quotation marks)")
				return
			}
			switch c.Action {
			case "UPSERT":
				s := c.Set
				next[k] = &s
			case "DELETE":
				cur, ok := next[k]
				if !ok || cur.TTL != c.Set.TTL || len(cur.Records) != len(c.Set.Records) {
					e.error(w, 400, "InvalidChangeBatch", "Tried to delete resource record set but it was not found or the values do not match")
					return
				}
				delete(next, k)
			}
		}
		e.sets = next // all or nothing
		_, _ = fmt.Fprint(w, `<?xml version="1.0"?><ChangeResourceRecordSetsResponse><ChangeInfo><Id>/change/C1</Id><Status>PENDING</Status></ChangeInfo></ChangeResourceRecordSetsResponse>`)
	default:
		e.error(w, 404, "NoSuchHostedZone", "No hosted zone found with ID: "+path)
	}
}

func client(t *testing.T, e *emulator) dnsv1connect.DNSServiceClient {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	p, _ := route53.New(nil)
	raw, _ := json.Marshal(map[string]any{"accessKeyId": "AKIDTEST", "secretAccessKey": "secret", "apiUrl": srv.URL})
	if err := p.Configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	t.Cleanup(cs.Close)
	return dnsv1connect.NewDNSServiceClient(cs.Client(), cs.URL)
}

func TestConformance(t *testing.T) {
	srv := httptest.NewServer(&emulator{sets: map[string]*set{}})
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"accessKeyId": "AKIDTEST", "secretAccessKey": "secret", "apiUrl": srv.URL})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "dns", Config: cfg,
		Definition: component.Definition{ID: route53.ID, Mode: component.ModeInProc, Factory: route53.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestPublicZonesOnly(t *testing.T) {
	res, err := client(t, &emulator{sets: map[string]*set{}}).ListZones(context.Background(), connect.NewRequest(&dnsv1.ListZonesRequest{}))
	if err != nil || len(res.Msg.Zones) != 1 || res.Msg.Zones[0].Name != "example.com" || res.Msg.Zones[0].Id != "Z1" {
		t.Fatalf("zones %v (%v), want only the public example.com as Z1", res.Msg.GetZones(), err)
	}
}

func TestErrors(t *testing.T) {
	for _, c := range []struct {
		fail, want string
		code       connect.Code
	}{
		{"Throttling", "rate limiting", connect.CodeResourceExhausted},
		{"RequestExpired", "clock", connect.CodeFailedPrecondition},
		{"AccessDenied", "route53:ChangeResourceRecordSets", connect.CodePermissionDenied},
	} {
		_, err := client(t, &emulator{sets: map[string]*set{}, fail: c.fail}).UpsertRecords(context.Background(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: "example.com",
			Records: []*dnsv1.Record{{Name: "www", Type: "A", Data: "192.0.2.1", TtlSeconds: 300}}}))
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != c.code || !strings.Contains(ce.Message(), c.want) {
			t.Errorf("%s: error %v, want %v mentioning %q", c.fail, err, c.code, c.want)
		}
	}
}
