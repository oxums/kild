// Package route53 is dns/route53: public hosted zones on Amazon Route 53
// through its REST XML API (https://docs.aws.amazon.com/Route53/latest/APIReference/),
// signed with AWS Signature Version 4 (minio-go's signer, already in the
// binary, so no AWS SDK). A set is one ChangeResourceRecordSets call of
// UPSERTs, which Route 53 applies all or nothing.
package route53

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/minio/minio-go/v7/pkg/signer"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "dns/route53"

// Perm is what the credentials need.
const Perm = "an IAM policy allowing route53:ListHostedZones, route53:ListResourceRecordSets and route53:ChangeResourceRecordSets"

const ns = "https://route53.amazonaws.com/doc/2013-04-01/"

// Config is the instance config.
type Config struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	APIURL          string `json:"apiUrl"`
	Timeout         int    `json:"timeoutSeconds"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Amazon Route 53",
  "required": ["accessKeyId", "secretAccessKey"],
  "properties": {
    "accessKeyId": {"type": "string", "title": "Access key ID",
      "description": "An IAM user's access key. Its policy needs route53:ListHostedZones, route53:ListResourceRecordSets and route53:ChangeResourceRecordSets, best limited to the hosted zones Kild may manage.",
      "x-ui": {"group": "Account", "order": 1}},
    "secretAccessKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Secret access key", "x-action": "test",
      "description": "Stored sealed, never shown again.", "x-ui": {"group": "Account", "order": 2}},
    "sessionToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Session token",
      "description": "Only for temporary credentials from STS.", "x-ui": {"group": "Account", "order": 3, "advanced": true}},
    "timeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "unit": "s"}},
    "apiUrl": {"type": "string", "default": "https://route53.amazonaws.com", "title": "API address",
      "description": "Only change it for a proxy, or https://route53.amazonaws.com.cn in AWS China.", "x-ui": {"group": "Advanced", "advanced": true, "order": 11}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Amazon Route 53", Icon: "cloud",
		Description: "Records in your Route 53 public hosted zones: custom domains set up for you, wildcard certificates through DNS-01.",
		Schema:      schema, New: build}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

func build(raw json.RawMessage) (kit.Provider, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	key, secret, token := strings.TrimSpace(c.AccessKeyID), strings.TrimSpace(c.SecretAccessKey), strings.TrimSpace(c.SessionToken)
	if key == "" || secret == "" {
		return nil, errors.New("no access key: make one for an IAM user in the AWS console › IAM › Users › Security credentials, with " + Perm + ", and paste both parts here")
	}
	if c.APIURL == "" {
		c.APIURL = "https://route53.amazonaws.com"
	}
	if c.Timeout <= 0 {
		c.Timeout = 30
	}
	region := "us-east-1"
	if strings.HasSuffix(strings.TrimRight(c.APIURL, "/"), ".cn") {
		region = "cn-northwest-1"
	}
	p := &provider{ids: map[string]string{}}
	p.api = &kit.API{Name: "Route 53", Base: strings.TrimRight(c.APIURL, "/") + "/2013-04-01", Client: &http.Client{Timeout: time.Duration(c.Timeout) * time.Second},
		Perm: Perm, Where: "the AWS console › IAM", ContentType: "application/xml",
		Encode: func(v any) ([]byte, error) {
			b, err := xml.Marshal(v)
			return append([]byte(xml.Header), b...), err
		},
		Decode: xml.Unmarshal, Detail: detail, Code: code,
		Auth: func(r *http.Request) {
			var body []byte
			if r.GetBody != nil {
				if rc, err := r.GetBody(); err == nil {
					body, _ = io.ReadAll(rc)
				}
			}
			sum := sha256.Sum256(body)
			r.Header.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
			r.Header = signer.SignV4WithServiceType(*r, key, secret, token, region, "route53").Header
		}}
	return p, nil
}

type apiError struct {
	Error struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Error"`
}

func detail(_ int, b []byte) string {
	var e apiError
	if xml.Unmarshal(b, &e) != nil || e.Error.Code == "" {
		return ""
	}
	return e.Error.Message + " (" + e.Error.Code + ")"
}

