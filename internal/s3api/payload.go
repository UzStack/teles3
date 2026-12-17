package s3api

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"

	"teles3/internal/meta"
)

const (
	maxPutSize    = 5 << 30 // single PUT and single part, as in S3
	maxObjectSize = 5 << 40
	minPartSize   = 5 << 20
	maxPartNumber = 10000
)

// payload is a request body that is hashed and verified as it streams.
type payload struct {
	size        int64
	reader      io.Reader
	chunked     *chunkedReader
	md5         hash.Hash
	sha         hash.Hash // only when the client signed the payload hash
	expectedSHA string
	contentMD5  []byte
	checksum    *checksum
}

func openPayload(rq *request) (*payload, *APIError) {
	p := &payload{md5: md5.New()}
	var body io.Reader = rq.r.Body
	switch mode := rq.sig.payloadHash; mode {
	case streamingSigned, streamingSignedTrail, streamingUnsignTrail:
		size, err := strconv.ParseInt(rq.r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || size < 0 {
			return nil, errMissingLength
		}
		p.size = size
		p.chunked = newChunkedReader(body, rq.sig, mode != streamingUnsignTrail, mode != streamingSigned)
		body = p.chunked
	default:
		if rq.r.ContentLength < 0 {
			return nil, errMissingLength
		}
		p.size = rq.r.ContentLength
		if mode != unsignedPayload {
			p.sha = sha256.New()
			p.expectedSHA = mode
		}
	}
	if v := rq.r.Header.Get("Content-Md5"); v != "" {
		sum, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(sum) != md5.Size {
			return nil, errInvalidDigest
		}
		p.contentMD5 = sum
	}
	ck, apiError := requestChecksum(rq.r)
	if apiError != nil {
		return nil, apiError
	}
	p.checksum = ck

	writers := []io.Writer{p.md5}
	if p.sha != nil {
		writers = append(writers, p.sha)
	}
	if ck != nil {
		writers = append(writers, ck.h)
	}
	p.reader = io.TeeReader(body, io.MultiWriter(writers...))
	return p, nil
}

// verify runs after exactly size bytes were consumed: it checks that the body
// ends there and that every digest the client sent matches.
func (p *payload) verify() *APIError {
	var extra [1]byte
	n, err := io.ReadFull(p.reader, extra[:])
	if n > 0 {
		return errIncompleteBody
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return payloadError(err)
	}
	if p.sha != nil && hex.EncodeToString(p.sha.Sum(nil)) != p.expectedSHA {
		return errContentSHAMismatch
	}
	if p.contentMD5 != nil && string(p.md5.Sum(nil)) != string(p.contentMD5) {
		return errBadDigest
	}
	if p.checksum != nil {
		expected := p.checksum.expected
		if p.chunked != nil {
			if v := p.chunked.Trailer.Get(checksumHeader(p.checksum.alg)); v != "" {
				expected = v
			}
		}
		if expected != "" && expected != p.checksum.value() {
			return apiErr(http.StatusBadRequest, "BadDigest", fmt.Sprintf("The %s you specified did not match the calculated checksum.", p.checksum.alg))
		}
	}
	return nil
}

func (p *payload) etag() string { return hex.EncodeToString(p.md5.Sum(nil)) }

func payloadError(err error) *APIError {
	switch {
	case errors.Is(err, errChunkSignature):
		return errSignatureMismatch
	case errors.Is(err, errChunkFormat):
		return apiErr(http.StatusBadRequest, "IncompleteBody", "The request body is not valid aws-chunked encoding.")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errIncompleteBody
	}
	return nil
}

// exactReader fails with io.ErrUnexpectedEOF when r ends before n bytes.
type exactReader struct {
	r io.Reader
	n int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > e.n {
		p = p[:e.n]
	}
	n, err := e.r.Read(p)
	e.n -= int64(n)
	if errors.Is(err, io.EOF) {
		if e.n > 0 {
			return n, io.ErrUnexpectedEOF
		}
		err = nil
	}
	return n, err
}

// storeStream stores exactly size bytes from r as a series of blobs. The
// caller owns one reference on each returned blob.
func (s *Server) storeStream(ctx context.Context, r io.Reader, size int64) ([]meta.Blob, error) {
	var blobs []meta.Blob
	release := func() {
		if len(blobs) > 0 {
			if err := s.meta.ReleaseBlobs(context.WithoutCancel(ctx), blobs); err != nil {
				s.log.Error("release blobs", "err", err)
			}
		}
	}
	for remaining := size; remaining > 0; {
		n := min(remaining, s.cfg.ChunkSize)
		ref, err := s.blobs.Put(ctx, &exactReader{r: r, n: n}, n)
		if err != nil {
			release()
			return nil, err
		}
		b, err := s.meta.AddBlob(context.WithoutCancel(ctx), ref, n)
		if err != nil {
			// Not recorded, so remove it directly.
			if derr := s.blobs.Delete(context.WithoutCancel(ctx), []string{ref}); derr != nil {
				s.log.Error("delete unrecorded blob", "ref", ref, "err", derr)
			}
			release()
			return nil, err
		}
		blobs = append(blobs, b)
		remaining -= n
	}
	return blobs, nil
}

// storeBody streams a verified request body into blobs. On failure no blob
// stays referenced.
func (s *Server) storeBody(rq *request, maxSize int64) (*payload, []meta.Blob, *APIError) {
	p, apiError := openPayload(rq)
	if apiError != nil {
		return nil, nil, apiError
	}
	if p.size > maxSize {
		return nil, nil, errEntityTooLarge
	}
	blobs, err := s.storeStream(rq.ctx(), p.reader, p.size)
	if err != nil {
		if e := payloadError(err); e != nil {
			return nil, nil, e
		}
		return nil, nil, s.internal(rq, err)
	}
	if apiError := p.verify(); apiError != nil {
		if err := s.meta.ReleaseBlobs(context.WithoutCancel(rq.ctx()), blobs); err != nil {
			s.log.Error("release blobs", "err", err)
		}
		return nil, nil, apiError
	}
	return p, blobs, nil
}

// writeRange streams length bytes of obj, starting at start, to w.
func (s *Server) writeRange(ctx context.Context, blobs []meta.Blob, start, length int64, w io.Writer) error {
	var off int64
	for _, b := range blobs {
		if length <= 0 {
			break
		}
		end := off + b.Size
		if start < end {
			in := start - off
			n := min(b.Size-in, length)
			if err := s.blobs.ReadRange(ctx, b.Ref, b.Size, in, n, w); err != nil {
				return err
			}
			start += n
			length -= n
		}
		off = end
	}
	if length > 0 {
		return fmt.Errorf("object data is shorter than its recorded size")
	}
	return nil
}

func drainLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("body too large")
	}
	return b, nil
}

