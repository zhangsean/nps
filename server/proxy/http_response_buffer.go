package proxy

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strings"
)

const defaultHTTPResponseBufferMemoryLimit = 8 << 20

// httpResponseBuffer holds a complete upstream response body before anything is
// written to the downstream client. Small responses stay in memory; larger
// responses spill to a temporary file so concurrent large JSON/file responses
// cannot exhaust process memory.
type httpResponseBuffer struct {
	limit int64
	size  int64
	mem   bytes.Buffer
	file  *os.File
}

func newHTTPResponseBuffer() *httpResponseBuffer {
	return &httpResponseBuffer{limit: defaultHTTPResponseBufferMemoryLimit}
}

func (b *httpResponseBuffer) Write(p []byte) (int, error) {
	if b.file == nil && b.limit > 0 && b.size+int64(len(p)) > b.limit {
		file, err := os.CreateTemp("", "nps-upstream-response-*")
		if err != nil {
			return 0, err
		}
		if b.mem.Len() > 0 {
			if _, err := file.Write(b.mem.Bytes()); err != nil {
				name := file.Name()
				_ = file.Close()
				_ = os.Remove(name)
				return 0, err
			}
			b.mem.Reset()
		}
		b.file = file
	}
	if b.file != nil {
		n, err := b.file.Write(p)
		b.size += int64(n)
		return n, err
	}
	n, err := b.mem.Write(p)
	b.size += int64(n)
	return n, err
}

func (b *httpResponseBuffer) Reader() (io.ReadCloser, error) {
	if b == nil || b.size == 0 {
		return http.NoBody, nil
	}
	if b.file != nil {
		if _, err := b.file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		return io.NopCloser(b.file), nil
	}
	return io.NopCloser(bytes.NewReader(b.mem.Bytes())), nil
}

func (b *httpResponseBuffer) Close() error {
	if b == nil || b.file == nil {
		return nil
	}
	name := b.file.Name()
	err := b.file.Close()
	b.file = nil
	if removeErr := os.Remove(name); err == nil {
		err = removeErr
	}
	return err
}

// shouldBufferHTTPResponse reports whether the upstream response must be read
// completely before being forwarded. Event streams and protocol upgrades are
// kept streaming so long-lived connections are not delayed.
func shouldBufferHTTPResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return false
	}
	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	return !strings.HasPrefix(contentType, "text/event-stream")
}

// bufferHTTPResponseBody reads the full upstream response body into a buffer.
// The original body is always closed so the upstream connection can either be
// reused or discarded cleanly.
func bufferHTTPResponseBody(resp *http.Response) (*httpResponseBuffer, error) {
	buf := newHTTPResponseBuffer()
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return buf, nil
	}
	body := resp.Body
	_, readErr := io.Copy(buf, body)
	closeErr := body.Close()
	if readErr != nil {
		_ = buf.Close()
		return nil, readErr
	}
	if closeErr != nil {
		_ = buf.Close()
		return nil, closeErr
	}
	return buf, nil
}
