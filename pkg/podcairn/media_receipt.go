package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// mediaReceipt is what the publisher's server said about an original when it
// was received. It is kept as evidence. Only completeness decides something:
// whether the file may leave private storage (see promotionQualified).
type mediaReceipt struct {
	at                             int64
	address                        string
	contentType, lastModified, tag string
	announced                      int64
	completeness                   transferProof
}

// transferProof says what shows that a response was received to its end. A
// connection that is simply closed can end anywhere, and audio frames don't
// tell: a recording that breaks off between two of them looks intact.
type transferProof string

const (
	transferFramed   transferProof = "framed"    // the transfer states its own end
	transferFeedSize transferProof = "feed-size" // only the feed's size agrees
	transferUnproven transferProof = "unproven"
)

func framedTransfer(resp *http.Response) bool {
	return resp.ContentLength >= 0 || resp.ProtoMajor >= 2 || slices.Contains(resp.TransferEncoding, "chunked")
}

func proveTransfer(resp *http.Response, received, stated int64) transferProof {
	switch {
	case framedTransfer(resp):
		return transferFramed
	case stated > 0 && stated == received:
		return transferFeedSize
	default:
		return transferUnproven
	}
}

// storedTransfer returns the proof and the declared type of an original. Both
// are empty without a receipt.
func storedTransfer(ctx context.Context, q catalogueQuery, episode, hash string) (proof transferProof, declared []string, e error) {
	var typ sql.NullString
	e = q.QueryRowContext(ctx, `SELECT completeness,content_type FROM media_receipts WHERE episode_id=? AND sha256=?`, episode, hash).Scan(&proof, &typ)
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil, nil
	}
	if typ.Valid {
		declared = []string{typ.String}
	}
	return proof, declared, e
}

func newMediaReceipt(resp *http.Response, requested string, proof transferProof) *mediaReceipt {
	header := func(name string) string {
		v := strings.TrimSpace(resp.Header.Get(name))
		if len(v) > maxValidatorLen || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ""
		}
		return v
	}
	v := &mediaReceipt{at: time.Now().UnixMilli(), address: requested, contentType: header("Content-Type"), lastModified: header("Last-Modified"), tag: header("ETag"), announced: max(0, resp.ContentLength), completeness: proof}
	if resp.Request != nil && resp.Request.URL != nil {
		v.address = resp.Request.URL.String()
	}
	return v
}

func recordMediaReceipt(ctx context.Context, tx *sql.Tx, episode, hash string, v *mediaReceipt) error {
	if v == nil {
		return nil
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO media_receipts(episode_id,sha256,received_at,final_address,content_type,last_modified,etag,announced_size,completeness) VALUES(?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''),nullif(?,0),?)`, episode, hash, v.at, v.address, v.contentType, v.lastModified, v.tag, v.announced, string(v.completeness))
	return e
}

// forgetOtherReceipts leaves only the receipt of the archived file. A second one
// exists while the owner decides about a replacement.
func forgetOtherReceipts(ctx context.Context, tx *sql.Tx, episode string) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM media_receipts WHERE episode_id=?1 AND sha256 IS NOT (SELECT final_sha256 FROM episodes WHERE episode_id=?1)`, episode)
	return e
}

// shownReceipt reduces what the server said to a media type and a date. The
// complete values are the publisher's text and stay in the catalogue.
func shownReceipt(contentType, lastModified string) (kind string, modified time.Time) {
	if v, _, e := mime.ParseMediaType(contentType); e == nil {
		kind = v
	}
	if v, e := http.ParseTime(lastModified); e == nil {
		modified = v
	}
	return kind, modified
}
