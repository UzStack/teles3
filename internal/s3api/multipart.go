package s3api

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"teles3/internal/meta"
)

func (s *Server) createMultipartUpload(rq *request) *APIError {
	headers, apiError := headersFromRequest(rq.r)
	if apiError != nil {
		return apiError
	}
	if raw := rq.r.Header.Get("X-Amz-Tagging"); raw != "" {
		if _, apiError := parseTagging(raw); apiError != nil {
			return apiError
		}
		headers[taggingHeader] = raw
	}
	u := meta.Upload{ID: newID(16), Bucket: rq.bucket, Key: rq.key, Headers: headers, CreatedAt: time.Now()}
	if err := s.meta.CreateUpload(rq.ctx(), u); err != nil {
		return s.internal(rq, err)
	}
	writeXML(rq.w, http.StatusOK, initiateMultipartUploadResult{Xmlns: s3Namespace, Bucket: rq.bucket, Key: rq.key, UploadID: u.ID})
	return nil
}

// upload finds the multipart upload named by the uploadId parameter.
func (s *Server) upload(rq *request) (meta.Upload, *APIError) {
	u, err := s.meta.GetUpload(rq.ctx(), rq.bucket, rq.key, rq.q.Get("uploadId"))
	if errors.Is(err, meta.ErrNotFound) {
		return u, errNoSuchUpload
	}
	if err != nil {
		return u, s.internal(rq, err)
	}
	return u, nil
}

func partNumber(rq *request) (int, *APIError) {
	n, err := strconv.Atoi(rq.q.Get("partNumber"))
	if err != nil || n < 1 || n > maxPartNumber {
		return 0, errInvalidPartNumber
	}
	return n, nil
}

