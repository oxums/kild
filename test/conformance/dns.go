package conformance

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
)

// The dns suite (D201): a provider lists its zones and reads and writes
// records with libdns' set semantics. Every scenario writes under a name of
// its own in the first zone and deletes it afterwards. Provider packages run
// the suite against an emulator of their API; dns/fake runs it as it is.

func dnsClient(t *T) dnsv1connect.DNSServiceClient {
	c := t.Conn()
	return dnsv1connect.NewDNSServiceClient(c.HTTPClient, c.BaseURL)
}

func dnsCaps(t *T) *dnsv1.Capabilities {
	res, err := dnsClient(t).GetCapabilities(t.Context(), connect.NewRequest(&dnsv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

// dnsZone is the zone scenarios write in; it skips when there is none.
func dnsZone(t *T) string {
	res, err := dnsClient(t).ListZones(t.Context(), connect.NewRequest(&dnsv1.ListZonesRequest{}))
	t.Must(err, "ListZones")
	if len(res.Msg.Zones) == 0 {
		t.Skipf("the provider reaches no zone")
	}
	return res.Msg.Zones[0].Name
}

// dnsName is a fresh relative name for one scenario, cleaned up after it.
func dnsName(t *T, zone, what string) string {
	name := fmt.Sprintf("kild-conf-%s-%d", what, time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		var recs []*dnsv1.Record
		for _, typ := range []string{"A", "AAAA", "CNAME", "TXT"} {
			recs = append(recs, &dnsv1.Record{Name: name, Type: typ}, &dnsv1.Record{Name: "*." + name, Type: typ}, &dnsv1.Record{Name: "_kild." + name, Type: typ})
		}
		_, _ = dnsClient(t).DeleteRecords(t.Context(), connect.NewRequest(&dnsv1.DeleteRecordsRequest{Zone: zone, Records: recs}))
	})
	return name
}

func dnsUpsert(t *T, zone string, recs ...*dnsv1.Record) *dnsv1.UpsertRecordsResponse {
	res, err := dnsClient(t).UpsertRecords(t.Context(), connect.NewRequest(&dnsv1.UpsertRecordsRequest{Zone: zone, Records: recs}))
	t.Must(err, "UpsertRecords")
	return res.Msg
}

// dnsAt lists the records at name and type.
func dnsAt(t *T, zone, name, typ string) []*dnsv1.Record {
	res, err := dnsClient(t).ListRecords(t.Context(), connect.NewRequest(&dnsv1.ListRecordsRequest{Zone: zone}))
	t.Must(err, "ListRecords")
	var out []*dnsv1.Record
	for _, r := range res.Msg.Records {
		if strings.EqualFold(r.Name, name) && strings.EqualFold(r.Type, typ) {
			out = append(out, r)
		}
	}
	return out
}

func dnsData(recs []*dnsv1.Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = strings.TrimSuffix(strings.ToLower(r.Data), ".")
	}
	slices.Sort(out)
	return out
}

func init() {
	Register("dns",
		Scenario{Name: "capabilities", Description: "capabilities name the provider, the record types Kild writes and the permissions the credentials need", Run: func(t *T) {
			c := dnsCaps(t)
			if c.Provider == "" {
				t.Errorf("no provider name")
			}
			for _, typ := range []string{"A", "AAAA", "CNAME", "TXT"} {
				if !slices.Contains(c.RecordTypes, typ) {
					t.Errorf("record types %v lack %s, which Kild writes", c.RecordTypes, typ)
				}
			}
			if c.Permissions == "" {
				t.Errorf("no permissions: the form and the errors must say what the credentials need")
			}
		}},
		Scenario{Name: "validate", Description: "Validate reaches the provider and lists the zones the credentials see", Run: func(t *T) {
			res, err := dnsClient(t).Validate(t.Context(), connect.NewRequest(&dnsv1.ValidateRequest{}))
			t.Must(err, "Validate")
			if !res.Msg.Ok || len(res.Msg.Zones) == 0 || res.Msg.Message == "" {
				t.Errorf("Validate: ok %v, %d zones, message %q; want ok with zones and a message", res.Msg.Ok, len(res.Msg.Zones), res.Msg.Message)
			}
			for _, z := range res.Msg.Zones {
				if z.Name != strings.ToLower(z.Name) || strings.HasSuffix(z.Name, ".") {
					t.Errorf("zone %q: want lower case without a trailing dot", z.Name)
				}
			}
		}},
		Scenario{Name: "upsert-create", Description: "UpsertRecords creates A, CNAME and TXT records that ListRecords then shows", Run: func(t *T) {
			zone := dnsZone(t)
			name := dnsName(t, zone, "create")
			dnsUpsert(t, zone,
				&dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.10", TtlSeconds: 300},
				&dnsv1.Record{Name: "_kild." + name, Type: "TXT", Data: "heritage=kild,instance=conformance", TtlSeconds: 300})
			if got := dnsData(dnsAt(t, zone, name, "A")); !slices.Equal(got, []string{"192.0.2.10"}) {
				t.Errorf("A records %v, want [192.0.2.10]", got)
			}
			if got := dnsAt(t, zone, "_kild."+name, "TXT"); len(got) != 1 || got[0].Data != "heritage=kild,instance=conformance" {
				t.Errorf("TXT records %v, want the marker text unquoted", got)
			}
		}},
		Scenario{Name: "upsert-replace", Description: "UpsertRecords replaces the records of a name and type, and running it twice changes nothing", Run: func(t *T) {
			zone := dnsZone(t)
			name := dnsName(t, zone, "replace")
			dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.1", TtlSeconds: 300}, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.2", TtlSeconds: 300})
			if got := dnsData(dnsAt(t, zone, name, "A")); !slices.Equal(got, []string{"192.0.2.1", "192.0.2.2"}) {
				t.Fatalf("A records %v, want both", got)
			}
			for range 2 {
				dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.3", TtlSeconds: 300})
			}
			if got := dnsData(dnsAt(t, zone, name, "A")); !slices.Equal(got, []string{"192.0.2.3"}) {
				t.Errorf("A records %v after replacing twice, want exactly [192.0.2.3]", got)
			}
		}},
		Scenario{Name: "cname-and-wildcard", Description: "a CNAME and a wildcard CNAME round-trip with their targets", Run: func(t *T) {
			zone := dnsZone(t)
			name := dnsName(t, zone, "cname")
			dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "CNAME", Data: "target.example.net.", TtlSeconds: 300},
				&dnsv1.Record{Name: "*." + name, Type: "CNAME", Data: "target.example.net.", TtlSeconds: 300})
			for _, n := range []string{name, "*." + name} {
				if got := dnsData(dnsAt(t, zone, n, "CNAME")); !slices.Equal(got, []string{"target.example.net"}) {
					t.Errorf("CNAME at %s: %v, want target.example.net", n, got)
				}
			}
		}},
		Scenario{Name: "txt-text", Description: "TXT text with spaces, quotes and a backslash round-trips exactly", Run: func(t *T) {
			zone := dnsZone(t)
			name := dnsName(t, zone, "txt")
			text := `kild owner="a b" path=C:\x`
			dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "TXT", Data: text, TtlSeconds: 300})
			if got := dnsAt(t, zone, name, "TXT"); len(got) != 1 || got[0].Data != text {
				t.Errorf("TXT %v, want %q", got, text)
			}
		}},
		Scenario{Name: "ttl-minimum", Description: "a TTL under the provider's minimum is raised to it, with a note", Run: func(t *T) {
			c := dnsCaps(t)
			if c.MinTtlSeconds <= 1 {
				t.Skipf("no minimum TTL")
			}
			zone := dnsZone(t)
			name := dnsName(t, zone, "ttl")
			res := dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.4", TtlSeconds: 1})
			if len(res.Records) != 1 || res.Records[0].TtlSeconds != c.MinTtlSeconds || len(res.Notes) == 0 {
				t.Errorf("written %v with notes %v; want TTL %d and a note", res.Records, res.Notes, c.MinTtlSeconds)
			}
		}},
		Scenario{Name: "delete", Description: "DeleteRecords removes exactly the matching records, and missing ones are no error", Run: func(t *T) {
			zone := dnsZone(t)
			name := dnsName(t, zone, "delete")
			dnsUpsert(t, zone, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.5", TtlSeconds: 300}, &dnsv1.Record{Name: name, Type: "A", Data: "192.0.2.6", TtlSeconds: 300},
				&dnsv1.Record{Name: name, Type: "TXT", Data: "keep", TtlSeconds: 300})
			res, err := dnsClient(t).DeleteRecords(t.Context(), connect.NewRequest(&dnsv1.DeleteRecordsRequest{Zone: zone,
				Records: []*dnsv1.Record{{Name: name, Type: "A", Data: "192.0.2.5"}, {Name: name, Type: "A", Data: "192.0.2.99"}}}))
			t.Must(err, "DeleteRecords")
			if len(res.Msg.Deleted) != 1 {
				t.Errorf("deleted %v, want only 192.0.2.5", res.Msg.Deleted)
			}
			if got := dnsData(dnsAt(t, zone, name, "A")); !slices.Equal(got, []string{"192.0.2.6"}) {
				t.Errorf("A records left %v, want [192.0.2.6]", got)
			}
			_, err = dnsClient(t).DeleteRecords(t.Context(), connect.NewRequest(&dnsv1.DeleteRecordsRequest{Zone: zone, Records: []*dnsv1.Record{{Name: name, Type: "A"}}}))
			t.Must(err, "DeleteRecords by name and type")
			if got := dnsAt(t, zone, name, "A"); len(got) != 0 {
				t.Errorf("A records left %v after deleting by name and type", got)
			}
			if got := dnsAt(t, zone, name, "TXT"); len(got) != 1 {
				t.Errorf("the TXT record went too: %v", got)
			}
		}},
		Scenario{Name: "unknown-zone", Description: "a zone the credentials do not reach is CodeNotFound, not an empty list", Run: func(t *T) {
			_, err := dnsClient(t).ListRecords(t.Context(), connect.NewRequest(&dnsv1.ListRecordsRequest{Zone: "no-such-zone-kild.invalid"}))
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Code() != connect.CodeNotFound {
				t.Errorf("error %v, want CodeNotFound", err)
			}
		}},
	)
}
