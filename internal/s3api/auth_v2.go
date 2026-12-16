package s3api

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Signature Version 2 is still what several SDKs (boto3 among them) use by
// default for presigned URLs, so it is accepted alongside SigV4.

var v2SubResources = map[string]bool{
	"acl": true, "delete": true, "lifecycle": true, "location": true, "logging": true, "notification": true,
	"partNumber": true, "policy": true, "requestPayment": true, "torrent": true, "uploadId": true, "uploads": true,
	"versionId": true, "versioning": true, "versions": true, "website": true, "cors": true, "tagging": true, "restore": true,
	"response-cache-control": true, "response-content-disposition": true, "response-content-encoding": true,
	"response-content-language": true, "response-content-type": true, "response-expires": true,
}

func (a *authenticator) verifyV2Header(r *http.Request, query url.Values, h string) (*signedRequest, *APIError) {
	accessKey, sig, ok := strings.Cut(strings.TrimPrefix(h, "AWS "), ":")
	if !ok {
		return nil, errMalformedAuth
	}
	if accessKey != a.creds.AccessKey {
		return nil, errInvalidAccessKey
	}
	dateHeader := r.Header.Get("X-Amz-Date")
	if dateHeader == "" {
		dateHeader = r.Header.Get("Date")
	}
	t, err := http.ParseTime(dateHeader)
	if err != nil {
		t, err = time.Parse(time.RFC1123Z, dateHeader)
	}
	if err != nil {
		return nil, apiErr(http.StatusForbidden, "AccessDenied", "AWS authentication requires a valid Date or x-amz-date header")
	}
	if d := a.now().Sub(t); d > maxClockSkew || d < -maxClockSkew {
		return nil, errRequestTimeTooSkew
	}
	date := r.Header.Get("Date")
	if r.Header.Get("X-Amz-Date") != "" {
		date = "" // x-amz-date is signed among the amz headers instead
	}
	return a.checkV2(r, query, date, sig)
}

func (a *authenticator) verifyV2Query(r *http.Request, query url.Values) (*signedRequest, *APIError) {
	if query.Get("AWSAccessKeyId") != a.creds.AccessKey {
		return nil, errInvalidAccessKey
	}
	expires, err := strconv.ParseInt(query.Get("Expires"), 10, 64)
	if err != nil {
		return nil, errMalformedAuth
	}
	if a.now().Unix() > expires {
		return nil, errExpiredPresign
	}
	return a.checkV2(r, query, query.Get("Expires"), query.Get("Signature"))
}

func (a *authenticator) checkV2(r *http.Request, query url.Values, date, sig string) (*signedRequest, *APIError) {
	var b strings.Builder
	b.WriteString(r.Method + "\n")
	b.WriteString(r.Header.Get("Content-Md5") + "\n")
	b.WriteString(r.Header.Get("Content-Type") + "\n")
	b.WriteString(date + "\n")

	var amz []string
	for name := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			amz = append(amz, lower)
		}
	}
	sort.Strings(amz)
	for _, name := range amz {
		b.WriteString(name + ":" + headerValue(r, name) + "\n")
	}
	b.WriteString(a.v2Resource(r, query))

	m := hmac.New(sha1.New, []byte(a.creds.SecretKey))
	m.Write([]byte(b.String()))
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return nil, errSignatureMismatch
	}
	return &signedRequest{payloadHash: unsignedPayload}, nil
}

func (a *authenticator) v2Resource(r *http.Request, query url.Values) string {
	res := canonicalURI(r)
	if a.domain != "" {
		host, _, _ := strings.Cut(r.Host, ":")
		if bucket, ok := strings.CutSuffix(host, "."+a.domain); ok && bucket != "" {
			res = "/" + bucket + res
		}
	}
	var subs []string
	for k, vals := range query {
		if !v2SubResources[k] {
			continue
		}
		if vals[0] == "" {
			subs = append(subs, k)
		} else {
			subs = append(subs, k+"="+vals[0])
		}
	}
	if len(subs) > 0 {
		sort.Strings(subs)
		res += "?" + strings.Join(subs, "&")
	}
	return res
}
