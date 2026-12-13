package s3

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"

	"connectrpc.com/connect"
	"github.com/minio/minio-go/v7"

	"github.com/lu2000luk/kild/plugins/storage/internal/blob"
)

// where names what a call was about, for NotFound messages.
type where struct{ bucket, key, upload string }

// mapErr turns a provider error into the contract's codes and messages.
func (d *driver) mapErr(err error, w where) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	r := minio.ToErrorResponse(err)
	switch r.Code {
	case "NoSuchBucket":
		return blob.NoBucket(w.bucket)
	case "NoSuchKey", "NoSuchObject":
		return blob.NoObject(w.key)
	case "NoSuchUpload":
		return blob.NoUpload(w.upload)
	case "PreconditionFailed":
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("precondition failed: %s has changed (if_match does not match its ETag)", w.key))
	case "BucketNotEmpty":
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("bucket %s is not empty: delete its objects first, or delete with force", w.bucket))
	case "InvalidRange", "EntityTooSmall", "EntityTooLarge", "InvalidPart", "InvalidPartOrder", "BadDigest", "InvalidDigest",
		"XMinioInvalidObjectName", "XMinioInvalidResourceName", "XMinioParentIsObject", "XMinioObjectExistsAsDirectory", "ExistingObjectIsFile", "ExistingObjectIsDirectory", "KeyTooLongError", "InvalidObjectName", "IncompleteBody", "InvalidArgument", "InvalidRequest", "MalformedXML":
		return blob.Invalid("%s refused the request (%s): %s", d.opts.Provider, r.Code, r.Message)
	case "AccessDenied", "AllAccessDisabled", "InvalidAccessKeyId", "SignatureDoesNotMatch", "AuthorizationHeaderMalformed", "InvalidToken", "ExpiredToken":
		code := connect.CodePermissionDenied
		if r.Code != "AccessDenied" && r.Code != "AllAccessDisabled" {
			code = connect.CodeUnauthenticated
		}
		return connect.NewError(code, errors.New(d.explain(err)))
	case "SlowDown", "ServiceUnavailable", "RequestTimeout", "InternalError", "XMinioServerNotInitialized":
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s is busy or failing (%s: %s): Kild will retry; if it persists, check the provider's status page", d.opts.Provider, r.Code, r.Message))
	}
	if r.StatusCode == 404 && w.key == "" && w.upload == "" {
		return blob.NoBucket(w.bucket)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s did not answer within the request timeout: raise requestTimeoutSeconds in the instance config if the provider is slow", d.opts.Provider))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	if r.Code == "" {
		return connect.NewError(connect.CodeUnavailable, errors.New(d.explain(err)))
	}
	return connect.NewError(connect.CodeUnknown, fmt.Errorf("%s answered %s (HTTP %d): %s", d.opts.Provider, r.Code, r.StatusCode, r.Message))
}

// explain says what went wrong talking to the provider, why, and how to fix it.
func (d *driver) explain(err error) string {
	c, _ := d.conn()
	ep, region := "", ""
	if c != nil {
		ep, region = c.cfg.Endpoint, c.cfg.Region
	}
	r := minio.ToErrorResponse(err)
	var dns *net.DNSError
	var op *net.OpError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInv x509.CertificateInvalidError
	switch {
	case r.Code == "InvalidAccessKeyId":
		return "the access key ID is not known to " + d.opts.Provider + ": check for a typo or a deleted key, and that the key belongs to this account (" + ep + ")"
	case r.Code == "SignatureDoesNotMatch":
		return "the secret access key does not match the access key ID: paste the secret again (no spaces or line breaks), or make a new key pair"
	case r.Code == "AuthorizationHeaderMalformed" || r.Code == "PermanentRedirect" || r.Region != "" && r.Region != region:
		hint := ""
		if r.Region != "" {
			hint = fmt.Sprintf(" The bucket is in %s: set region to %s.", r.Region, r.Region)
		}
		return fmt.Sprintf("wrong region: requests are signed for %q but the provider expects another (%s: %s).%s", region, r.Code, r.Message, hint)
	case r.Code == "AccessDenied" || r.Code == "AllAccessDisabled":
		return fmt.Sprintf("access denied (%s): the key works but may not do this. Give it read, write, list and delete on the buckets Kild uses "+
			"(AWS: s3:ListBucket, s3:GetObject, s3:PutObject, s3:DeleteObject, s3:AbortMultipartUpload, plus s3:CreateBucket and s3:DeleteBucket in bucketPrefix mode), "+
			"or use sharedBucket mode with a key scoped to that one bucket", r.Message)
	case r.Code == "ExpiredToken" || r.Code == "InvalidToken":
		return "the key has expired or was revoked: create a new access key and update the instance config"
	case errors.As(err, &dns):
		return fmt.Sprintf("cannot resolve the endpoint host %s: %v. Check the endpoint for typos and that this machine has DNS and internet access (try: nslookup %s)", dns.Name, dns.Err, dns.Name)
	case errors.As(err, &unknownCA):
		return fmt.Sprintf("the endpoint's TLS certificate is signed by an unknown authority (%v). Install its CA on this machine (Debian/Ubuntu: copy it to /usr/local/share/ca-certificates/ and run sudo update-ca-certificates), or for a test setup turn on tlsSkipVerify", err)
	case errors.As(err, &hostErr):
		return fmt.Sprintf("the endpoint's TLS certificate is for another name (%v): use the host name on the certificate in the endpoint, or with pathStyle off check the bucket names are covered by a wildcard certificate", err)
	case errors.As(err, &certInv):
		return fmt.Sprintf("the endpoint's TLS certificate is invalid (%v): it may have expired, or the clock on this machine is wrong (check: date)", err)
	case strings.Contains(err.Error(), "server gave HTTP response to HTTPS client"):
		return "the endpoint speaks plain http, not https: change the endpoint to start with http://"
	case strings.Contains(err.Error(), "tls: ") || strings.Contains(err.Error(), "first record does not look like a TLS handshake"):
		return fmt.Sprintf("TLS handshake with %s failed (%v): if the server has no TLS, use an http:// endpoint", ep, err)
	case errors.As(err, &op) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("cannot reach %s (%v). Check the endpoint and port, that the server is running, and that no firewall blocks it (try: curl -sS -o /dev/null -w '%%{http_code}' %s)", ep, err, ep)
	case r.Code != "":
		return fmt.Sprintf("%s answered %s (HTTP %d): %s", d.opts.Provider, r.Code, r.StatusCode, r.Message)
	}
	return fmt.Sprintf("request to %s failed: %v", ep, err)
}
