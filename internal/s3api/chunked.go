package s3api

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// maxChunkSize bounds how much of one aws-chunked chunk is buffered before its
// signature can be checked. SDKs send 64 KiB to 8 MiB chunks.
const maxChunkSize = 16 << 20

var errChunkSignature = errors.New("chunk signature mismatch")
var errChunkFormat = errors.New("malformed aws-chunked body")

// chunkedReader decodes an aws-chunked request body. With a signed request it
// verifies every chunk signature before handing the chunk's bytes on, so
// nothing unverified reaches storage.
type chunkedReader struct {
	r        *bufio.Reader
	sig      *signedRequest // nil for unsigned streaming
	prevSig  string
	trailers bool
	buf      []byte
	pos      int
	done     bool
	err      error
	Trailer  http.Header
}

func newChunkedReader(body io.Reader, sig *signedRequest, signed, trailers bool) *chunkedReader {
	c := &chunkedReader{r: bufio.NewReaderSize(body, 64<<10), trailers: trailers, Trailer: http.Header{}}
	if signed {
		c.sig = sig
		c.prevSig = sig.signature
	}
	return c
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for c.pos >= len(c.buf) {
		if c.err != nil {
			return 0, c.err
		}
		if c.done {
			return 0, io.EOF
		}
		if c.err = c.nextChunk(); c.err != nil {
			c.buf, c.pos = c.buf[:0], 0 // never hand out bytes of a chunk that failed verification
		}
	}
	n := copy(p, c.buf[c.pos:])
	c.pos += n
	return n, nil
}

func (c *chunkedReader) nextChunk() error {
	line, err := c.readLine()
	if err != nil {
		return err
	}
	sizeHex, ext, _ := strings.Cut(line, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
	if err != nil || size < 0 || size > maxChunkSize {
		return errChunkFormat
	}
	chunkSig := ""
	if c.sig != nil {
		v, ok := strings.CutPrefix(strings.TrimSpace(ext), "chunk-signature=")
		if !ok {
			return errChunkFormat
		}
		chunkSig = v
	}
	if cap(c.buf) < int(size) {
		c.buf = make([]byte, size)
	}
	c.buf, c.pos = c.buf[:size], 0
	if _, err := io.ReadFull(c.r, c.buf); err != nil {
		return io.ErrUnexpectedEOF
	}
	if c.sig != nil {
		sum := sha256.Sum256(c.buf)
		toSign := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.sig.amzDate + "\n" + c.sig.scope + "\n" + c.prevSig + "\n" + emptySHA256 + "\n" + hex.EncodeToString(sum[:])
		want := signature(c.sig.signingKey, toSign)
		if !hmac.Equal([]byte(want), []byte(chunkSig)) {
			return errChunkSignature
		}
		c.prevSig = want
	}
	if size > 0 {
		if line, err := c.readLine(); err != nil || line != "" {
			return errChunkFormat
		}
		return nil
	}
	c.done = true
	return c.readTrailers()
}

func (c *chunkedReader) readTrailers() error {
	var canonical strings.Builder
	trailerSig := ""
	for {
		line, err := c.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) && !c.trailers {
				return nil // the final CRLF is optional without trailers
			}
			return err
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return errChunkFormat
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == "x-amz-trailer-signature" {
			trailerSig = value
			continue
		}
		c.Trailer.Add(name, value)
		canonical.WriteString(name + ":" + value + "\n")
	}
	if c.sig != nil && c.trailers {
		sum := sha256.Sum256([]byte(canonical.String()))
		toSign := "AWS4-HMAC-SHA256-TRAILER\n" + c.sig.amzDate + "\n" + c.sig.scope + "\n" + c.prevSig + "\n" + hex.EncodeToString(sum[:])
		if !hmac.Equal([]byte(signature(c.sig.signingKey, toSign)), []byte(trailerSig)) {
			return errChunkSignature
		}
	}
	return nil
}

func (c *chunkedReader) readLine() (string, error) {
	// ReadSlice is bounded by the buffer size, so a missing newline cannot grow memory.
	line, err := c.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return "", errChunkFormat
	case errors.Is(err, io.EOF) && len(line) == 0:
		return "", io.EOF
	case err != nil:
		return "", io.ErrUnexpectedEOF
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}