func (s *Server) uploadPart(rq *request) *APIError {
	n, apiError := partNumber(rq)
	if apiError != nil {
		return apiError
	}
	if _, apiError := s.upload(rq); apiError != nil {
		return apiError
	}
	p, blobs, apiError := s.storeBody(rq, maxPutSize)
	if apiError != nil {
		return apiError
	}
	if apiError := s.savePart(rq, n, p.size, p.etag(), blobs); apiError != nil {
		return apiError
	}
	rq.w.Header().Set("ETag", quoteETag(p.etag()))
	if p.checksum != nil {
		rq.w.Header().Set(checksumHeader(p.checksum.alg), p.checksum.value())
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Server) savePart(rq *request, n int, size int64, etag string, blobs []meta.Blob) *APIError {
	ids := make([]int64, len(blobs))
	for i, b := range blobs {
		ids[i] = b.ID
	}
	err := s.meta.PutPart(context.WithoutCancel(rq.ctx()), rq.q.Get("uploadId"), meta.Part{Number: n, Size: size, ETag: etag, ModifiedAt: time.Now(), BlobIDs: ids})
	if err != nil {
		s.releaseQuietly(rq, blobs)
		if errors.Is(err, meta.ErrNotFound) {
			return errNoSuchUpload // aborted while the part was uploading
		}
		return s.internal(rq, err)
	}
	return nil
}

// uploadPartCopy makes a range of an existing object a part. A range made of
// whole blobs shares them, as clients copy big objects part by part and
// re-uploading would take as long as the first upload; any other range is
// streamed through.
func (s *Server) uploadPartCopy(rq *request) *APIError {
	n, apiError := partNumber(rq)
	if apiError != nil {
		return apiError
	}
	if _, apiError := s.upload(rq); apiError != nil {
		return apiError
	}
	srcBucket, srcKey, apiError := parseCopySource(rq.r.Header.Get("X-Amz-Copy-Source"))
	if apiError != nil {
		return apiError
	}
	src, err := s.meta.GetObject(rq.ctx(), srcBucket, srcKey)
	if err != nil {
		return s.internal(rq, err)
	}
	if apiError := checkReadPreconditions(rq.r.Header, "X-Amz-Copy-Source-", src); apiError != nil {
		return apiError
	}
	start, length := int64(0), src.Size
	if v := rq.r.Header.Get("X-Amz-Copy-Source-Range"); v != "" {
		a, l, ok, apiError := parseRange(v, src.Size)
		if apiError != nil || !ok {
			return apiErr(http.StatusBadRequest, "InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
		}
		start, length = a, l
	}
	if length > maxPutSize {
		return errEntityTooLarge
	}

	if whole := wholeBlobs(src.Blobs, start, length); whole != nil {
		retained, err := s.meta.RetainBlobs(rq.ctx(), whole)
		if err != nil {
			return s.internal(rq, err)
		}
		if retained {
			etag := sharedETag(whole)
			if apiError := s.savePart(rq, n, length, etag, whole); apiError != nil {
				return apiError
			}
			writeXML(rq.w, http.StatusOK, copyPartResult{Xmlns: s3Namespace, LastModified: s3Time(time.Now()), ETag: quoteETag(etag)})
			return nil
		}
	}

	ctx, cancel := context.WithCancel(rq.ctx())
	defer cancel()
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(s.writeRange(ctx, src.Blobs, start, length, pw))
	}()
	sum := md5.New()
	blobs, err := s.storeStream(ctx, io.TeeReader(pr, sum), length)
	pr.CloseWithError(errors.New("copy finished"))
	if err != nil {
		return s.internal(rq, err)
	}
	etag := hex.EncodeToString(sum.Sum(nil))
	if apiError := s.savePart(rq, n, length, etag, blobs); apiError != nil {
		return apiError
	}
	writeXML(rq.w, http.StatusOK, copyPartResult{Xmlns: s3Namespace, LastModified: s3Time(time.Now()), ETag: quoteETag(etag)})
	return nil
}

func (s *Server) completeMultipartUpload(rq *request) *APIError {
	u, apiError := s.upload(rq)
	if apiError != nil {
		return apiError
	}
	// mc and newer SDKs send the full object's CRC here: not the XML's.
	body, apiError := readBodyChecksum(rq, 4<<20, false)
	if apiError != nil {
		return apiError
	}
	var req completeMultipartUpload
	if err := xml.Unmarshal(body, &req); err != nil || len(req.Parts) == 0 {
		return errMalformedXML
	}
	numbers := make([]int, len(req.Parts))
	for i, p := range req.Parts {
		if i > 0 && p.PartNumber <= req.Parts[i-1].PartNumber {
			return errInvalidPartOrder
		}
		numbers[i] = p.PartNumber
	}
	if apiError := s.checkWritePreconditions(rq); apiError != nil {
		return apiError
	}
	obj, err := s.meta.CompleteUpload(context.WithoutCancel(rq.ctx()), u, numbers, func(parts []meta.Part, obj *meta.Object) error {
		sum := md5.New()
		sizes := make([]int64, len(parts))
		for i, p := range parts {
			if unquoteETag(req.Parts[i].ETag) != p.ETag {
				return errInvalidPart
			}
			if i < len(parts)-1 && p.Size < minPartSize {
				return errEntityTooSmall
			}
			raw, err := hex.DecodeString(p.ETag)
			if err != nil {
				return fmt.Errorf("part %d has a malformed etag: %w", p.Number, err)
			}
			sum.Write(raw)
			sizes[i] = p.Size
		}
		if obj.Size > maxObjectSize {
			return errEntityTooLarge
		}
		obj.ETag = hex.EncodeToString(sum.Sum(nil)) + "-" + strconv.Itoa(len(parts))
		headers := make(map[string]string, len(obj.Headers)+1)
		for k, v := range obj.Headers {
			headers[k] = v
		}
		if raw, ok := headers[taggingHeader]; ok {
			tags, apiError := parseTagging(raw)
			if apiError != nil {
				return apiError
			}
			obj.Tags = tags
			delete(headers, taggingHeader)
		}
		sizesJSON, err := json.Marshal(sizes)
		if err != nil {
			return err
		}
		headers[partsHeader] = string(sizesJSON)
		obj.Headers = headers
		return nil
	})
	if errors.Is(err, meta.ErrInvalidPart) {
		return errInvalidPart
	}
	if err != nil {
		return s.internal(rq, err)
	}
	writeXML(rq.w, http.StatusOK, completeMultipartUploadResult{Xmlns: s3Namespace, Location: "/" + rq.bucket + "/" + rq.key,
		Bucket: rq.bucket, Key: rq.key, ETag: quoteETag(obj.ETag)})
	return nil
}

func (s *Server) abortMultipartUpload(rq *request) *APIError {
	err := s.meta.AbortUpload(rq.ctx(), rq.bucket, rq.key, rq.q.Get("uploadId"))
	if errors.Is(err, meta.ErrNotFound) {
		return errNoSuchUpload
	}
	if err != nil {
		return s.internal(rq, err)
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) listParts(rq *request) *APIError {
	u, apiError := s.upload(rq)
	if apiError != nil {
		return apiError
	}
	maxParts, apiError := parseMaxKeys(rq.q, "max-parts", 1000)
	if apiError != nil {
		return apiError
	}
	marker := 0
	if v := rq.q.Get("part-number-marker"); v != "" {
		var err error
		if marker, err = strconv.Atoi(v); err != nil || marker < 0 {
			return errInvalidArgument
		}
	}
	parts, err := s.meta.ListParts(rq.ctx(), u.ID, marker, maxParts+1)
	if err != nil {
		return s.internal(rq, err)
	}
	res := listPartsResult{Xmlns: s3Namespace, Bucket: rq.bucket, Key: rq.key, UploadID: u.ID, Initiator: defaultOwner, Owner: defaultOwner,
		StorageClass: "STANDARD", PartNumberMarker: marker, MaxParts: maxParts}
	if len(parts) > maxParts {
		parts, res.IsTruncated = parts[:maxParts], true
	}
	for _, p := range parts {
		res.Parts = append(res.Parts, partEntry{PartNumber: p.Number, LastModified: s3Time(p.ModifiedAt), ETag: quoteETag(p.ETag), Size: p.Size})
		res.NextPartNumberMarker = p.Number
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

func (s *Server) listMultipartUploads(rq *request) *APIError {
	maxUploads, apiError := parseMaxKeys(rq.q, "max-uploads", 1000)
	if apiError != nil {
		return apiError
	}
	prefix, keyMarker, idMarker := rq.q.Get("prefix"), rq.q.Get("key-marker"), rq.q.Get("upload-id-marker")
	if keyMarker == "" {
		idMarker = ""
	}
	uploads, err := s.meta.ListUploads(rq.ctx(), rq.bucket, prefix, keyMarker, idMarker, maxUploads+1)
	if err != nil {
		return s.internal(rq, err)
	}
	res := listMultipartUploadsResult{Xmlns: s3Namespace, Bucket: rq.bucket, KeyMarker: keyMarker, UploadIDMarker: idMarker,
		Prefix: prefix, MaxUploads: maxUploads}
	if len(uploads) > maxUploads {
		uploads, res.IsTruncated = uploads[:maxUploads], true
	}
	for _, u := range uploads {
		res.Uploads = append(res.Uploads, uploadEntry{Key: u.Key, UploadID: u.ID, Initiator: defaultOwner, Owner: defaultOwner,
			StorageClass: "STANDARD", Initiated: s3Time(u.CreatedAt)})
		res.NextKeyMarker, res.NextUploadIDMarker = u.Key, u.ID
	}
	writeXML(rq.w, http.StatusOK, res)
	return nil
}

// wholeBlobs returns the blobs that exactly make up [start, start+length), or
// nil when the range cuts through a blob.
func wholeBlobs(blobs []meta.Blob, start, length int64) []meta.Blob {
	var out []meta.Blob
	var pos int64
	end := start + length
	for _, b := range blobs {
		bEnd := pos + b.Size
		switch {
		case bEnd <= start:
		case pos >= end:
			return finished(out, pos, end)
		case pos < start || bEnd > end:
			return nil
		default:
			out = append(out, b)
		}
		pos = bEnd
	}
	return finished(out, pos, end)
}

func finished(out []meta.Blob, pos, end int64) []meta.Blob {
	if len(out) == 0 || pos < end {
		return nil
	}
	return out
}

// sharedETag stands in for the MD5 of a part made of shared blobs, which is
// not known without reading them.
func sharedETag(blobs []meta.Blob) string {
	sum := md5.New()
	for _, b := range blobs {
		io.WriteString(sum, b.Ref)
	}
	return hex.EncodeToString(sum.Sum(nil))
}
