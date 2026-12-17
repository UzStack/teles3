package s3api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Vectors from the AWS "Signature Calculations for the Authorization Header"
// and "Signature Calculation for Streaming Uploads" documentation.
var awsDocCreds = Credentials{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}

func awsDocAuth() authenticator {
	return authenticator{creds: awsDocCreds, now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
}

func TestSigV4GetObjectVector(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/test.txt", nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	a := awsDocAuth()
	if _, err := a.verify(r, parseQuery(r.URL.RawQuery)); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	r.Header.Set("Range", "bytes=0-10")
	if _, err := a.verify(r, parseQuery(r.URL.RawQuery)); err != errSignatureMismatch {
		t.Fatalf("tampered request: got %v, want SignatureDoesNotMatch", err)
	}
}

func TestSigV4PresignedVector(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404", nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	a := awsDocAuth()
	if _, err := a.verify(r, parseQuery(r.URL.RawQuery)); err != nil {
		t.Fatalf("valid presigned URL rejected: %v", err)
	}
	a.now = func() time.Time { return time.Date(2013, 5, 26, 0, 0, 0, 0, time.UTC) }
	if _, err := a.verify(r, parseQuery(r.URL.RawQuery)); err != errExpiredPresign {
		t.Fatalf("expired URL: got %v", err)
	}
}

const chunkedSeed = "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9"

func chunkedVectorRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, "/examplebucket/chunkObject.txt", strings.NewReader(body))
	r.Host = "s3.amazonaws.com"
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("Content-Length", "66824")
	r.Header.Set("X-Amz-Content-Sha256", streamingSigned)
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("X-Amz-Decoded-Content-Length", "66560")
	r.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,Signature="+chunkedSeed)
	return r
}

func chunkedVectorBody(firstSig string) string {
	return "10000;chunk-signature=" + firstSig + "\r\n" + strings.Repeat("a", 65536) + "\r\n" +
		"400;chunk-signature=0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497\r\n" + strings.Repeat("a", 1024) + "\r\n" +
		"0;chunk-signature=b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9\r\n\r\n"
}

func TestChunkedSignedVector(t *testing.T) {
	r := chunkedVectorRequest(chunkedVectorBody("ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648"))
	a := awsDocAuth()
	sig, apiError := a.verify(r, parseQuery(r.URL.RawQuery))
	if apiError != nil {
		t.Fatalf("seed signature rejected: %v", apiError)
	}
	data, err := io.ReadAll(newChunkedReader(r.Body, sig, true, false))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(data) != 66560 || strings.Trim(string(data), "a") != "" {
		t.Fatalf("decoded %d bytes, want 66560 'a'", len(data))
	}
}

func TestChunkedSignedRejectsTamperedChunk(t *testing.T) {
	r := chunkedVectorRequest(chunkedVectorBody(strings.Repeat("0", 64)))
	a := awsDocAuth()
	sig, apiError := a.verify(r, parseQuery(r.URL.RawQuery))
	if apiError != nil {
		t.Fatalf("seed signature rejected: %v", apiError)
	}
	cr := newChunkedReader(r.Body, sig, true, false)
	buf := make([]byte, 10)
	if _, err := cr.Read(buf); err != errChunkSignature {
		t.Fatalf("got %v, want chunk signature error before any data", err)
	}
}

func TestChunkedUnsignedTrailer(t *testing.T) {
	body := "5\r\nhello\r\n6\r\n world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n"
	cr := newChunkedReader(strings.NewReader(body), nil, false, true)
	data, err := io.ReadAll(cr)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("got %q", data)
	}
	if got := cr.Trailer.Get("x-amz-checksum-crc32"); got != "DUoRhQ==" {
		t.Fatalf("trailer %q", got)
	}
}

func TestChecksumCRC64NVME(t *testing.T) {
	h := checksumAlgorithms["CRC64NVME"]()
	h.Write([]byte("123456789"))
	// Check value of CRC-64/NVME from the CRC catalogue.
	if got, want := h.Sum(nil), []byte{0xae, 0x8b, 0x14, 0x86, 0x0a, 0x79, 0x98, 0x88}; string(got) != string(want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

// Vector from the AWS "Signing and Authenticating REST Requests" (SigV2) documentation.
func TestSigV2HeaderVector(t *testing.T) {
	a := authenticator{creds: awsDocCreds, now: func() time.Time { return time.Date(2007, 3, 27, 19, 36, 42, 0, time.UTC) }}
	r := httptest.NewRequest(http.MethodGet, "/awsexamplebucket1/photos/puppy.jpg", nil)
	r.Header.Set("Date", "Tue, 27 Mar 2007 19:36:42 +0000")
	r.Header.Set("Authorization", "AWS AKIAIOSFODNN7EXAMPLE:qgk2+6Sv9/oM7G3qLEjTH1a1l1g=")
	if _, err := a.verify(r, parseQuery("")); err != nil {
		t.Fatalf("valid v2 signature rejected: %v", err)
	}
}

func TestUnsupportedAuth(t *testing.T) {
	a := awsDocAuth()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, err := a.verify(r, parseQuery("")); err != errAccessDenied {
		t.Fatalf("anonymous: %v", err)
	}
	r.Header.Set("Authorization", "Bearer abc")
	if _, err := a.verify(r, parseQuery("")); err != errUnsupportedAuth {
		t.Fatalf("unknown scheme: %v", err)
	}
}

func TestPresignRoundTrip(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	link, err := Presign(awsDocCreds, "us-east-1", "http://127.0.0.1:9000", http.MethodGet, "videos", "kino/film 1+ü.mp4", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, link, nil)
	a := authenticator{creds: awsDocCreds, now: func() time.Time { return now.Add(30 * time.Minute) }}
	if _, apiError := a.verify(r, parseQuery(r.URL.RawQuery)); apiError != nil {
		t.Fatalf("own presigned URL rejected: %v (%s)", apiError, link)
	}
	if r.URL.Path != "/videos/kino/film 1+ü.mp4" {
		t.Fatalf("path decodes to %q", r.URL.Path)
	}
}

func TestV2ResourceForms(t *testing.T) {
	for res, want := range map[string]int{"/": 1, "/b": 2, "/b?acl": 2, "/b/": 1, "/b/k": 1} {
		if got := v2ResourceForms(res); len(got) != want {
			t.Errorf("v2ResourceForms(%q) = %v", res, got)
		}
	}
	if got := v2ResourceForms("/b?acl"); got[1] != "/b/?acl" {
		t.Errorf("bucket subresource form = %q", got[1])
	}
}
