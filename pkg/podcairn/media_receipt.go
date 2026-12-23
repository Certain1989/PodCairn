package podcairn

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// mediaReceipt is what the publisher's server said about an original when it
// was received. It is kept as evidence and decides nothing.
type mediaReceipt struct {
	at                             int64
	address                        string
	contentType, lastModified, tag string
	announced                      int64
}

func newMediaReceipt(resp *http.Response, requested string) *mediaReceipt {
	header := func(name string) string {
		v := strings.TrimSpace(resp.Header.Get(name))
		if len(v) > maxValidatorLen || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ""
		}
		return v
	}
	v := &mediaReceipt{at: time.Now().UnixMilli(), address: requested, contentType: header("Content-Type"), lastModified: header("Last-Modified"), tag: header("ETag"), announced: max(0, resp.ContentLength)}
	if resp.Request != nil && resp.Request.URL != nil {
		v.address = resp.Request.URL.String()
	}
	return v
}

func recordMediaReceipt(ctx context.Context, tx *sql.Tx, episode, hash string, v *mediaReceipt) error {
	if v == nil {
		return nil
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO media_receipts(episode_id,sha256,received_at,final_address,content_type,last_modified,etag,announced_size) VALUES(?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''),nullif(?,0))`, episode, hash, v.at, v.address, v.contentType, v.lastModified, v.tag, v.announced)
	return e
}
