package s3api

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"teles3/internal/meta"
)

const maxListKeys = 1000

type listing struct {
	objects   []meta.ObjectInfo
	prefixes  []string
	truncated bool
	last      string // last key or common prefix returned, where the next page resumes
}

// resumePoint turns a marker into where the scan starts. A marker that is a
// common prefix skips everything under it.
func resumePoint(marker, prefix, delimiter string) (start string, inclusive bool) {
	if marker == "" {
		return "", true
	}
	if delimiter != "" && strings.HasPrefix(marker, prefix) {
		rest := marker[len(prefix):]
		if i := strings.Index(rest, delimiter); i >= 0 && i+len(delimiter) == len(rest) {
			if end, ok := meta.PrefixEnd(marker); ok {
				return end, true
			}
		}
	}
	return marker, false
}

func (s *Server) list(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int) (listing, error) {
	var out listing
	if maxKeys == 0 {
		return out, nil
	}
	start, inclusive := resumePoint(marker, prefix, delimiter)
	if prefix > start {
		start, inclusive = prefix, true
	}
	for {
		rows, err := s.meta.ListObjects(ctx, bucket, prefix, start, inclusive, maxListKeys)
		if err != nil {
			return out, err
		}
		if len(rows) == 0 {
			return out, nil
		}
		jumped := false
		for _, o := range rows {
			if len(out.objects)+len(out.prefixes) == maxKeys {
				out.truncated = true
				return out, nil
			}
			if delimiter != "" {
				rest := o.Key[len(prefix):]
				if i := strings.Index(rest, delimiter); i >= 0 {
					cp := prefix + rest[:i+len(delimiter)]
					out.prefixes = append(out.prefixes, cp)
					out.last = cp
					end, ok := meta.PrefixEnd(cp)
					if !ok {
						return out, nil
					}
					start, inclusive, jumped = end, true, true
					break
				}
			}
			out.objects = append(out.objects, o)
			out.last = o.Key
			start, inclusive = o.Key, false
		}
		if !jumped && len(rows) < maxListKeys {
			return out, nil
		}
	}
}

func parseMaxKeys(q url.Values, name string, def int) (int, *APIError) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, errInvalidMaxKeys
	}
	return min(n, def), nil
}

type keyEncoder func(string) string

func encoderFor(q url.Values) (keyEncoder, string, *APIError) {
	switch q.Get("encoding-type") {
	case "":
		return func(s string) string { return s }, "", nil
	case "url":
		return func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/") }, "url", nil
	}
	return nil, "", apiErr(http.StatusBadRequest, "InvalidArgument", "Invalid Encoding Method specified in Request")
}

func (s *Server) entries(l listing, enc keyEncoder, withOwner bool) ([]objectEntry, []commonPrefix) {
	objects := make([]objectEntry, 0, len(l.objects))
	for _, o := range l.objects {
		e := objectEntry{Key: enc(o.Key), LastModified: s3Time(o.ModifiedAt), ETag: quoteETag(o.ETag), Size: o.Size, StorageClass: "STANDARD"}
		if withOwner {
			e.Owner = &defaultOwner
		}
		objects = append(objects, e)
	}
	prefixes := make([]commonPrefix, 0, len(l.prefixes))
	for _, p := range l.prefixes {
		prefixes = append(prefixes, commonPrefix{Prefix: enc(p)})
	}
	return objects, prefixes
}

func (s *Server) listObjectsV1(rq *request) *APIError {
	maxKeys, apiError := parseMaxKeys(rq.q, "max-keys", maxListKeys)
	if apiError != nil {
		return apiError
	}
	enc, encType, apiError := encoderFor(rq.q)
	if apiError != nil {
		return apiError
	}
	prefix, delimiter, marker := rq.q.Get("prefix"), rq.q.Get("delimiter"), rq.q.Get("marker")
	l, err := s.list(rq.ctx(), rq.bucket, prefix, delimiter, marker, maxKeys)
	if err != nil {
		return s.internal(rq, err)
	}
	res := listBucketResult{Xmlns: s3Namespace, Name: rq.bucket, Prefix: enc(prefix), Marker: enc(marker), MaxKeys: maxKeys,
		Delimiter: enc(delimiter), IsTruncated: l.truncated, EncodingType: encType}
	if l.truncated {
		res.NextMarker = enc(l.last)
	}
	res.Contents, res.CommonPrefixes = s.entries(l, enc, true)
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

func (s *Server) listObjectsV2(rq *request) *APIError {
	maxKeys, apiError := parseMaxKeys(rq.q, "max-keys", maxListKeys)
	if apiError != nil {
		return apiError
	}
	enc, encType, apiError := encoderFor(rq.q)
	if apiError != nil {
		return apiError
	}
	prefix, delimiter, startAfter := rq.q.Get("prefix"), rq.q.Get("delimiter"), rq.q.Get("start-after")
	token := rq.q.Get("continuation-token")
	marker := startAfter
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return apiErr(http.StatusBadRequest, "InvalidArgument", "The continuation token provided is incorrect")
		}
		marker = string(raw)
	}
	l, err := s.list(rq.ctx(), rq.bucket, prefix, delimiter, marker, maxKeys)
	if err != nil {
		return s.internal(rq, err)
	}
	res := listBucketResultV2{Xmlns: s3Namespace, Name: rq.bucket, Prefix: enc(prefix), StartAfter: enc(startAfter),
		ContinuationToken: token, MaxKeys: maxKeys, Delimiter: enc(delimiter), IsTruncated: l.truncated, EncodingType: encType,
		KeyCount: len(l.objects) + len(l.prefixes)}
	if l.truncated {
		res.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(l.last))
	}
	res.Contents, res.CommonPrefixes = s.entries(l, enc, rq.q.Get("fetch-owner") == "true")
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

// listObjectVersions reports each object as its only, "null" version, which is
// what S3 returns for a bucket that never had versioning.
func (s *Server) listObjectVersions(rq *request) *APIError {
	maxKeys, apiError := parseMaxKeys(rq.q, "max-keys", maxListKeys)
	if apiError != nil {
		return apiError
	}
	enc, encType, apiError := encoderFor(rq.q)
	if apiError != nil {
		return apiError
	}
	prefix, delimiter, marker := rq.q.Get("prefix"), rq.q.Get("delimiter"), rq.q.Get("key-marker")
	l, err := s.list(rq.ctx(), rq.bucket, prefix, delimiter, marker, maxKeys)
	if err != nil {
		return s.internal(rq, err)
	}
	res := listVersionsResult{Xmlns: s3Namespace, Name: rq.bucket, Prefix: enc(prefix), KeyMarker: enc(marker),
		VersionIDMarker: rq.q.Get("version-id-marker"), MaxKeys: maxKeys, Delimiter: enc(delimiter), IsTruncated: l.truncated, EncodingType: encType}
	if l.truncated {
		res.NextKeyMarker, res.NextVersionIDMarker = enc(l.last), "null"
	}
	for _, o := range l.objects {
		res.Versions = append(res.Versions, versionEntry{Key: enc(o.Key), VersionID: "null", IsLatest: true,
			LastModified: s3Time(o.ModifiedAt), ETag: quoteETag(o.ETag), Size: o.Size, StorageClass: "STANDARD", Owner: defaultOwner})
	}
	for _, p := range l.prefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{Prefix: enc(p)})
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}
