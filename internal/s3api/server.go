// Package s3api serves the Amazon S3 REST API on top of the metadata store and
// a blob backend.
package s3api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"teles3/internal/blob"
	"teles3/internal/meta"
)

type Config struct {
	Credentials Credentials
	Region      string
	// ChunkSize is the largest blob an object is split into.
	ChunkSize int64
	// Domain enables virtual-hosted style requests (bucket.Domain).
	Domain string
	// CORSOrigins lists browser origins allowed to call the API; "*" allows any.
	CORSOrigins []string
	// ServerName goes in the Server response header.
	ServerName string
	Logger     *slog.Logger
}

type Server struct {
	cfg   Config
	meta  *meta.Store
	blobs blob.Store
	auth  authenticator
	log   *slog.Logger
}

func New(cfg Config, m *meta.Store, b blob.Store) *Server {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.ServerName == "" {
		cfg.ServerName = "TeleS3"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Server{cfg: cfg, meta: m, blobs: b, auth: authenticator{creds: cfg.Credentials, domain: cfg.Domain, now: time.Now}, log: cfg.Logger}
}

// request carries what every handler needs.
type request struct {
	w      http.ResponseWriter
	r      *http.Request
	q      url.Values
	bucket string
	key    string
	sig    *signedRequest
	id     string
}

func (rq *request) ctx() context.Context { return rq.r.Context() }

func (rq *request) has(sub string) bool { _, ok := rq.q[sub]; return ok }

type handlerFunc func(*Server, *request) *APIError

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rq := &request{w: w, r: r, q: parseQuery(r.URL.RawQuery), id: newID(8)}
	w.Header().Set("x-amz-request-id", rq.id)
	w.Header().Set("Server", s.cfg.ServerName)
	if s.applyCORS(w, r) && r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK) // preflight: browsers send it without credentials
		return
	}

	apiError := s.serve(rq)
	if apiError != nil {
		writeError(w, r, apiError, rq.id)
	}
	level := slog.LevelDebug
	switch {
	case apiError == nil:
	case apiError.Status >= 500:
		level = slog.LevelError
	case rejectedBody(apiError):
		// The client's upload failed here (bad checksum, short body): it may
		// abort a long multipart upload, so the reason must be in the log.
		level = slog.LevelWarn
	}
	args := []any{"id", rq.id, "method", r.Method, "path", r.URL.Path,
		"query", r.URL.RawQuery, "error", errCode(apiError), "duration", time.Since(start)}
	if level == slog.LevelWarn {
		args = append(args, "message", apiError.Message, "length", r.ContentLength)
	}
	s.log.Log(r.Context(), level, "request", args...)
}

