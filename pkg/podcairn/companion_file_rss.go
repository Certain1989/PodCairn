package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// A streaming presentation proof is deliberately narrower than retention.
// A bounded overlap covers known sensitive values and the fixed policy tokens.
// URLs and percent escapes require whole-token analysis and remain private on
// this large plain-text path. Check decoded text, never just encoded bytes.
func largePlainTextPolicy(ctx context.Context, meta *PodcastMeta) (int, func([]byte) bool, error) {
	if meta.retentionOnly || !meta.metadataClassified || !meta.descriptiveMetadata {
		return 0, nil, errMediaHeld
	}
	overlap := 64
	for _, s := range meta.privateMetadata {
		if len(s) > 64<<10 {
			return 0, nil, errMediaHeld
		}
		overlap = max(overlap, 4*len(s)+64)
	}
	// UTF-16 and single-byte conversion emit at most three UTF-8 bytes per
	// input byte. This bound also covers the ordinary UTF-8 scan windows.
	window := overlap + 3*(64<<10) + 2*utf8.UTFMax
	p := passthroughMetadata{ctx: ctx, meta: meta}
	return overlap, func(data []byte) bool {
		s := string(data)
		return !strings.Contains(s, "%") && !strings.Contains(s, "://") && p.notesBounded(s, window)
	}, nil
}

func qualifyLargePlainText(ctx context.Context, f *intentFile, meta *PodcastMeta) error {
	overlap, check, e := largePlainTextPolicy(ctx, meta)
	if e != nil {
		return e
	}
	return scanCompanionText(ctx, f, overlap, check)
}

// walkEncodedTranscript emits complete UTF-8 codepoints in bounded chunks.
// Keep only the proof overlap and send each fresh decoded byte once to a
// staged presentation. Do not turn a cancelled proof into negative evidence.
type transcriptWindowWriter struct {
	ctx     context.Context
	overlap int
	check   func([]byte) bool
	dst     io.Writer
	tail    []byte
}

func (w *transcriptWindowWriter) Write(data []byte) (int, error) {
	n := len(data)
	window := append(w.tail, data...)
	allowed := w.check(window)
	if e := w.ctx.Err(); e != nil {
		return 0, e
	}
	if !allowed {
		return 0, errMediaHeld
	}
	if w.dst != nil {
		written, e := w.dst.Write(data)
		if e != nil {
			return written, e
		}
		if written != n {
			return written, io.ErrShortWrite
		}
	}
	start := max(0, len(window)-w.overlap)
	for start > 0 && start < len(window) && !utf8.RuneStart(window[start]) {
		start--
	}
	w.tail = append(window[:0], window[start:]...)
	return n, nil
}

func qualifyLargeEncodedPlainText(ctx context.Context, v companionFilePresentation, dst io.Writer) error {
	overlap, check, e := largePlainTextPolicy(ctx, &v.meta)
	if e != nil {
		return e
	}
	input := io.NewSectionReader(v.f.file, int64(v.skip), v.f.size-int64(v.skip))
	if v.encoding == "utf-8" {
		return scanCompanionReader(ctx, input, overlap, check, dst)
	}
	return walkEncodedTranscript(ctx, input, v.encoding, &transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, dst: dst})
}

type companionFilePresentation struct {
	f                                    *intentFile
	hash, kind                           string
	meta                                 PodcastMeta
	stat                                 unix.Stat_t
	key                                  string
	encoding                             string
	skip                                 int
	podcast, id, episode, effective, typ string
}

func openCompanionFilePresentation(ctx context.Context, r *archiveRoots, podcast, id string, classified *PodcastMeta) (v companionFilePresentation, e error) {
	var kind, typ string
	var size int64
	v.podcast, v.id = podcast, id
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		if classified != nil {
			v.meta = *classified
		} else {
			var e error
			v.meta, e = catalogueMeta(ctx, q, podcast)
			if e != nil {
				return e
			}
			if e = classifyCatalogue(ctx, q, podcast, &v.meta); e != nil {
				return e
			}
		}
		return q.QueryRowContext(ctx, `SELECT a.kind,`+companionRepresentationSQL(r.catalogue.version, "a")+`,a.sha256,f.size,coalesce(a.episode_id,''),coalesce(a.effective,'') FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.asset_id=? AND a.podcast_id=? AND a.state='retained' AND `+companionIntegritySQL(r.catalogue.version, "a")+` AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND `+rssEpisodeSQL+`))`, id, podcast).Scan(&kind, &typ, &v.hash, &size, &v.episode, &v.effective)
	})
	if e != nil {
		return v, e
	}
	mt, _, e := mime.ParseMediaType(typ)
	v.typ = mt
	if kind != "artwork" && kind != "chapter-art" && kind != "chapters" && (e != nil || kind != "transcript" || (mt != "text/plain" && mt != "application/json" && mt != "application/json+transcript" && !subtitleMIME(mt) && !htmlTranscriptMIME(mt))) {
		return v, errMediaHeld
	}
	d, e := protectedDirectory(ctx, r, podcast, false)
	if e != nil {
		return v, errAcquisitionHeld
	}
	defer d.Close()
	f, e := inspectIntentFile(d, companionFilename(id))
	if e != nil || f == nil || f.links != 1 || f.mode != 0640 || f.size != size || size > maxLargeCompanionBytes {
		f.close()
		return v, errAcquisitionHeld
	}
	if unix.Fstat(int(f.file.Fd()), &v.stat) != nil {
		f.close()
		return v, errInspectionUncertain
	}
	if kind == "transcript" {
		v.encoding, v.skip, e = largeTranscriptEncoding(f, typ)
		if e != nil || size <= int64(v.skip) {
			f.close()
			return v, errMediaHeld
		}
	}
	v.f = f
	v.kind = kind
	// Atime may change on a read, not identity or content. Bind cached
	// disclosure evidence to every field used by statStable plus the mount.
	v.key = fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d:%d:%d:%d:%d:%d", f.id.mount, v.stat.Dev, v.stat.Ino, v.stat.Mode, v.stat.Nlink, v.stat.Uid, v.stat.Gid, v.stat.Size, v.stat.Mtim.Sec, v.stat.Mtim.Nsec, v.stat.Ctim.Sec, v.stat.Ctim.Nsec)
	return v, nil
}
func (v companionFilePresentation) transformed() bool {
	return v.kind == "chapters" || (v.kind == "transcript" && (v.typ != "text/plain" || v.encoding != "utf-8" || v.skip != 0))
}

