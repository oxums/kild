package s3gw

import (
	"encoding/xml"
	"errors"
	"net/http"
	"strconv"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

type ownerXML struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName"`
}

var kildOwner = &ownerXML{ID: "kild", DisplayName: "kild"}

type objectXML struct {
	Key          string    `xml:"Key"`
	LastModified string    `xml:"LastModified"`
	ETag         string    `xml:"ETag"`
	Size         uint64    `xml:"Size"`
	Owner        *ownerXML `xml:"Owner,omitempty"`
	StorageClass string    `xml:"StorageClass"`
}

type prefixXML struct {
	Prefix string `xml:"Prefix"`
}

type listV1XML struct {
	XMLName        xml.Name    `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name           string      `xml:"Name"`
	Prefix         string      `xml:"Prefix"`
	Marker         string      `xml:"Marker"`
	NextMarker     string      `xml:"NextMarker,omitempty"`
	MaxKeys        int         `xml:"MaxKeys"`
	Delimiter      string      `xml:"Delimiter,omitempty"`
	IsTruncated    bool        `xml:"IsTruncated"`
	Contents       []objectXML `xml:"Contents"`
	CommonPrefixes []prefixXML `xml:"CommonPrefixes"`
	EncodingType   string      `xml:"EncodingType,omitempty"`
}

type listV2XML struct {
	XMLName               xml.Name    `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string      `xml:"Name"`
	Prefix                string      `xml:"Prefix"`
	MaxKeys               int         `xml:"MaxKeys"`
	KeyCount              int         `xml:"KeyCount"`
	Delimiter             string      `xml:"Delimiter,omitempty"`
	IsTruncated           bool        `xml:"IsTruncated"`
	Contents              []objectXML `xml:"Contents"`
	CommonPrefixes        []prefixXML `xml:"CommonPrefixes"`
	ContinuationToken     string      `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string      `xml:"NextContinuationToken,omitempty"`
	StartAfter            string      `xml:"StartAfter,omitempty"`
	EncodingType          string      `xml:"EncodingType,omitempty"`
}

// parseMax reads a max-keys style parameter: default and cap 1000.
func parseMax(v, name string) (int, error) {
	if v == "" {
		return 1000, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, errInvalidArgument("Provided %s not an integer or within integer range: %q.", name, v)
	}
	return min(n, 1000), nil
}

// encoder returns the key encoder for encoding-type.
func encoder(v string) (func(string) string, error) {
	switch v {
	case "":
		return func(s string) string { return s }, nil
	case "url":
		return func(s string) string { return uriEncode(s, true) }, nil
	}
	return nil, errInvalidArgument("Invalid Encoding Method specified in Request: %q. Fix: use encoding-type=url or leave it out.", v)
}

// list fetches one page. Results at or before startAfter are dropped: a
// common prefix used as a V1 marker would otherwise come back again.
func (q *req) list(prefix, delim, startAfter, token string, maxKeys int) (*storagev1.ListObjectsResponse, error) {
	for {
		resp, err := q.b.Storage.ListObjects(q.ctx, connect.NewRequest(&storagev1.ListObjectsRequest{
			Bucket: q.b.Backend, Prefix: prefix, Delimiter: delim, StartAfter: startAfter, ContinuationToken: token, MaxKeys: uint32(maxKeys)}))
		if err != nil {
			return nil, err
		}
		m := resp.Msg
		if startAfter != "" {
			cps := m.CommonPrefixes[:0]
			for _, p := range m.CommonPrefixes {
				if p > startAfter {
					cps = append(cps, p)
				}
			}
			m.CommonPrefixes = cps
		}
		if len(m.Objects)+len(m.CommonPrefixes) > 0 || !m.Truncated || m.NextContinuationToken == "" || m.NextContinuationToken == token {
			return m, nil
		}
		token = m.NextContinuationToken
	}
}

func (q *req) listObjects(v2 bool) error {
	qs := q.r.URL.Query()
	enc, err := encoder(qs.Get("encoding-type"))
	if err != nil {
		return err
	}
	maxKeys, err := parseMax(qs.Get("max-keys"), "max-keys")
	if err != nil {
		return err
	}
	prefix, delim := qs.Get("prefix"), qs.Get("delimiter")
	startAfter, token := qs.Get("marker"), ""
	if v2 {
		startAfter, token = qs.Get("start-after"), qs.Get("continuation-token")
		if qs.Has("continuation-token") && token == "" {
			return errInvalidArgument("The continuation token provided is incorrect: it is empty. Fix: pass the NextContinuationToken of the previous page, or drop continuation-token.")
		}
	}
	var m *storagev1.ListObjectsResponse
	if maxKeys > 0 {
		if m, err = q.list(prefix, delim, startAfter, token, maxKeys); err != nil {
			return err
		}
	} else {
		m = &storagev1.ListObjectsResponse{}
	}
	contents := make([]objectXML, 0, len(m.Objects))
	for _, o := range m.Objects {
		x := objectXML{Key: enc(o.GetKey()), LastModified: msTime(o.GetLastModifiedMs()).Format(isoMillis), ETag: quote(o.GetEtag()), Size: o.GetSize(), StorageClass: "STANDARD"}
		if !v2 {
			x.Owner = kildOwner
		}
		contents = append(contents, x)
	}
	cps := make([]prefixXML, 0, len(m.CommonPrefixes))
	for _, p := range m.CommonPrefixes {
		cps = append(cps, prefixXML{Prefix: enc(p)})
	}
	encType := qs.Get("encoding-type")
	if v2 {
		q.writeXML(http.StatusOK, listV2XML{Name: q.bucket, Prefix: enc(prefix), MaxKeys: maxKeys, KeyCount: len(contents) + len(cps), Delimiter: enc(delim),
			IsTruncated: m.Truncated, Contents: contents, CommonPrefixes: cps, ContinuationToken: token, NextContinuationToken: m.NextContinuationToken,
			StartAfter: enc(startAfter), EncodingType: encType})
		return nil
	}
	out := listV1XML{Name: q.bucket, Prefix: enc(prefix), Marker: enc(startAfter), MaxKeys: maxKeys, Delimiter: enc(delim), IsTruncated: m.Truncated,
		Contents: contents, CommonPrefixes: cps, EncodingType: encType}
	if m.Truncated {
		next := ""
		if n := len(m.Objects); n > 0 {
			next = m.Objects[n-1].GetKey()
		}
		if n := len(m.CommonPrefixes); n > 0 && m.CommonPrefixes[n-1] > next {
			next = m.CommonPrefixes[n-1]
		}
		out.NextMarker = enc(next)
	}
	q.writeXML(http.StatusOK, out)
	return nil
}

type bucketXML struct {
	Name         string `xml:"Name"`
	CreationDate string `xml:"CreationDate"`
}

type listBucketsXML struct {
	XMLName xml.Name    `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
	Owner   *ownerXML   `xml:"Owner"`
	Buckets []bucketXML `xml:"Buckets>Bucket"`
}

// listBuckets lists the key's own bucket: a key sees exactly one.
func (q *req) listBuckets() error {
	out := listBucketsXML{Owner: kildOwner, Buckets: []bucketXML{}}
	b, err := q.g.res.Bucket(q.ctx, q.auth.key.Bucket)
	if err == nil && b != nil {
		out.Buckets = append(out.Buckets, bucketXML{Name: b.Name, CreationDate: b.CreatedAt.UTC().Format(isoMillis)})
	} else if err != nil && !errors.Is(err, ErrNoBucket) {
		return err
	}
	q.writeXML(http.StatusOK, out)
	return nil
}