// applyCORS adds CORS headers when the request's origin is allowed.
func (s *Server) applyCORS(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	allowed := false
	for _, o := range s.cfg.CORSOrigins {
		if o == "*" || o == origin {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, DELETE")
	if req := r.Header.Get("Access-Control-Request-Headers"); req != "" {
		h.Set("Access-Control-Allow-Headers", req)
	}
	h.Set("Access-Control-Expose-Headers", "ETag, Content-Length, Content-Range, Accept-Ranges, Last-Modified, x-amz-request-id, x-amz-version-id")
	h.Set("Access-Control-Max-Age", "3600")
	return true
}

func errCode(e *APIError) string {
	if e == nil {
		return ""
	}
	return e.Code
}

func (s *Server) serve(rq *request) *APIError {
	rq.bucket, rq.key = s.route(rq.r)
	if isPostUpload(rq.r, rq.bucket, rq.key) && ValidBucketName(rq.bucket) {
		// Authorized by the signed policy inside the form.
		return s.postObject(rq)
	}
	sig, authErr := s.auth.verify(rq.r, rq.q)
	// An unsigned read goes through when the bucket's policy makes it public.
	if authErr != nil && (authErr != errAccessDenied || !s.anonymousAllowed(rq)) {
		return authErr
	}
	rq.sig = sig
	if rq.bucket != "" && !ValidBucketName(rq.bucket) {
		if rq.r.Method == http.MethodPut && rq.key == "" {
			return errInvalidBucketName
		}
		return errNoSuchBucket
	}
	if len(rq.key) > 1024 {
		return errKeyTooLong
	}
	h := s.pick(rq)
	if h == nil {
		return errNotImplemented
	}
	return h(s, rq)
}

// route splits a request into bucket and key, path-style or virtual-hosted.
func (s *Server) route(r *http.Request) (bucket, key string) {
	path := r.URL.Path
	if s.cfg.Domain != "" {
		host := r.Host
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h
		}
		if b, ok := strings.CutSuffix(host, "."+s.cfg.Domain); ok && b != "" {
			return b, strings.TrimPrefix(path, "/")
		}
	}
	path = strings.TrimPrefix(path, "/")
	bucket, key, _ = strings.Cut(path, "/")
	return bucket, key
}

func (s *Server) pick(rq *request) handlerFunc {
	m := rq.r.Method
	switch {
	case rq.bucket == "":
		if m == http.MethodGet {
			return (*Server).listBuckets
		}
		return methodNotAllowed
	case rq.key == "":
		return s.pickBucket(rq, m)
	default:
		return s.pickObject(rq, m)
	}
}

func methodNotAllowed(*Server, *request) *APIError { return errMethodNotAllowed }

// unsupportedBucketConfig lists bucket subresources this gateway does not
// configure: reads report "not configured", writes are refused.
var unsupportedBucketConfig = map[string]*APIError{
	"cors":              errNoSuchCORS,
	"lifecycle":         errNoSuchLifecycle,
	"encryption":        errNoSuchEncryption,
	"website":           errNoSuchWebsite,
	"object-lock":       errObjectLockNotFound,
	"replication":       apiErr(http.StatusNotFound, "ReplicationConfigurationNotFoundError", "The replication configuration was not found"),
	"ownershipControls": apiErr(http.StatusNotFound, "OwnershipControlsNotFoundError", "The bucket ownership controls were not found"),
	"publicAccessBlock": apiErr(http.StatusNotFound, "NoSuchPublicAccessBlockConfiguration", "The public access block configuration was not found"),
}

func (s *Server) pickBucket(rq *request, m string) handlerFunc {
	for sub, notFound := range unsupportedBucketConfig {
		if !rq.has(sub) {
			continue
		}
		switch m {
		case http.MethodGet:
			return withBucket(func(*Server, *request) *APIError { return notFound })
		case http.MethodDelete:
			return withBucket(func(_ *Server, rq *request) *APIError { rq.w.WriteHeader(http.StatusNoContent); return nil })
		default:
			return nil
		}
	}
	if rq.has("policy") {
		switch m {
		case http.MethodGet:
			return withBucket((*Server).getBucketPolicy)
		case http.MethodPut:
			return withBucket((*Server).putBucketPolicy)
		case http.MethodDelete:
			return withBucket((*Server).deleteBucketPolicy)
		}
		return nil
	}
	switch m {
	case http.MethodGet:
		switch {
		case rq.has("location"):
			return withBucket((*Server).getBucketLocation)
		case rq.has("versioning"):
			return withBucket((*Server).getBucketVersioning)
		case rq.has("acl"):
			return withBucket(func(_ *Server, rq *request) *APIError { writeXML(rq.w, http.StatusOK, ownerACL()); return nil })
		case rq.has("tagging"):
			return withBucket(func(*Server, *request) *APIError { return errNoSuchTagSet })
		case rq.has("logging"):
			return withBucket(func(_ *Server, rq *request) *APIError {
				writeXML(rq.w, http.StatusOK, struct {
					XMLName struct{} `xml:"BucketLoggingStatus"`
					Xmlns   string   `xml:"xmlns,attr"`
				}{Xmlns: s3Namespace})
				return nil
			})
		case rq.has("notification"):
			return withBucket(func(_ *Server, rq *request) *APIError {
				writeXML(rq.w, http.StatusOK, struct {
					XMLName struct{} `xml:"NotificationConfiguration"`
					Xmlns   string   `xml:"xmlns,attr"`
				}{Xmlns: s3Namespace})
				return nil
			})
		case rq.has("uploads"):
			return withBucket((*Server).listMultipartUploads)
		case rq.has("versions"):
			return withBucket((*Server).listObjectVersions)
		case rq.q.Get("list-type") == "2":
			return withBucket((*Server).listObjectsV2)
		case len(rq.q) == 0 || onlyListParams(rq.q):
			return withBucket((*Server).listObjectsV1)
		}
	case http.MethodHead:
		return withBucket(func(s *Server, rq *request) *APIError {
			rq.w.Header().Set("x-amz-bucket-region", s.cfg.Region)
			rq.w.WriteHeader(http.StatusOK)
			return nil
		})
	case http.MethodPut:
		switch {
		case rq.has("acl"):
			return withBucket(func(_ *Server, rq *request) *APIError { rq.w.WriteHeader(http.StatusOK); return nil })
		case len(rq.q) == 0:
			return (*Server).createBucket
		}
	case http.MethodDelete:
		if rq.has("tagging") {
			return withBucket(func(_ *Server, rq *request) *APIError { rq.w.WriteHeader(http.StatusNoContent); return nil })
		}
		if len(rq.q) == 0 {
			return (*Server).deleteBucket
		}
	case http.MethodPost:
		if rq.has("delete") {
			return withBucket((*Server).deleteObjects)
		}
	}
	return nil
}

var listParams = map[string]bool{"prefix": true, "delimiter": true, "marker": true, "max-keys": true, "encoding-type": true, "x-id": true}

func onlyListParams(q url.Values) bool {
	for k := range q {
		if !listParams[k] && !strings.HasPrefix(k, "X-Amz-") {
			return false
		}
	}
	return true
}

func (s *Server) pickObject(rq *request, m string) handlerFunc {
	copySource := rq.r.Header.Get("X-Amz-Copy-Source") != ""
	switch m {
	case http.MethodGet:
		switch {
		case rq.has("uploadId"):
			return withBucket((*Server).listParts)
		case rq.has("tagging"):
			return withBucket((*Server).getObjectTagging)
		case rq.has("acl"):
			return withBucket((*Server).getObjectACL)
		case rq.has("attributes"), rq.has("torrent"), rq.has("retention"), rq.has("legal-hold"):
			return nil
		default:
			return withBucket((*Server).getObject)
		}
	case http.MethodHead:
		return withBucket((*Server).getObject)
	case http.MethodPut:
		switch {
		case rq.has("uploadId") && rq.has("partNumber"):
			if copySource {
				return withBucket((*Server).uploadPartCopy)
			}
			return withBucket((*Server).uploadPart)
		case rq.has("tagging"):
			return withBucket((*Server).putObjectTagging)
		case rq.has("acl"):
			return withBucket((*Server).putObjectACL)
		case rq.has("retention"), rq.has("legal-hold"):
			return nil
		case copySource:
			return withBucket((*Server).copyObject)
		default:
			return withBucket((*Server).putObject)
		}
	case http.MethodDelete:
		switch {
		case rq.has("uploadId"):
			return withBucket((*Server).abortMultipartUpload)
		case rq.has("tagging"):
			return withBucket((*Server).deleteObjectTagging)
		default:
			return withBucket((*Server).deleteObject)
		}
	case http.MethodPost:
		switch {
		case rq.has("uploads"):
			return withBucket((*Server).createMultipartUpload)
		case rq.has("uploadId"):
			return withBucket((*Server).completeMultipartUpload)
		}
		return nil
	}
	return methodNotAllowed
}

// withBucket answers NoSuchBucket before running h on a missing bucket.
func withBucket(h handlerFunc) handlerFunc {
	return func(s *Server, rq *request) *APIError {
		if _, err := s.meta.GetBucket(rq.ctx(), rq.bucket); err != nil {
			return s.internal(rq, err)
		}
		return h(s, rq)
	}
}

// internal maps store errors to S3 errors and logs unexpected ones.
func (s *Server) internal(rq *request, err error) *APIError {
	var apiError *APIError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &apiError):
		return apiError
	case errors.Is(err, meta.ErrNoSuchBucket):
		return errNoSuchBucket
	case errors.Is(err, meta.ErrNotFound):
		return errNoSuchKey
	case errors.Is(err, context.Canceled):
		return apiErr(499, "RequestCanceled", "The client closed the request.")
	}
	s.log.Error("internal error", "id", rq.id, "method", rq.r.Method, "path", rq.r.URL.Path, "err", err)
	return errInternal
}

