package s3api

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"teles3/internal/meta"
)

// storedHeaders are the request headers kept with an object and returned on GET.
var storedHeaders = []string{"Content-Type", "Content-Encoding", "Content-Disposition", "Content-Language", "Cache-Control", "Expires", "X-Amz-Website-Redirect-Location"}

const (
	partsHeader    = "teles3-part-sizes" // internal: sizes of the parts of a multipart object
	taggingHeader  = "teles3-tagging"    // internal: tags requested at multipart creation
	maxUserMeta    = 2 << 10
	defaultContent = "binary/octet-stream"
)

var validStorageClasses = map[string]bool{"": true, "STANDARD": true, "REDUCED_REDUNDANCY": true, "STANDARD_IA": true,
	"ONEZONE_IA": true, "INTELLIGENT_TIERING": true, "GLACIER": true, "DEEP_ARCHIVE": true, "GLACIER_IR": true, "OUTPOSTS": true, "EXPRESS_ONEZONE": true}

// headersFromRequest collects the object metadata of a PUT or multipart create.
func headersFromRequest(r *http.Request) (map[string]string, *APIError) {
	if !validStorageClasses[r.Header.Get("X-Amz-Storage-Class")] {
		return nil, errInvalidStorageClass
	}
	h := map[string]string{}
	for _, name := range storedHeaders {
		if v := r.Header.Get(name); v != "" {
			h[name] = v
		}
	}
	userSize := 0
	for name, vals := range r.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-meta-") {
			v := strings.Join(vals, ",")
			h[lower] = v
			userSize += len(lower) - len("x-amz-meta-") + len(v)
		}
	}
	if userSize > maxUserMeta {
		return nil, errMetadataTooLarge
	}
	return h, nil
}

func parseTagging(raw string) (map[string]string, *APIError) {
	tags := map[string]string{}
	if raw == "" {
		return tags, nil
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return nil, errInvalidTag
	}
	for k, v := range vals {
		tags[k] = v[0]
	}
	return tags, validateTags(tags)
}

func validateTags(tags map[string]string) *APIError {
	if len(tags) > 10 {
		return apiErr(http.StatusBadRequest, "BadRequest", "Object tags cannot be greater than 10")
	}
	for k, v := range tags {
		if k == "" || utf8.RuneCountInString(k) > 128 || utf8.RuneCountInString(v) > 256 {
			return errInvalidTag
		}
	}
	return nil
}

