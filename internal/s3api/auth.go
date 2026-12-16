package s3api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sigAlgorithm         = "AWS4-HMAC-SHA256"
	amzDateFormat        = "20060102T150405Z"
	unsignedPayload      = "UNSIGNED-PAYLOAD"
	streamingSigned      = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrail = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignTrail = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	emptySHA256          = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxClockSkew         = 15 * time.Minute
	maxPresignExpiry     = 7 * 24 * time.Hour
)

type Credentials struct {
	AccessKey string
	SecretKey string
}

// signedRequest is what a verified request tells the payload readers.
type signedRequest struct {
	payloadHash string // x-amz-content-sha256 value, or UNSIGNED-PAYLOAD
	signingKey  []byte
	amzDate     string
	scope       string
	signature   string
}

type authenticator struct {
	creds  Credentials
	domain string
	now    func() time.Time
}

func (a *authenticator) verify(r *http.Request, query url.Values) (*signedRequest, *APIError) {
	if h := r.Header.Get("Authorization"); h != "" {
		switch {
		case strings.HasPrefix(h, sigAlgorithm+" "):
			return a.verifyHeader(r, query, h)
		case strings.HasPrefix(h, "AWS "):
			return a.verifyV2Header(r, query, h)
		}
		return nil, errUnsupportedAuth
	}
	if query.Get("X-Amz-Algorithm") != "" {
		return a.verifyPresigned(r, query)
	}
	if query.Get("AWSAccessKeyId") != "" {
		return a.verifyV2Query(r, query)
	}
	return nil, errAccessDenied
}

type credentialScope struct {
	accessKey, date, region, service string
}

func parseCredential(v string) (credentialScope, bool) {
	p := strings.Split(v, "/")
	if len(p) != 5 || p[4] != "aws4_request" || p[3] != "s3" {
		return credentialScope{}, false
	}
	return credentialScope{p[0], p[1], p[2], p[3]}, true
}

func (c credentialScope) String() string {
	return c.date + "/" + c.region + "/" + c.service + "/aws4_request"
}

func (a *authenticator) verifyHeader(r *http.Request, query url.Values, h string) (*signedRequest, *APIError) {
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(h, sigAlgorithm+" "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil, errMalformedAuth
		}
		fields[k] = v
	}
	cred, ok := parseCredential(fields["Credential"])
	if !ok || fields["SignedHeaders"] == "" || fields["Signature"] == "" {
		return nil, errMalformedAuth
	}
	if cred.accessKey != a.creds.AccessKey {
		return nil, errInvalidAccessKey
	}
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		amzDate = r.Header.Get("Date")
		if t, err := http.ParseTime(amzDate); err == nil {
			amzDate = t.UTC().Format(amzDateFormat)
		}
	}
	t, err := time.Parse(amzDateFormat, amzDate)
	if err != nil || !strings.HasPrefix(amzDate, cred.date) {
		return nil, apiErr(http.StatusForbidden, "AccessDenied", "AWS authentication requires a valid Date or x-amz-date header")
	}
	if d := a.now().Sub(t); d > maxClockSkew || d < -maxClockSkew {
		return nil, errRequestTimeTooSkew
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		return nil, apiErr(http.StatusBadRequest, "InvalidRequest", "Missing required header for this request: x-amz-content-sha256")
	}
	if !validPayloadHash(payload) {
		return nil, apiErr(http.StatusBadRequest, "InvalidArgument", "x-amz-content-sha256 must be UNSIGNED-PAYLOAD, a streaming mode or a valid sha256 value.")
	}
	signedHeaders := strings.Split(fields["SignedHeaders"], ";")
	canonical := canonicalRequest(r, query, signedHeaders, payload, false)
	key := signingKey(a.creds.SecretKey, cred)
	want := signature(key, stringToSign(amzDate, cred.String(), canonical))
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return nil, errSignatureMismatch
	}
	return &signedRequest{payloadHash: payload, signingKey: key, amzDate: amzDate, scope: cred.String(), signature: want}, nil
}

