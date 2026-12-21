package s3api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"teles3/internal/meta"
)

const (
	// postChunk is the blob size of a browser form upload. The form does not
	// say how big the file is and the backend needs the size before an upload
	// starts, so each blob is read into memory first: one buffer per upload.
	postChunk     = 16 << 20
	maxPostFields = 1 << 20 // all form fields before the file together
)

func policyDenied(format string, args ...any) *APIError {
	return apiErr(http.StatusForbidden, "AccessDenied", "Invalid according to Policy: "+fmt.Sprintf(format, args...))
}

var errPostNoFile = apiErr(http.StatusBadRequest, "InvalidArgument", "POST requires exactly one file upload per request.")

// isPostUpload matches a browser-form upload (S3 POST Object), which carries
// its authorization in the form instead of the headers or the query.
func isPostUpload(r *http.Request, bucket, key string) bool {
	if r.Method != http.MethodPost || bucket == "" || key != "" || r.URL.RawQuery != "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "multipart/form-data"
}

// postPolicy is the decoded policy field of a form upload.
type postPolicy struct {
	expiration time.Time
	conditions []postCondition
	minSize    int64
	maxSize    int64
}

type postCondition struct {
	op    string // eq or starts-with
	field string // lower case, without $
	value string
}

func (s *Server) postObject(rq *request) *APIError {
	mr, err := rq.r.MultipartReader()
	if err != nil {
		return errMalformedPOST
	}
	fields := map[string]string{}
	var file *multipart.Part
	var size int64
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errMalformedPOST
		}
		name := strings.ToLower(part.FormName())
		if name == "file" {
			file = part // fields after the file are ignored, as in S3
			break
		}
		b, err := io.ReadAll(io.LimitReader(part, maxPostFields-size+1))
		if err != nil {
			return errMalformedPOST
		}
		if size += int64(len(b)); size > maxPostFields {
			return apiErr(http.StatusBadRequest, "MaxPostPreDataLengthExceeded", "Your POST request fields preceding the upload file were too large.")
		}
		if _, dup := fields[name]; dup {
			return apiErr(http.StatusBadRequest, "InvalidArgument", "Form field "+name+" is repeated.")
		}
		fields[name] = string(b)
	}
	if file == nil {
		return errPostNoFile
	}
	if fields["key"] == "" {
		return apiErr(http.StatusBadRequest, "InvalidArgument", "Bucket POST must contain a field named 'key'.")
	}
	rq.key = strings.ReplaceAll(fields["key"], "${filename}", file.FileName())
	if len(rq.key) > 1024 {
		return errKeyTooLong
	}
	policy, apiError := s.auth.verifyPost(fields)
	if apiError != nil {
		return apiError
	}
	if apiError := policy.check(rq.bucket, rq.key, fields); apiError != nil {
		return apiError
	}
	if _, err := s.meta.GetBucket(rq.ctx(), rq.bucket); err != nil {
		return s.internal(rq, err)
	}

	headers := map[string]string{}
	for _, name := range storedHeaders {
		if v := fields[strings.ToLower(name)]; v != "" {
			headers[name] = v
		}
	}
	for name, v := range fields {
		if strings.HasPrefix(name, "x-amz-meta-") {
			headers[name] = v
		}
	}
	sum := md5.New()
	blobs, size, err := s.storeUnsized(rq.ctx(), io.TeeReader(file, sum), policy.maxSize)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return errEntityTooLarge
		}
		return s.internal(rq, err)
	}
	if size < policy.minSize {
		s.releaseQuietly(rq, blobs)
		return errEntityTooSmall
	}
	obj := meta.Object{Bucket: rq.bucket, Key: rq.key, Size: size, ETag: hex.EncodeToString(sum.Sum(nil)),
		Headers: headers, Tags: map[string]string{}, ModifiedAt: time.Now(), Blobs: blobs}
	if err := s.meta.PutObject(context.WithoutCancel(rq.ctx()), obj); err != nil {
		s.releaseQuietly(rq, blobs)
		return s.internal(rq, err)
	}
	return s.postResponse(rq, fields, obj)
}

var errTooLarge = errors.New("upload larger than allowed")

// storeUnsized stores a stream of unknown length as blobs of up to postChunk
// bytes, refusing more than max bytes. The caller owns the returned blobs.
func (s *Server) storeUnsized(ctx context.Context, r io.Reader, max int64) ([]meta.Blob, int64, error) {
	chunk := min(postChunk, s.cfg.ChunkSize)
	buf := make([]byte, chunk)
	var blobs []meta.Blob
	var total int64
	fail := func(err error) ([]meta.Blob, int64, error) {
		if len(blobs) > 0 {
			if rerr := s.meta.ReleaseBlobs(context.WithoutCancel(ctx), blobs); rerr != nil {
				s.log.Error("release blobs", "err", rerr)
			}
		}
		return nil, 0, err
	}
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if total += int64(n); total > max {
				return fail(errTooLarge)
			}
			stored, serr := s.storeStream(ctx, bytes.NewReader(buf[:n]), int64(n))
			if serr != nil {
				return fail(serr)
			}
			blobs = append(blobs, stored...)
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return blobs, total, nil
		case err != nil:
			return fail(err)
		}
	}
}