func code(_ int, b []byte) connect.Code {
	var e apiError
	_ = xml.Unmarshal(b, &e)
	switch e.Error.Code {
	case "Throttling", "ThrottlingException":
		return connect.CodeResourceExhausted
	case "PriorRequestNotComplete":
		return connect.CodeUnavailable
	case "AccessDenied", "AccessDeniedException":
		return connect.CodePermissionDenied
	case "InvalidClientTokenId", "UnrecognizedClientException", "SignatureDoesNotMatch", "ExpiredToken":
		if strings.Contains(e.Error.Message, "expired") && !strings.Contains(e.Error.Message, "token") {
			return connect.CodeFailedPrecondition
		}
		return connect.CodeUnauthenticated
	case "RequestExpired":
		return connect.CodeFailedPrecondition // the signature's time: this server's clock is off
	case "NoSuchHostedZone":
		return connect.CodeNotFound
	}
	return 0
}

type provider struct {
	api *kit.API
	mu  sync.Mutex
	ids map[string]string // zone name → hosted zone id ("Z123", without /hostedzone/)
}

func (p *provider) Caps() *dnsv1.Capabilities {
	return &dnsv1.Capabilities{Provider: "route53", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA"}, MaxBatch: 500, ListZones: true, AtomicBatch: true,
		Permissions: "route53:ListHostedZones, route53:ListResourceRecordSets and route53:ChangeResourceRecordSets"}
}

func (p *provider) do(ctx context.Context, method, path string, in, out any) error {
	err := p.api.Do(ctx, method, path, in, out)
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Code() == connect.CodeFailedPrecondition {
		return connect.NewError(ce.Code(), fmt.Errorf("Route 53 refused the request's time (%s): this server's clock is off; sync it with NTP (timedatectl set-ntp true), then retry", ce.Message()))
	}
	return err
}

func (p *provider) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	var out []*dnsv1.Zone
	marker := ""
	for {
		var res struct {
			HostedZones []struct {
				ID     string `xml:"Id"`
				Name   string `xml:"Name"`
				Config struct {
					PrivateZone bool `xml:"PrivateZone"`
				} `xml:"Config"`
			} `xml:"HostedZones>HostedZone"`
			IsTruncated bool   `xml:"IsTruncated"`
			NextMarker  string `xml:"NextMarker"`
		}
		path := "/hostedzone?maxitems=100"
		if marker != "" {
			path += "&marker=" + url.QueryEscape(marker)
		}
		if err := p.do(ctx, http.MethodGet, path, nil, &res); err != nil {
			return nil, err
		}
		p.mu.Lock()
		for _, z := range res.HostedZones {
			if z.Config.PrivateZone {
				continue // answers only inside a VPC: no use for public certificates
			}
			name, id := kit.ZoneName(z.Name), strings.TrimPrefix(z.ID, "/hostedzone/")
			p.ids[name] = id
			out = append(out, &dnsv1.Zone{Name: name, Id: id})
		}
		p.mu.Unlock()
		if !res.IsTruncated || res.NextMarker == "" {
			return out, nil
		}
		marker = res.NextMarker
	}
}

func (p *provider) zoneID(ctx context.Context, zone string) (string, error) {
	p.mu.Lock()
	id := p.ids[zone]
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	if _, err := p.Zones(ctx); err != nil {
		return "", err
	}
	p.mu.Lock()
	id = p.ids[zone]
	p.mu.Unlock()
	if id == "" {
		return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("Route 53 has no public hosted zone %s that these credentials can see: create it in Route 53, or allow the IAM policy on it", zone))
	}
	return id, nil
}

type rrValue struct {
	Value string `xml:"Value"`
}

type rrset struct {
	Name    string    `xml:"Name"`
	Type    string    `xml:"Type"`
	TTL     uint32    `xml:"TTL,omitempty"`
	Records []rrValue `xml:"ResourceRecords>ResourceRecord,omitempty"`
	Alias   *struct {
		DNSName string `xml:"DNSName"`
	} `xml:"AliasTarget,omitempty"`
}