func (s *Server) putObject(rq *request) *APIError {
	headers, apiError := headersFromRequest(rq.r)
	if apiError != nil {
		return apiError
	}
	tags, apiError := parseTagging(rq.r.Header.Get("X-Amz-Tagging"))
	if apiError != nil {
		return apiError
	}
	if apiError := s.checkWritePreconditions(rq); apiError != nil {
		return apiError
	}
	p, blobs, apiError := s.storeBody(rq, maxPutSize)
	if apiError != nil {
		return apiError
	}
	if p.checksum != nil {
		headers[checksumHeader(p.checksum.alg)] = p.checksum.value()
	}
	obj := meta.Object{Bucket: rq.bucket, Key: rq.key, Size: p.size, ETag: p.etag(), Headers: headers, Tags: tags, ModifiedAt: time.Now(), Blobs: blobs}
	if err := s.meta.PutObject(context.WithoutCancel(rq.ctx()), obj); err != nil {
		s.releaseQuietly(rq, blobs)
		return s.internal(rq, err)
	}
	rq.w.Header().Set("ETag", quoteETag(obj.ETag))
	if p.checksum != nil {
		rq.w.Header().Set(checksumHeader(p.checksum.alg), p.checksum.value())
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

// checkWritePreconditions supports conditional writes (If-None-Match: * and If-Match).
func (s *Server) checkWritePreconditions(rq *request) *APIError {
	ifNone, ifMatch := rq.r.Header.Get("If-None-Match"), rq.r.Header.Get("If-Match")
	if ifNone == "" && ifMatch == "" {
		return nil
	}
	obj, err := s.meta.GetObject(rq.ctx(), rq.bucket, rq.key)
	exists := err == nil
	if err != nil && !errors.Is(err, meta.ErrNotFound) {
		return s.internal(rq, err)
	}
	if ifNone == "*" && exists {
		return errPreconditionFailed
	}
	if ifMatch != "" && (!exists || !etagMatches(ifMatch, obj.ETag)) {
		if !exists {
			return errNoSuchKey
		}
		return errPreconditionFailed
	}
	return nil
}

func (s *Server) releaseQuietly(rq *request, blobs []meta.Blob) {
	if err := s.meta.ReleaseBlobs(context.WithoutCancel(rq.ctx()), blobs); err != nil {
		s.log.Error("release blobs", "id", rq.id, "err", err)
	}
}

func etagMatches(header, etag string) bool {
	for _, v := range strings.Split(header, ",") {
		v = strings.TrimSpace(v)
		if v == "*" || unquoteETag(v) == etag {
			return true
		}
	}
	return false
}

// checkReadPreconditions evaluates If-* headers in the order S3 does.
func checkReadPreconditions(h http.Header, prefix string, obj meta.Object) *APIError {
	modified := obj.ModifiedAt.Truncate(time.Second)
	ifMatch := h.Get(prefix + "If-Match")
	if ifMatch != "" && !etagMatches(ifMatch, obj.ETag) {
		return errPreconditionFailed
	}
	if v := h.Get(prefix + "If-Unmodified-Since"); v != "" && ifMatch == "" {
		if t, err := http.ParseTime(v); err == nil && modified.After(t) {
			return errPreconditionFailed
		}
	}
	notModified := errNotModified
	if prefix != "" {
		notModified = errPreconditionFailed // copy sources fail instead of 304
	}
	ifNone := h.Get(prefix + "If-None-Match")
	if ifNone != "" && etagMatches(ifNone, obj.ETag) {
		return notModified
	}
	if v := h.Get(prefix + "If-Modified-Since"); v != "" && ifNone == "" {
		if t, err := http.ParseTime(v); err == nil && !modified.After(t) {
			return notModified
		}
	}
	return nil
}

// parseRange handles a single "bytes=" range. ok=false means serve the whole object.
func parseRange(v string, size int64) (start, length int64, ok bool, apiError *APIError) {
	spec, found := strings.CutPrefix(strings.TrimSpace(v), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false, nil
	}
	first, last, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false, nil
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, false, nil
		}
		if n == 0 || size == 0 {
			return 0, 0, false, errInvalidRange
		}
		n = min(n, size)
		return size - n, n, true, nil
	}
	a, err := strconv.ParseInt(first, 10, 64)
	if err != nil || a < 0 {
		return 0, 0, false, nil
	}
	b := size - 1
	if last != "" {
		if b, err = strconv.ParseInt(last, 10, 64); err != nil || b < a {
			return 0, 0, false, nil
		}
	}
	if a >= size {
		return 0, 0, false, errInvalidRange
	}
	b = min(b, size-1)
	return a, b - a + 1, true, nil
}

var responseOverrides = map[string]string{
	"response-content-type":        "Content-Type",
	"response-content-language":    "Content-Language",
	"response-expires":             "Expires",
	"response-cache-control":       "Cache-Control",
	"response-content-disposition": "Content-Disposition",
	"response-content-encoding":    "Content-Encoding",
}

