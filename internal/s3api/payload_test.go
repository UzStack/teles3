package s3api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompleteBodyIgnoresObjectChecksum(t *testing.T) {
	body := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"e"</ETag></Part></CompleteMultipartUpload>`
	newRequest := func() *request {
		r := httptest.NewRequest(http.MethodPost, "/b/k?uploadId=x", strings.NewReader(body))
		// The checksum of a 50 GiB object, as mc pipe sends it.
		r.Header.Set("X-Amz-Checksum-Crc32c", "AAAAAA==")
		r.Header.Set("X-Amz-Checksum-Type", "FULL_OBJECT")
		return &request{r: r, sig: &signedRequest{payloadHash: unsignedPayload}}
	}
	if _, apiError := readBody(newRequest(), 1<<20); apiError == nil || apiError.Code != "BadDigest" {
		t.Fatalf("a body checksum must still be verified: %v", apiError)
	}
	got, apiError := readBodyChecksum(newRequest(), 1<<20, false)
	if apiError != nil || string(got) != body {
		t.Fatalf("complete body: %q %v", got, apiError)
	}
}