// --- service and bucket handlers ---

func (s *Server) listBuckets(rq *request) *APIError {
	buckets, err := s.meta.ListBuckets(rq.ctx())
	if err != nil {
		return s.internal(rq, err)
	}
	res := listAllMyBucketsResult{Xmlns: s3Namespace, Owner: defaultOwner}
	for _, b := range buckets {
		res.Buckets = append(res.Buckets, bucketEntry{Name: b.Name, CreationDate: s3Time(b.CreatedAt)})
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

var (
	bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipLikeRe     = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
)

// ValidBucketName reports whether name follows the S3 bucket naming rules.
func ValidBucketName(name string) bool {
	return bucketNameRe.MatchString(name) && !ipLikeRe.MatchString(name) && !strings.Contains(name, "..")
}

func (s *Server) createBucket(rq *request) *APIError {
	if _, err := drainLimited(rq.r.Body, 64<<10); err != nil {
		return errMalformedXML
	}
	err := s.meta.CreateBucket(rq.ctx(), rq.bucket)
	if errors.Is(err, meta.ErrExists) {
		return errBucketExists
	}
	if err != nil {
		return s.internal(rq, err)
	}
	rq.w.Header().Set("Location", "/"+rq.bucket)
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) deleteBucket(rq *request) *APIError {
	err := s.meta.DeleteBucket(rq.ctx(), rq.bucket)
	switch {
	case errors.Is(err, meta.ErrNotEmpty):
		return errBucketNotEmpty
	case err != nil:
		return s.internal(rq, err)
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getBucketLocation(rq *request) *APIError {
	region := s.cfg.Region
	if region == "us-east-1" {
		region = "" // S3 reports the default region as an empty constraint
	}
	writeXML(rq.w, http.StatusOK, locationConstraint{Xmlns: s3Namespace, Value: region})
	return nil
}

func (s *Server) getBucketVersioning(rq *request) *APIError {
	writeXML(rq.w, http.StatusOK, versioningConfiguration{Xmlns: s3Namespace})
	return nil
}

func newID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on Linux
	}
	return strings.ToUpper(hex.EncodeToString(b))
}

// rejectedBody tells whether a request failed on the data it sent.
func rejectedBody(e *APIError) bool {
	switch e.Code {
	case "BadDigest", "XAmzContentSHA256Mismatch", "IncompleteBody", "InvalidDigest", "EntityTooLarge", "EntityTooSmall", "InvalidPart", "InvalidPartOrder":
		return true
	}
	return false
}