type postResponse struct {
	XMLName  xml.Name `xml:"PostResponse"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

func (s *Server) postResponse(rq *request, fields map[string]string, obj meta.Object) *APIError {
	location := "/" + rq.bucket + "/" + uriEncode(obj.Key, false)
	h := rq.w.Header()
	h.Set("ETag", quoteETag(obj.ETag))
	h.Set("Location", location)
	if redirect := fields["success_action_redirect"]; redirect != "" {
		if u, err := url.Parse(redirect); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			q := u.Query()
			q.Set("bucket", rq.bucket)
			q.Set("key", obj.Key)
			q.Set("etag", quoteETag(obj.ETag))
			u.RawQuery = q.Encode()
			http.Redirect(rq.w, rq.r, u.String(), http.StatusSeeOther)
			return nil
		}
	}
	switch fields["success_action_status"] {
	case "201":
		writeXML(rq.w, http.StatusCreated, postResponse{Location: location, Bucket: rq.bucket, Key: obj.Key, ETag: quoteETag(obj.ETag)})
	case "200":
		rq.w.WriteHeader(http.StatusOK)
	default:
		rq.w.WriteHeader(http.StatusNoContent)
	}
	return nil
}

// verifyPost checks the signature of a form's policy, SigV4 or the SigV2
// that boto3 still uses by default, and decodes the policy.
func (a *authenticator) verifyPost(f map[string]string) (postPolicy, *APIError) {
	var p postPolicy
	if apiError := a.verifyPostSignature(f); apiError != nil {
		return p, apiError
	}
	raw, err := base64.StdEncoding.DecodeString(f["policy"])
	if err != nil {
		return p, policyDenied("Policy is not valid base64.")
	}
	p, err = parsePostPolicy(raw)
	if err != nil {
		return p, policyDenied("%v", err)
	}
	if !a.now().Before(p.expiration) {
		return p, policyDenied("Policy expired.")
	}
	return p, nil
}

func (a *authenticator) verifyPostSignature(f map[string]string) *APIError {
	if id, ok := f["awsaccesskeyid"]; ok {
		if id != a.creds.AccessKey {
			return errInvalidAccessKey
		}
		m := hmac.New(sha1.New, []byte(a.creds.SecretKey))
		m.Write([]byte(f["policy"]))
		if !hmac.Equal([]byte(base64.StdEncoding.EncodeToString(m.Sum(nil))), []byte(f["signature"])) {
			return errSignatureMismatch
		}
		return nil
	}
	if f["x-amz-algorithm"] != sigAlgorithm {
		return errUnsupportedAuth
	}
	cred, ok := parseCredential(f["x-amz-credential"])
	if !ok {
		return errMalformedAuth
	}
	if cred.accessKey != a.creds.AccessKey {
		return errInvalidAccessKey
	}
	if !strings.HasPrefix(f["x-amz-date"], cred.date) {
		return errMalformedAuth
	}
	want := signature(signingKey(a.creds.SecretKey, cred), f["policy"])
	if !hmac.Equal([]byte(want), []byte(f["x-amz-signature"])) {
		return errSignatureMismatch
	}
	return nil
}

func parsePostPolicy(raw []byte) (postPolicy, error) {
	p := postPolicy{maxSize: maxPutSize}
	var doc struct {
		Expiration string            `json:"expiration"`
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return p, fmt.Errorf("Policy is not valid JSON: %v", err)
	}
	exp, err := time.Parse(time.RFC3339Nano, doc.Expiration)
	if err != nil {
		return p, errors.New("Policy has no valid expiration.")
	}
	p.expiration = exp
	for _, c := range doc.Conditions {
		var exact map[string]string
		if json.Unmarshal(c, &exact) == nil {
			for k, v := range exact {
				p.conditions = append(p.conditions, postCondition{op: "eq", field: strings.ToLower(k), value: v})
			}
			continue
		}
		var list []any
		if err := json.Unmarshal(c, &list); err != nil || len(list) != 3 {
			return p, fmt.Errorf("Policy condition is not understood: %s", c)
		}
		op, _ := list[0].(string)
		op = strings.ToLower(op)
		if op == "content-length-range" {
			lo, okLo := policyInt(list[1])
			hi, okHi := policyInt(list[2])
			if !okLo || !okHi || lo < 0 || hi < lo {
				return p, fmt.Errorf("Policy condition is not understood: %s", c)
			}
			p.minSize, p.maxSize = lo, min(hi, maxPutSize)
			continue
		}
		field, _ := list[1].(string)
		value, ok := list[2].(string)
		if (op != "eq" && op != "starts-with") || !strings.HasPrefix(field, "$") || !ok {
			return p, fmt.Errorf("Policy condition is not understood: %s", c)
		}
		p.conditions = append(p.conditions, postCondition{op: op, field: strings.ToLower(field[1:]), value: value})
	}
	return p, nil
}

func policyInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), n == float64(int64(n))
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

// postExempt are form fields a policy does not have to mention.
func postExempt(name string) bool {
	switch name {
	case "policy", "x-amz-signature", "file", "awsaccesskeyid", "signature":
		return true
	}
	return strings.HasPrefix(name, "x-ignore-")
}

// check enforces the policy conditions; as in S3, every form field must be
// allowed by some condition, so a signed policy cannot be stretched.
func (p postPolicy) check(bucket, key string, fields map[string]string) *APIError {
	value := func(field string) string {
		switch field {
		case "bucket":
			return bucket
		case "key":
			return key
		}
		return fields[field]
	}
	covered := map[string]bool{}
	for _, c := range p.conditions {
		v := value(c.field)
		if (c.op == "eq" && v != c.value) || (c.op == "starts-with" && !strings.HasPrefix(v, c.value)) {
			return policyDenied("Policy Condition failed: [%q, \"$%s\", %q]", c.op, c.field, c.value)
		}
		covered[c.field] = true
	}
	for name := range fields {
		if !postExempt(name) && !covered[name] {
			return policyDenied("Extra input fields: %s", name)
		}
	}
	return nil
}
