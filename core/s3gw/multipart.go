package s3gw

import (
	"context"
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

type initiateXML struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

func (q *req) createMultipart() error {
	if err := q.checkKey(); err != nil {
		return err
	}
	oh, err := q.objectHeaders()
	if err != nil {
		return err
	}
	resp, err := q.b.Storage.CreateMultipartUpload(q.ctx, connect.NewRequest(&storagev1.CreateMultipartUploadRequest{Bucket: q.b.Backend, Key: q.key, Headers: oh}))
	if err != nil {
		return err
	}
	q.writeXML(http.StatusOK, initiateXML{Bucket: q.bucket, Key: q.key, UploadID: resp.Msg.GetUploadId()})
	return nil
}

func (q *req) partParams() (uploadID string, part uint32, err error) {
	qs := q.r.URL.Query()
	uploadID = qs.Get("uploadId")
	if uploadID == "" {
		return "", 0, errInvalidArgument("uploadId is missing. Fix: pass the UploadId from CreateMultipartUpload.")
	}
	n, perr := strconv.Atoi(qs.Get("partNumber"))
	if perr != nil || n < 1 || n > 10000 {
		return "", 0, errInvalidArgument("Part number must be an integer between 1 and 10000, inclusive; got %q.", qs.Get("partNumber"))
	}
	return uploadID, uint32(n), nil
}

func (q *req) uploadPart() error {
	uploadID, part, err := q.partParams()
	if err != nil {
		return err
	}
	body, err := q.g.body(q.r, q.auth, true)
	if err != nil {
		return err
	}
	if body.size < 0 {
		return errMissingLength()
	}
	if err := q.checkSize(body.size); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(q.ctx)
	defer cancel()
	resp, err := putStream(ctx, cancel, q.b.Storage.UploadPart(ctx),
		&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Header{Header: &storagev1.UploadPartHeader{
			Bucket: q.b.Backend, Key: q.key, UploadId: uploadID, PartNumber: part, Size: body.size, ContentMd5: q.contentMD5Hex()}}},
		func(b []byte) *storagev1.UploadPartRequest {
			return &storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Chunk{Chunk: b}}
		}, body, q.chunkBytes())
	q.in = *body.counted
	if err != nil {
		return err
	}
	q.w.Header().Set("ETag", quote(resp.GetEtag()))
	q.echoChecksum(body)
	q.w.WriteHeader(http.StatusOK)
	return nil
}

type copyPartXML struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
	LastModified string   `xml:"LastModified"`
	ETag         string   `xml:"ETag"`
}

// uploadPartCopy streams a range of the source through the core: the contract
// has no server-side part copy.
func (q *req) uploadPartCopy() error {
	uploadID, part, err := q.partParams()
	if err != nil {
		return err
	}
	_, srcKey, err := q.copySource()
	if err != nil {
		return err
	}
	info, err := q.copySourceInfo(srcKey)
	if err != nil {
		return err
	}
	start, end, ranged := uint64(0), info.GetSize(), false
	if v := q.r.Header.Get("x-amz-copy-source-range"); v != "" {
		bad := errInvalidArgument("The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy; got %q.", v)
		spec, ok := strings.CutPrefix(v, "bytes=")
		a, b, ok2 := strings.Cut(spec, "-")
		s, err1 := strconv.ParseUint(a, 10, 64)
		e, err2 := strconv.ParseUint(b, 10, 64)
		if !ok || !ok2 || err1 != nil || err2 != nil || e < s {
			return bad
		}
		if e >= info.GetSize() {
			return errf(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The x-amz-copy-source-range %s is outside the source object, which has %d bytes.", v, info.GetSize())
		}
		start, end, ranged = s, e, true
	}
	size := int64(end - start)
	if ranged {
		size++
	}
	if err := q.checkSize(size); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(q.ctx)
	defer cancel()
	var src *objectReader
	if _, src, err = q.openObject(ctx, q.b, srcKey, ranged, start, end, info.GetEtag()); err != nil {
		return err
	}
	defer func() { _ = src.st.Close() }()
	resp, err := putStream(ctx, cancel, q.b.Storage.UploadPart(ctx),
		&storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Header{Header: &storagev1.UploadPartHeader{
			Bucket: q.b.Backend, Key: q.key, UploadId: uploadID, PartNumber: part, Size: size}}},
		func(b []byte) *storagev1.UploadPartRequest {
			return &storagev1.UploadPartRequest{Part: &storagev1.UploadPartRequest_Chunk{Chunk: b}}
		}, src, q.chunkBytes())
	if err != nil {
		return err
	}
	q.writeXML(http.StatusOK, copyPartXML{LastModified: q.g.now().UTC().Format(isoMillis), ETag: quote(resp.GetEtag())})
	return nil
}