func (s *Server) getObject(rq *request) *APIError {
	obj, err := s.meta.GetObject(rq.ctx(), rq.bucket, rq.key)
	if err != nil {
		return s.internal(rq, err)
	}
	h := rq.w.Header()
	h.Set("ETag", quoteETag(obj.ETag))
	h.Set("Last-Modified", obj.ModifiedAt.UTC().Format(http.TimeFormat))
	if apiError := checkReadPreconditions(rq.r.Header, "", obj); apiError != nil {
		return apiError
	}

	start, length := int64(0), obj.Size
	status := http.StatusOK
	if v := rq.q.Get("partNumber"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPartNumber {
			return errInvalidPartNumber
		}
		var sizes []int64
		if raw := obj.Headers[partsHeader]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &sizes); err != nil {
				return s.internal(rq, err)
			}
		} else {
			sizes = []int64{obj.Size}
		}
		if n > len(sizes) {
			return errInvalidPartNumber
		}
		for _, sz := range sizes[:n-1] {
			start += sz
		}
		length = sizes[n-1]
		h.Set("x-amz-mp-parts-count", strconv.Itoa(len(sizes)))
		if len(sizes) > 1 || n > 1 {
			status = http.StatusPartialContent
		}
	} else if v := rq.r.Header.Get("Range"); v != "" {
		a, n, ok, apiError := parseRange(v, obj.Size)
		if apiError != nil {
			h.Set("Content-Range", "bytes */"+strconv.FormatInt(obj.Size, 10))
			return apiError
		}
		if ok {
			start, length, status = a, n, http.StatusPartialContent
		}
	}
	if status == http.StatusPartialContent {
		h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(start+length-1, 10)+"/"+strconv.FormatInt(obj.Size, 10))
	}

	h.Set("Content-Type", defaultContent)
	for name, v := range obj.Headers {
		switch {
		case strings.HasPrefix(name, "teles3-"):
		case strings.HasPrefix(name, "x-amz-checksum-"):
			if strings.EqualFold(rq.r.Header.Get("X-Amz-Checksum-Mode"), "ENABLED") && status == http.StatusOK {
				h.Set(name, v)
			}
		case strings.HasPrefix(name, "x-amz-meta-"):
			h[name] = []string{v} // S3 returns user metadata names in lower case
		default:
			h.Set(name, v)
		}
	}
	for param, header := range responseOverrides {
		if v := rq.q.Get(param); v != "" {
			h.Set(header, v)
		}
	}
	if len(obj.Tags) > 0 {
		h.Set("x-amz-tagging-count", strconv.Itoa(len(obj.Tags)))
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	rq.w.WriteHeader(status)
	if rq.r.Method == http.MethodHead || length == 0 {
		return nil
	}
	if err := s.writeRange(rq.ctx(), obj.Blobs, start, length, rq.w); err != nil {
		if rq.ctx().Err() == nil {
			s.log.Error("streaming object failed", "id", rq.id, "bucket", rq.bucket, "key", rq.key, "err", err)
		}
		// Headers are sent: the only way to report the failure is to cut the connection.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (s *Server) deleteObject(rq *request) *APIError {
	if err := s.meta.DeleteObject(rq.ctx(), rq.bucket, rq.key); err != nil {
		return s.internal(rq, err)
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) deleteObjects(rq *request) *APIError {
	body, apiError := readBody(rq, 2<<20)
	if apiError != nil {
		return apiError
	}
	var req deleteRequest
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Objects) > 1000 {
		return errMalformedXML
	}
	res := deleteResult{Xmlns: s3Namespace}
	for _, o := range req.Objects {
		if err := s.meta.DeleteObject(rq.ctx(), rq.bucket, o.Key); err != nil {
			e := s.internal(rq, err)
			res.Errors = append(res.Errors, deleteErrorEntry{Key: o.Key, Code: e.Code, Message: e.Message})
			continue
		}
		if !req.Quiet {
			res.Deleted = append(res.Deleted, deletedEntry{Key: o.Key})
		}
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

// parseCopySource reads x-amz-copy-source: "[/]bucket/key[?versionId=...]".
func parseCopySource(v string) (bucket, key string, apiError *APIError) {
	if path, version, found := strings.Cut(v, "?"); found {
		if id := strings.TrimPrefix(version, "versionId="); id != "null" {
			return "", "", apiErr(http.StatusNotFound, "NoSuchVersion", "The specified version does not exist.")
		}
		v = path
	}
	decoded, err := url.PathUnescape(v)
	if err != nil {
		return "", "", errInvalidCopySource
	}
	bucket, key, ok := strings.Cut(strings.TrimPrefix(decoded, "/"), "/")
	if !ok || bucket == "" || key == "" {
		return "", "", errInvalidCopySource
	}
	return bucket, key, nil
}

func (s *Server) copyObject(rq *request) *APIError {
	srcBucket, srcKey, apiError := parseCopySource(rq.r.Header.Get("X-Amz-Copy-Source"))
	if apiError != nil {
		return apiError
	}
	replaceMeta := strings.EqualFold(rq.r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE")
	replaceTags := strings.EqualFold(rq.r.Header.Get("X-Amz-Tagging-Directive"), "REPLACE")
	var newHeaders, newTags map[string]string
	if replaceMeta {
		if newHeaders, apiError = headersFromRequest(rq.r); apiError != nil {
			return apiError
		}
	}
	if replaceTags {
		if newTags, apiError = parseTagging(rq.r.Header.Get("X-Amz-Tagging")); apiError != nil {
			return apiError
		}
	}
	if srcBucket == rq.bucket && srcKey == rq.key && !replaceMeta && !replaceTags {
		return errInvalidCopyDest
	}
	obj, err := s.meta.CopyObject(rq.ctx(), srcBucket, srcKey, rq.bucket, rq.key, func(o *meta.Object) error {
		if apiError := checkReadPreconditions(rq.r.Header, "X-Amz-Copy-Source-", *o); apiError != nil {
			return apiError
		}
		if replaceMeta {
			for k, v := range o.Headers {
				if strings.HasPrefix(k, "x-amz-checksum-") || k == partsHeader {
					newHeaders[k] = v // describe the bytes, which do not change
				}
			}
			o.Headers = newHeaders
		}
		if replaceTags {
			o.Tags = newTags
		}
		return nil
	})
	if err != nil {
		return s.internal(rq, err)
	}
	writeXML(rq.w, http.StatusOK, copyObjectResult{Xmlns: s3Namespace, LastModified: s3Time(obj.ModifiedAt), ETag: quoteETag(obj.ETag)})
	return nil
}

func (s *Server) getObjectTagging(rq *request) *APIError {
	obj, err := s.meta.GetObject(rq.ctx(), rq.bucket, rq.key)
	if err != nil {
		return s.internal(rq, err)
	}
	res := tagging{Xmlns: s3Namespace, TagSet: []tag{}}
	for k, v := range obj.Tags {
		res.TagSet = append(res.TagSet, tag{Key: k, Value: v})
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

func (s *Server) putObjectTagging(rq *request) *APIError {
	body, apiError := readBody(rq, 64<<10)
	if apiError != nil {
		return apiError
	}
	var req tagging
	if err := xml.Unmarshal(body, &req); err != nil {
		return errMalformedXML
	}
	tags := map[string]string{}
	for _, t := range req.TagSet {
		if _, dup := tags[t.Key]; dup {
			return errInvalidTag
		}
		tags[t.Key] = t.Value
	}
	if apiError := validateTags(tags); apiError != nil {
		return apiError
	}
	if err := s.meta.SetTags(rq.ctx(), rq.bucket, rq.key, tags); err != nil {
		return s.internal(rq, err)
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteObjectTagging(rq *request) *APIError {
	if err := s.meta.SetTags(rq.ctx(), rq.bucket, rq.key, map[string]string{}); err != nil {
		return s.internal(rq, err)
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getObjectACL(rq *request) *APIError {
	if _, err := s.meta.GetObject(rq.ctx(), rq.bucket, rq.key); err != nil {
		return s.internal(rq, err)
	}
	writeXML(rq.w, http.StatusOK, ownerACL())
	return nil
}

// putObjectACL accepts only the private canned ACL: a single-user gateway has
// nobody else to grant access to.
func (s *Server) putObjectACL(rq *request) *APIError {
	if _, err := s.meta.GetObject(rq.ctx(), rq.bucket, rq.key); err != nil {
		return s.internal(rq, err)
	}
	if acl := rq.r.Header.Get("X-Amz-Acl"); acl != "" && acl != "private" {
		return errNotImplemented
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}