// readBody reads a small XML request body, decoding aws-chunked if used.
func readBody(rq *request, limit int64) ([]byte, *APIError) {
	return readBodyChecksum(rq, limit, true)
}

// readBodyChecksum reads a small body; bodyChecksum false means the
// x-amz-checksum-* headers describe something else than this body, as on
// CompleteMultipartUpload, where they are the whole object's checksum.
func readBodyChecksum(rq *request, limit int64, bodyChecksum bool) ([]byte, *APIError) {
	p, apiError := openPayload(rq)
	if apiError != nil {
		// Bodies of configuration calls may come without a length.
		if apiError != errMissingLength {
			return nil, apiError
		}
		b, err := drainLimited(rq.r.Body, limit)
		if err != nil {
			return nil, errMalformedXML
		}
		return b, nil
	}
	if p.size > limit {
		return nil, errMalformedXML
	}
	if !bodyChecksum {
		p.checksum = nil
	}
	b := make([]byte, p.size)
	if _, err := io.ReadFull(p.reader, b); err != nil {
		if e := payloadError(err); e != nil {
			return nil, e
		}
		return nil, errIncompleteBody
	}
	if apiError := p.verify(); apiError != nil {
		return nil, apiError
	}
	return b, nil
}

func quoteETag(etag string) string { return `"` + etag + `"` }

func unquoteETag(etag string) string {
	etag = strings.TrimSpace(etag)
	etag = strings.TrimPrefix(etag, "W/")
	return strings.ToLower(strings.Trim(etag, `"`))
}