func (d *rssDelivery) qualifyCompanionFile(ctx context.Context, v companionFilePresentation, dst io.Writer) ([]byte, string, error) {
	if e := d.verify(ctx, v.f, v.hash); e != nil {
		return nil, "", e
	}
	var data []byte
	mime := "text/plain; charset=utf-8"
	var e error
	if v.kind == "artwork" || v.kind == "chapter-art" {
		data, e = largeArtwork(ctx, v.f, true)
		mime = "image/jpeg"
	} else if v.kind == "chapters" || v.typ == "application/json" || v.typ == "application/json+transcript" {
		if v.kind == "chapters" {
			mime = "application/json+chapters"
		} else {
			mime = "application/json"
		}
		e = d.projectLargeJSON(ctx, v, dst)
	} else if subtitleMIME(v.typ) {
		mime = "application/x-subrip"
		if v.typ == "text/vtt" {
			mime = "text/vtt"
		}
		e = projectLargeSubtitle(ctx, v, dst)
	} else if htmlTranscriptMIME(v.typ) {
		e = projectLargeHTML(ctx, v, dst)
	} else if v.transformed() {
		e = qualifyLargeEncodedPlainText(ctx, v, dst)
	} else {
		e = qualifyLargePlainText(ctx, v.f, &v.meta)
	}
	if e != nil {
		return nil, "", e
	}
	var now unix.Stat_t
	if unix.Fstat(int(v.f.file.Fd()), &now) != nil || !statStable(v.stat, now) {
		return nil, "", errAcquisitionHeld
	}
	return data, mime, nil
}
func companionFileFlag(version int, alias string) string {
	if version < 8 {
		return "0"
	}
	return "EXISTS(SELECT 1 FROM companion_files cf WHERE cf.asset_id=" + alias + ".asset_id)"
}

// Stream the typed consumer representation to private staging (or discard
// during feed proof). Keep unknown fields only in the immutable original;
// do not accumulate a document-sized slice or advertise a partial projection.
func (d *rssDelivery) projectLargeJSON(ctx context.Context, v companionFilePresentation, dst io.Writer) error {
	if v.meta.retentionOnly || !v.meta.metadataClassified || !v.meta.descriptiveMetadata {
		return errMediaHeld
	}
	if dst == nil {
		dst = io.Discard
	}
	out := &limitWriter{w: dst, remaining: maxCompanionProjectionBytes}
	p := passthroughMetadata{ctx: ctx, meta: &v.meta}
	array, capEntries := "segments", 50000
	if v.kind == "chapters" {
		array, capEntries = "chapters", 10000
	}
	if _, e := io.WriteString(out, `{"`+array+`":[`); e != nil {
		return e
	}
	enc := json.NewEncoder(out)
	version, seenVersion := "", false
	previous, count := -1.0, 0
	record := func(raw json.RawMessage) error {
		if count > 0 {
			if _, e := io.WriteString(out, ","); e != nil {
				return e
			}
		}
		count++
		if v.kind == "chapters" {
			var ch podcastChapter
			if json.Unmarshal(raw, &ch) != nil || !validChapterRecord(raw, ch, previous) {
				return errMediaHeld
			}
			previous = ch.Start
			if e := projectChapter(ctx, d.roots, &p, v.podcast, v.episode, v.id, v.effective, d.origin+"/archive/"+v.podcast, &ch); e != nil {
				return e
			}
			return enc.Encode(ch)
		}
		var seg transcriptSegment
		if json.Unmarshal(raw, &seg) != nil || !validTranscriptSegment(&p, seg, previous) {
			return errMediaHeld
		}
		previous = *seg.Start
		return enc.Encode(seg)
	}
	member := func(name string, raw json.RawMessage) error {
		if !strings.EqualFold(name, "version") {
			return nil
		}
		if seenVersion || json.Unmarshal(raw, &version) != nil || !p.notes(version) {
			return errMediaHeld
		}
		seenVersion = true
		return nil
	}
	var e error
	if v.encoding != "" && v.encoding != "utf-8" {
		e = withDecodedTranscript(ctx, v, func(input io.Reader) error {
			return walkLargeCompanionJSONReader(ctx, input, array, capEntries, record, member)
		})
	} else {
		e = walkLargeCompanionJSON(ctx, v.f, int64(v.skip), array, capEntries, record, member)
	}
	if e != nil {
		if errors.Is(e, errBodyLimit) {
			return errMediaHeld
		}
		return e
	}
	if v.kind != "chapters" && version != "1.0.0" {
		return errMediaHeld
	}
	if _, e = io.WriteString(out, `],"version":`); e != nil {
		return e
	}
	if e = enc.Encode(version); e != nil {
		return e
	}
	_, e = io.WriteString(out, "}")
	return e
}
