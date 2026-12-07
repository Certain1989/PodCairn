package podcairn

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

// A feed has either no coding or one explicit identity/gzip token. Never
// accept a stack or inspect only the first header field. A transport that has
// already decoded a body may have discarded contradictory declarations;
// callers keep transparent decompression disabled to retain that evidence.
func readFeedBody(resp *http.Response, limit int) ([]byte, error) {
	values := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(values) > 1 {
		return nil, errBodyRead
	}
	// Keep wire and decoded limits independent, even when the response
	// came from a test transport. Reading one extra byte detects overflow.
	wire := &io.LimitedReader{R: resp.Body, N: int64(limit) + 1 + (64 << 10)}
	var body io.Reader = wire
	if len(values) == 1 {
		coding := strings.Trim(values[0], " \t")
		if len(coding) > len("identity") || coding == "" {
			return nil, errBodyRead
		}
		for i := range len(coding) {
			c := coding[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				return nil, errBodyRead
			}
		}
		switch strings.ToLower(coding) {
		case "identity":
		case "gzip":
			gz, e := gzip.NewReader(wire)
			if e != nil {
				return nil, errBodyRead
			}
			defer gz.Close()
			body = gz
		default:
			return nil, errBodyRead
		}
	}
	// Reading to EOF on an admitted gzip response also validates its trailer
	// and checksum. The decoded byte cap is independent of the wire cap.
	data, e := readBounded(body, int64(limit))
	if e != nil {
		return nil, e
	}
	if wire.N == 0 {
		return nil, errBodyLimit
	}
	if resp.Body.Close() != nil {
		return nil, errBodyRead
	}
	return data, nil
}