func (p *provider) sets(ctx context.Context, id string) ([]rrset, error) {
	var out []rrset
	name, typ := "", ""
	for {
		var res struct {
			Sets           []rrset `xml:"ResourceRecordSets>ResourceRecordSet"`
			IsTruncated    bool    `xml:"IsTruncated"`
			NextRecordName string  `xml:"NextRecordName"`
			NextRecordType string  `xml:"NextRecordType"`
		}
		path := "/hostedzone/" + id + "/rrset?maxitems=300"
		if name != "" {
			path += "&name=" + url.QueryEscape(name) + "&type=" + url.QueryEscape(typ)
		}
		if err := p.do(ctx, http.MethodGet, path, nil, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Sets...)
		if !res.IsTruncated {
			return out, nil
		}
		name, typ = res.NextRecordName, res.NextRecordType
	}
}

// unescape reads Route 53's octal escapes (a wildcard comes back as \052).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func decode(typ, v string) string {
	if typ == "TXT" {
		return kit.Unquote(v)
	}
	return v
}

func encode(typ, v string) string {
	if typ == "TXT" {
		return kit.Quote(v)
	}
	return v
}

func (p *provider) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	sets, err := p.sets(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []*dnsv1.Record
	for _, s := range sets {
		name := kit.Relative(unescape(s.Name), zone)
		if s.Alias != nil {
			out = append(out, &dnsv1.Record{Name: name, Type: "ALIAS", Data: s.Alias.DNSName})
			continue
		}
		for _, v := range s.Records {
			out = append(out, &dnsv1.Record{Name: name, Type: s.Type, Data: decode(s.Type, v.Value), TtlSeconds: s.TTL})
		}
	}
	return out, nil
}

type change struct {
	Action string `xml:"Action"`
	Set    rrset  `xml:"ResourceRecordSet"`
}

type changeRequest struct {
	XMLName xml.Name `xml:"ChangeResourceRecordSetsRequest"`
	Xmlns   string   `xml:"xmlns,attr"`
	Changes []change `xml:"ChangeBatch>Changes>Change"`
}

// send writes changes in calls of at most 1,000 values, the API's limit
// (an UPSERT counts twice).
func (p *provider) send(ctx context.Context, id string, changes []change) error {
	for len(changes) > 0 {
		n, weight := 0, 0
		for n < len(changes) {
			w := len(changes[n].Set.Records)
			if changes[n].Action == "UPSERT" {
				w *= 2
			}
			if n > 0 && weight+w > 1000 {
				break
			}
			weight += w
			n++
		}
		if err := p.do(ctx, http.MethodPost, "/hostedzone/"+id+"/rrset/", changeRequest{Xmlns: ns, Changes: changes[:n]}, nil); err != nil {
			return err
		}
		changes = changes[n:]
	}
	return nil
}

func (p *provider) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	keys, want := kit.Group(recs)
	changes := make([]change, 0, len(keys))
	for _, k := range keys {
		s := rrset{Name: kit.FQDN(k.Name, zone) + ".", Type: k.Type, TTL: want[k][0].TtlSeconds}
		if s.TTL == 0 {
			s.TTL = 300 // Route 53 requires one
		}
		for _, r := range want[k] {
			s.Records = append(s.Records, rrValue{encode(k.Type, r.Data)})
		}
		changes = append(changes, change{Action: "UPSERT", Set: s})
	}
	return p.send(ctx, id, changes)
}

func (p *provider) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	id, err := p.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	sets, err := p.sets(ctx, id)
	if err != nil {
		return nil, err
	}
	var deleted []*dnsv1.Record
	var changes []change
	for _, s := range sets {
		if s.Alias != nil {
			continue
		}
		s.Name = unescape(s.Name)
		name := kit.Relative(s.Name, zone)
		var keep []rrValue
		for _, v := range s.Records {
			r := &dnsv1.Record{Name: name, Type: s.Type, Data: decode(s.Type, v.Value), TtlSeconds: s.TTL}
			gone := false
			for _, f := range recs {
				if kit.Matches(f, r) {
					gone = true
					deleted = append(deleted, r)
					break
				}
			}
			if !gone {
				keep = append(keep, v)
			}
		}
		switch {
		case len(keep) == len(s.Records):
		case len(keep) == 0: // DELETE names the set exactly as it is
			changes = append(changes, change{Action: "DELETE", Set: s})
		default:
			changes = append(changes, change{Action: "UPSERT", Set: rrset{Name: s.Name, Type: s.Type, TTL: s.TTL, Records: keep}})
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}
	return deleted, p.send(ctx, id, changes)
}
