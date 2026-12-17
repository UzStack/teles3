package s3api

import (
	"encoding/xml"
	"net/http"
)

// APIError is an S3 error response.
type APIError struct {
	Code    string
	Message string
	Status  int
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

func apiErr(status int, code, msg string) *APIError {
	return &APIError{Code: code, Message: msg, Status: status}
}

var (
	errAccessDenied        = apiErr(http.StatusForbidden, "AccessDenied", "Access Denied")
	errSignatureMismatch   = apiErr(http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.")
	errInvalidAccessKey    = apiErr(http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.")
	errRequestTimeTooSkew  = apiErr(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.")
	errExpiredPresign      = apiErr(http.StatusForbidden, "AccessDenied", "Request has expired")
	errMalformedAuth       = apiErr(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed.")
	errUnsupportedAuth     = apiErr(http.StatusBadRequest, "InvalidRequest", "Unsupported authorization type.")
	errContentSHAMismatch  = apiErr(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
	errBadDigest           = apiErr(http.StatusBadRequest, "BadDigest", "The Content-MD5 or checksum you specified did not match what we received.")
	errInvalidDigest       = apiErr(http.StatusBadRequest, "InvalidDigest", "The Content-MD5 or checksum you specified is not valid.")
	errIncompleteBody      = apiErr(http.StatusBadRequest, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header.")
	errMissingLength       = apiErr(http.StatusLengthRequired, "MissingContentLength", "You must provide the Content-Length HTTP header.")
	errEntityTooLarge      = apiErr(http.StatusBadRequest, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed object size.")
	errEntityTooSmall      = apiErr(http.StatusBadRequest, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size.")
	errMalformedPOST       = apiErr(http.StatusBadRequest, "MalformedPOSTRequest", "The body of your POST request is not well-formed multipart/form-data.")
	errMalformedXML        = apiErr(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema.")
	errInvalidArgument     = apiErr(http.StatusBadRequest, "InvalidArgument", "Invalid Argument")
	errInvalidBucketName   = apiErr(http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid.")
	errKeyTooLong          = apiErr(http.StatusBadRequest, "KeyTooLongError", "Your key is too long.")
	errNoSuchBucket        = apiErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.")
	errNoSuchKey           = apiErr(http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
	errNoSuchUpload        = apiErr(http.StatusNotFound, "NoSuchUpload", "The specified multipart upload does not exist.")
	errNoSuchTagSet        = apiErr(http.StatusNotFound, "NoSuchTagSet", "The TagSet does not exist.")
	errBucketExists        = apiErr(http.StatusConflict, "BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it.")
	errBucketNotEmpty      = apiErr(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty.")
	errInvalidPart         = apiErr(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found or its entity tag did not match.")
	errInvalidPartOrder    = apiErr(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order.")
	errInvalidRange        = apiErr(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable.")
	errPreconditionFailed  = apiErr(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold.")
	errNotModified         = apiErr(http.StatusNotModified, "NotModified", "Not Modified")
	errMethodNotAllowed    = apiErr(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	errNotImplemented      = apiErr(http.StatusNotImplemented, "NotImplemented", "A header or query you provided implies functionality that is not implemented.")
	errInvalidCopySource   = apiErr(http.StatusBadRequest, "InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey.")
	errInvalidCopyDest     = apiErr(http.StatusBadRequest, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata.")
	errInvalidTag          = apiErr(http.StatusBadRequest, "InvalidTag", "The tag provided was not a valid tag.")
	errMetadataTooLarge    = apiErr(http.StatusBadRequest, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size.")
	errInvalidMaxKeys      = apiErr(http.StatusBadRequest, "InvalidArgument", "Argument max-keys must be an integer between 0 and 2147483647")
	errInvalidPartNumber   = apiErr(http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
	errNoSuchLifecycle     = apiErr(http.StatusNotFound, "NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist")
	errNoSuchCORS          = apiErr(http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist")
	errNoSuchPolicy        = apiErr(http.StatusNotFound, "NoSuchBucketPolicy", "The bucket policy does not exist")
	errNoSuchEncryption    = apiErr(http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError", "The server side encryption configuration was not found")
	errNoSuchWebsite       = apiErr(http.StatusNotFound, "NoSuchWebsiteConfiguration", "The specified bucket does not have a website configuration")
	errObjectLockNotFound  = apiErr(http.StatusNotFound, "ObjectLockConfigurationNotFoundError", "Object Lock configuration does not exist for this bucket")
	errInternal            = apiErr(http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.")
	errServiceUnavailable  = apiErr(http.StatusServiceUnavailable, "ServiceUnavailable", "Please reduce your request rate.")
	errInvalidStorageClass = apiErr(http.StatusBadRequest, "InvalidStorageClass", "The storage class you specified is not valid")
)

type errorBody struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Resource  string   `xml:"Resource,omitempty"`
	RequestID string   `xml:"RequestId"`
}

func writeError(w http.ResponseWriter, r *http.Request, e *APIError, requestID string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Del("Content-Length")
	w.Header().Del("ETag")
	w.Header().Del("Last-Modified")
	w.WriteHeader(e.Status)
	// HEAD and 304 responses carry no body.
	if r.Method == http.MethodHead || e.Status == http.StatusNotModified {
		return
	}
	writeXMLBody(w, errorBody{Code: e.Code, Message: e.Message, Resource: r.URL.Path, RequestID: requestID})
}

func writeXMLBody(w http.ResponseWriter, v any) {
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(v)
}

func writeXML(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	writeXMLBody(w, v)
}