type completeXML struct {
	Parts []struct {
		PartNumber uint32 `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	} `xml:"Part"`
}

type completeResultXML struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

func (q *req) completeMultipart() error {
	uploadID := q.r.URL.Query().Get("uploadId")
	var c completeXML
	if err := q.readXML(&c); err != nil {
		return err
	}
	if len(c.Parts) == 0 {
		return errf(http.StatusBadRequest, "InvalidRequest", "You must specify at least one part. Fix: list the uploaded parts with their ETags in CompleteMultipartUpload.")
	}
	parts := make([]*storagev1.CompletedPart, len(c.Parts))
	for i, p := range c.Parts {
		if i > 0 && p.PartNumber <= c.Parts[i-1].PartNumber {
			return errf(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order: part %d follows part %d. Fix: list parts by ascending PartNumber, each once.", p.PartNumber, c.Parts[i-1].PartNumber)
		}
		parts[i] = &storagev1.CompletedPart{PartNumber: p.PartNumber, Etag: unquote(p.ETag)}
	}
	resp, err := q.b.Storage.CompleteMultipartUpload(q.ctx, connect.NewRequest(&storagev1.CompleteMultipartUploadRequest{
		Bucket: q.b.Backend, Key: q.key, UploadId: uploadID, Parts: parts}))
	if err != nil {
		return err
	}
	scheme := "http"
	if q.r.TLS != nil || strings.EqualFold(q.r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	q.writeXML(http.StatusOK, completeResultXML{Location: scheme + "://" + q.r.Host + uriEncode(q.r.URL.Path, true),
		Bucket: q.bucket, Key: q.key, ETag: quote(resp.Msg.GetObject().GetEtag())})
	return nil
}

func (q *req) abortMultipart() error {
	if _, err := q.b.Storage.AbortMultipartUpload(q.ctx, connect.NewRequest(&storagev1.AbortMultipartUploadRequest{
		Bucket: q.b.Backend, Key: q.key, UploadId: q.r.URL.Query().Get("uploadId")})); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

type partXML struct {
	PartNumber   uint32 `xml:"PartNumber"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         uint64 `xml:"Size"`
}

type listPartsXML struct {
	XMLName              xml.Name  `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
	Bucket               string    `xml:"Bucket"`
	Key                  string    `xml:"Key"`
	UploadID             string    `xml:"UploadId"`
	Initiator            *ownerXML `xml:"Initiator"`
	Owner                *ownerXML `xml:"Owner"`
	StorageClass         string    `xml:"StorageClass"`
	PartNumberMarker     uint32    `xml:"PartNumberMarker"`
	NextPartNumberMarker uint32    `xml:"NextPartNumberMarker"`
	MaxParts             int       `xml:"MaxParts"`
	IsTruncated          bool      `xml:"IsTruncated"`
	Parts                []partXML `xml:"Part"`
}

func (q *req) listParts() error {
	qs := q.r.URL.Query()
	maxParts, err := parseMax(qs.Get("max-parts"), "max-parts")
	if err != nil {
		return err
	}
	var marker uint64
	if v := qs.Get("part-number-marker"); v != "" {
		if marker, err = strconv.ParseUint(v, 10, 32); err != nil {
			return errInvalidArgument("part-number-marker must be a part number; got %q.", v)
		}
	}
	out := listPartsXML{Bucket: q.bucket, Key: q.key, UploadID: qs.Get("uploadId"), Initiator: kildOwner, Owner: kildOwner,
		StorageClass: "STANDARD", PartNumberMarker: uint32(marker), MaxParts: maxParts}
	if maxParts > 0 {
		resp, err := q.b.Storage.ListParts(q.ctx, connect.NewRequest(&storagev1.ListPartsRequest{
			Bucket: q.b.Backend, Key: q.key, UploadId: out.UploadID, PartNumberMarker: uint32(marker), MaxParts: uint32(maxParts)}))
		if err != nil {
			return err
		}
		m := resp.Msg
		for _, p := range m.GetParts() {
			out.Parts = append(out.Parts, partXML{PartNumber: p.GetPartNumber(), LastModified: msTime(p.GetLastModifiedMs()).Format(isoMillis), ETag: quote(p.GetEtag()), Size: p.GetSize()})
		}
		out.IsTruncated, out.NextPartNumberMarker = m.GetTruncated(), m.GetNextPartNumberMarker()
	}
	q.writeXML(http.StatusOK, out)
	return nil
}

type uploadXML struct {
	Key          string    `xml:"Key"`
	UploadID     string    `xml:"UploadId"`
	Initiator    *ownerXML `xml:"Initiator"`
	Owner        *ownerXML `xml:"Owner"`
	StorageClass string    `xml:"StorageClass"`
	Initiated    string    `xml:"Initiated"`
}

type listUploadsXML struct {
	XMLName            xml.Name    `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
	Bucket             string      `xml:"Bucket"`
	KeyMarker          string      `xml:"KeyMarker"`
	UploadIDMarker     string      `xml:"UploadIdMarker"`
	NextKeyMarker      string      `xml:"NextKeyMarker"`
	NextUploadIDMarker string      `xml:"NextUploadIdMarker"`
	Delimiter          string      `xml:"Delimiter,omitempty"`
	Prefix             string      `xml:"Prefix"`
	MaxUploads         int         `xml:"MaxUploads"`
	IsTruncated        bool        `xml:"IsTruncated"`
	Uploads            []uploadXML `xml:"Upload"`
	CommonPrefixes     []prefixXML `xml:"CommonPrefixes"`
	EncodingType       string      `xml:"EncodingType,omitempty"`
}

func (q *req) listUploads() error {
	qs := q.r.URL.Query()
	enc, err := encoder(qs.Get("encoding-type"))
	if err != nil {
		return err
	}
	maxUploads, err := parseMax(qs.Get("max-uploads"), "max-uploads")
	if err != nil {
		return err
	}
	prefix, delim := qs.Get("prefix"), qs.Get("delimiter")
	out := listUploadsXML{Bucket: q.bucket, KeyMarker: enc(qs.Get("key-marker")), UploadIDMarker: qs.Get("upload-id-marker"),
		Delimiter: enc(delim), Prefix: enc(prefix), MaxUploads: maxUploads, EncodingType: qs.Get("encoding-type")}
	if maxUploads > 0 {
		resp, err := q.b.Storage.ListMultipartUploads(q.ctx, connect.NewRequest(&storagev1.ListMultipartUploadsRequest{
			Bucket: q.b.Backend, Prefix: prefix, KeyMarker: qs.Get("key-marker"), UploadIdMarker: qs.Get("upload-id-marker"), MaxUploads: uint32(maxUploads)}))
		if err != nil {
			return err
		}
		m := resp.Msg
		seen := map[string]bool{}
		// shortcut: the contract has no delimiter for uploads, so roll-up is per page; fine for the small upload counts buckets have.
		for _, u := range m.GetUploads() {
			if delim != "" {
				if i := strings.Index(strings.TrimPrefix(u.GetKey(), prefix), delim); i >= 0 && strings.HasPrefix(u.GetKey(), prefix) {
					p := u.GetKey()[:len(prefix)+i+len(delim)]
					if !seen[p] {
						seen[p] = true
						out.CommonPrefixes = append(out.CommonPrefixes, prefixXML{Prefix: enc(p)})
					}
					continue
				}
			}
			out.Uploads = append(out.Uploads, uploadXML{Key: enc(u.GetKey()), UploadID: u.GetUploadId(), Initiator: kildOwner, Owner: kildOwner,
				StorageClass: "STANDARD", Initiated: msTime(u.GetInitiatedMs()).Format(isoMillis)})
		}
		out.IsTruncated, out.NextKeyMarker, out.NextUploadIDMarker = m.GetTruncated(), enc(m.GetNextKeyMarker()), m.GetNextUploadIdMarker()
	}
	q.writeXML(http.StatusOK, out)
	return nil
}