func (a *authenticator) verifyPresigned(r *http.Request, query url.Values) (*signedRequest, *APIError) {
	if query.Get("X-Amz-Algorithm") != sigAlgorithm {
		return nil, errUnsupportedAuth
	}
	cred, ok := parseCredential(query.Get("X-Amz-Credential"))
	if !ok {
		return nil, errMalformedAuth
	}
	if cred.accessKey != a.creds.AccessKey {
		return nil, errInvalidAccessKey
	}
	amzDate := query.Get("X-Amz-Date")
	t, err := time.Parse(amzDateFormat, amzDate)
	if err != nil || !strings.HasPrefix(amzDate, cred.date) {
		return nil, errMalformedAuth
	}
	expires, err := strconv.Atoi(query.Get("X-Amz-Expires"))
	if err != nil || expires < 0 || time.Duration(expires)*time.Second > maxPresignExpiry {
		return nil, apiErr(http.StatusBadRequest, "AuthorizationQueryParametersError", "X-Amz-Expires must be between 0 and 604800 seconds")
	}
	now := a.now()
	if t.Sub(now) > maxClockSkew {
		return nil, errRequestTimeTooSkew
	}
	if now.After(t.Add(time.Duration(expires) * time.Second)) {
		return nil, errExpiredPresign
	}
	payload := unsignedPayload
	if v := r.Header.Get("X-Amz-Content-Sha256"); v != "" {
		payload = v
	}
	signedHeaders := strings.Split(query.Get("X-Amz-SignedHeaders"), ";")
	canonical := canonicalRequest(r, query, signedHeaders, payload, true)
	key := signingKey(a.creds.SecretKey, cred)
	want := signature(key, stringToSign(amzDate, cred.String(), canonical))
	if !hmac.Equal([]byte(want), []byte(query.Get("X-Amz-Signature"))) {
		return nil, errSignatureMismatch
	}
	return &signedRequest{payloadHash: payload, signingKey: key, amzDate: amzDate, scope: cred.String(), signature: want}, nil
}

func validPayloadHash(v string) bool {
	switch v {
	case unsignedPayload, streamingSigned, streamingSignedTrail, streamingUnsignTrail:
		return true
	}
	if len(v) != 64 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

func canonicalRequest(r *http.Request, query url.Values, signedHeaders []string, payload string, presigned bool) string {
	var b strings.Builder
	b.WriteString(r.Method)
	b.WriteByte('\n')
	b.WriteString(canonicalURI(r))
	b.WriteByte('\n')
	b.WriteString(canonicalQuery(query, presigned))
	b.WriteByte('\n')
	for _, h := range signedHeaders {
		b.WriteString(h)
		b.WriteByte(':')
		b.WriteString(headerValue(r, h))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signedHeaders, ";"))
	b.WriteByte('\n')
	b.WriteString(payload)
	return b.String()
}

// canonicalURI is the path exactly as the client sent it: S3 signs the
// client's own encoding and does not normalise it.
func canonicalURI(r *http.Request) string {
	p := r.RequestURI
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if u, err := url.ParseRequestURI(p); err == nil && u.IsAbs() {
		p = u.EscapedPath()
	}
	if p == "" {
		return "/"
	}
	return p
}

func canonicalQuery(query url.Values, presigned bool) string {
	keys := make([]string, 0, len(query))
	for k := range query {
		if presigned && k == "X-Amz-Signature" {
			continue
		}
		keys = append(keys, k)
	}
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), query[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			pairs = append(pairs, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func headerValue(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		if v := r.Header.Get("Content-Length"); v != "" {
			return v
		}
		return strconv.FormatInt(r.ContentLength, 10)
	case "transfer-encoding":
		return strings.Join(r.TransferEncoding, ",")
	}
	vals := r.Header.Values(name)
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(out, ",")
}

// uriEncode implements the UriEncode function of the SigV4 specification.
func uriEncode(s string, encodeSlash bool) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexChars[c>>4])
		b.WriteByte(hexChars[c&15])
	}
	return b.String()
}

func stringToSign(amzDate, scope, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return sigAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signingKey(secret string, c credentialScope) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), c.date)
	k = hmacSHA256(k, c.region)
	k = hmacSHA256(k, c.service)
	return hmacSHA256(k, "aws4_request")
}

func signature(key []byte, toSign string) string {
	return hex.EncodeToString(hmacSHA256(key, toSign))
}

// parseQuery decodes the raw query like S3 does: '+' stays a plus sign.
func parseQuery(raw string) url.Values {
	out := url.Values{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		dk, err := url.PathUnescape(k)
		if err != nil {
			dk = k
		}
		dv, err := url.PathUnescape(v)
		if err != nil {
			dv = v
		}
		out[dk] = append(out[dk], dv)
	}
	return out
}
