package s3gw

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
)

// apiError is an S3 error response. Message carries Kild's what, why and fix.
type apiError struct {
	Status  int
	Code    string
	Message string
	header  map[string]string // extra response headers (e.g. Content-Range on 416)
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func errf(status int, code, format string, a ...any) *apiError {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

func errAccessDenied(format string, a ...any) *apiError {
	return errf(http.StatusForbidden, "AccessDenied", format, a...)
}

func errInvalidArgument(format string, a ...any) *apiError {
	return errf(http.StatusBadRequest, "InvalidArgument", format, a...)
}

func errNotImplemented(op, why string) *apiError {
	return errf(http.StatusNotImplemented, "NotImplemented",
		"Kild's S3 gateway does not implement %s. %s Fix: use a supported operation (objects, listing, copy, multipart; see docs/24-p2-storage.md \"S3 gateway\"), or manage this in Kild's bucket panel or API.", op, why)
}

var errSignatureMismatch = errf(http.StatusForbidden, "SignatureDoesNotMatch",
	"The request signature we calculated does not match the signature you provided. Why: the secret access key is wrong, or something between the client and Kild changed the request (host, path or headers). Fix: check AWS_SECRET_ACCESS_KEY against the bucket's key in Kild, and make sure the endpoint URL is the gateway's address (AWS_ENDPOINT_URL_S3) with no proxy rewriting the Host header.")

// asAPIError turns any error into an S3 error. Connect errors from storage
// components map by code and by the contract's NotFound message prefixes.
func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	msg := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		msg = ce.Message()
	}
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		switch {
		case strings.HasPrefix(msg, "bucket: "):
			return errf(http.StatusNotFound, "NoSuchBucket", "The bucket's storage is missing (%s). Why: the storage component no longer holds this bucket's data (it was deleted or the component was reset). Fix: check the bucket's storage instance in Kild (kild components status), or recreate the bucket.", msg)
		case strings.HasPrefix(msg, "upload: "):
			return errf(http.StatusNotFound, "NoSuchUpload", "The specified multipart upload does not exist (%s). Why: it was completed or aborted, or the upload id is wrong. Fix: start a new upload with CreateMultipartUpload.", msg)
		default:
			return errf(http.StatusNotFound, "NoSuchKey", "The specified key does not exist (%s).", strings.TrimPrefix(msg, "object: "))
		}
	case connect.CodeFailedPrecondition:
		if strings.Contains(msg, "not empty") {
			return errf(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty (%s). Fix: delete its objects first.", msg)
		}
		return errf(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the preconditions you specified did not hold (%s). Why: the object changed since the ETag you sent. Fix: fetch the object's current ETag and retry.", msg)
	case connect.CodeInvalidArgument:
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "bad digest"):
			return errf(http.StatusBadRequest, "BadDigest", "The Content-MD5 you specified did not match what we received (%s). Why: the body was changed or cut in transit. Fix: retry the upload.", msg)
		case strings.Contains(lower, "too small"):
			return errf(http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed size (%s). Why: every multipart part but the last must be at least the storage's minimum part size (S3: 5 MiB). Fix: raise the client's part size.", msg)
		case strings.Contains(lower, "order"):
			return errf(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order (%s). Fix: list parts by ascending PartNumber.", msg)
		case strings.Contains(lower, "part"):
			return errf(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found or its ETag did not match (%s). Fix: list the upload's parts (ListParts) and complete with those ETags.", msg)
		case strings.Contains(lower, "range"):
			return errf(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable (%s).", msg)
		}
		return errInvalidArgument("%s", msg)
	case connect.CodeResourceExhausted:
		return errf(http.StatusInsufficientStorage, "InsufficientStorage", "The storage behind this bucket is out of space or over a limit: %s. Fix: free space on the storage component (or its disk), or move the bucket to another storage instance.", msg)
	case connect.CodeAlreadyExists:
		return errf(http.StatusConflict, "OperationAborted", "%s", msg)
	case connect.CodePermissionDenied, connect.CodeUnauthenticated:
		return errAccessDenied("The storage component refused the request: %s. Fix: check the storage instance's credentials in Kild (kild components status).", msg)
	case connect.CodeUnimplemented:
		return errf(http.StatusNotImplemented, "NotImplemented", "The bucket's storage component does not support this: %s.", msg)
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return errf(http.StatusServiceUnavailable, "ServiceUnavailable", "The bucket's storage component is unreachable: %s. Why: it is stopped, restarting or overloaded. Fix: check it with `kild components status` and retry.", msg)
	case connect.CodeCanceled:
		return errf(http.StatusBadRequest, "RequestTimeout", "The request was canceled before it finished: %s.", msg)
	}
	return errf(http.StatusInternalServerError, "InternalError", "We encountered an internal error: %s. Fix: retry; if it persists, check the Kild server log for this request id.", msg)
}
