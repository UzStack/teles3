package s3api

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"strings"
)

// crc64NVME is CRC-64/NVME in the reflected form hash/crc64 expects.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

var checksumAlgorithms = map[string]func() hash.Hash{
	"CRC32":     func() hash.Hash { return crc32.NewIEEE() },
	"CRC32C":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"CRC64NVME": func() hash.Hash { return crc64.New(crc64NVME) },
	"SHA1":      sha1.New,
	"SHA256":    sha256.New,
}

func checksumHeader(alg string) string { return "x-amz-checksum-" + strings.ToLower(alg) }

// checksum is an additional S3 checksum computed while a body streams in.
type checksum struct {
	alg      string
	h        hash.Hash
	expected string // base64, from a header or set later from a trailer
}

// requestChecksum finds which checksum the client sends or announces.
func requestChecksum(r *http.Request) (*checksum, *APIError) {
	alg := strings.ToUpper(r.Header.Get("X-Amz-Sdk-Checksum-Algorithm"))
	if alg == "" {
		alg = strings.ToUpper(r.Header.Get("X-Amz-Checksum-Algorithm"))
	}
	if t := r.Header.Get("X-Amz-Trailer"); t != "" {
		alg = strings.ToUpper(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(t)), "x-amz-checksum-"))
	}
	var expected string
	for name := range checksumAlgorithms {
		if v := r.Header.Get(checksumHeader(name)); v != "" {
			alg, expected = name, v
		}
	}
	if alg == "" {
		return nil, nil
	}
	newHash, ok := checksumAlgorithms[alg]
	if !ok {
		return nil, apiErr(http.StatusBadRequest, "InvalidRequest", "Value for x-amz-checksum-algorithm header is invalid.")
	}
	return &checksum{alg: alg, h: newHash(), expected: expected}, nil
}

func (c *checksum) value() string { return base64.StdEncoding.EncodeToString(c.h.Sum(nil)) }
