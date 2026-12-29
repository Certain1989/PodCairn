package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// A streaming presentation proof is deliberately narrower than retention.
// A bounded overlap covers known sensitive values and the fixed policy tokens.
// URLs and percent escapes require whole-token analysis. Check decoded
// text, never just encoded bytes, with complete-token windows.
func largePlainTextPolicy(ctx context.Context, meta *PodcastMeta) (int, func([]byte) bool, error) {
	overlap := disclosureOverlap(meta)
	if overlap == 0 {
		return 0, nil, errMediaHeld
	}
	// UTF-16 and single-byte conversion emit at most three UTF-8 bytes per
	// input byte. This bound also covers the ordinary UTF-8 scan windows.
	window := overlap + 3*(64<<10) + 2*utf8.UTFMax
	p := passthroughMetadata{ctx: ctx, meta: meta}
	return overlap, func(data []byte) bool {
		s := string(data)
		return p.notesBounded(s, window)
	}, nil
}

// disclosureOverlap is how much of a text two neighbouring windows share, so
// that no private value is missed between them. Zero means that no text can be
// delivered. It grows in few steps, because a stored result holds only for the
// windows it was made with, see feedChecks.textFacts.
func disclosureOverlap(meta *PodcastMeta) int {
	n := metadataLongestSecret(meta)
	if meta.retentionOnly || !meta.metadataClassified || !meta.descriptiveMetadata || n > 64<<10 {
		return 0
	}
	overlap := 4 << 10
	for overlap < 16*n+64 {
		overlap *= 2
	}
	return overlap
}

func qualifyLargePlainText(ctx context.Context, f *intentFile, meta *PodcastMeta) error {
	overlap, check, e := largePlainTextPolicy(ctx, meta)
	if e != nil {
		return e
	}
	w := transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, tokenAware: true}
	if _, e = io.Copy(&w, backupContextReader{ctx, io.NewSectionReader(f.data(), 0, f.size)}); e != nil {
		return e
	}
	return w.finish()
}

// walkEncodedTranscript emits complete UTF-8 codepoints in bounded chunks.
// Keep only the proof overlap and send each fresh decoded byte once to a
// staged presentation. Do not turn a cancelled proof into negative evidence.
type transcriptWindowWriter struct {
	ctx        context.Context
	overlap    int
	check      func([]byte) bool
	dst        io.Writer
	tail       []byte
	pending    []byte
	tokenAware bool
}

// Split at ASCII whitespace (the URL grammar uses the same separators).
// A token that exceeds one working chunk cannot be qualified by a partial
// URL match; retain the original privately instead. Overlap starts at a
// complete token and covers encoded known secrets spanning multiple words.
func transcriptSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\r' || b == '\n' }
func (w *transcriptWindowWriter) Write(data []byte) (int, error) {
	if !w.tokenAware {
		return w.writeWindow(data)
	}
	const chunk = 64 << 10
	n := len(data)
	for len(data) > 0 {
		k := min(len(data), chunk-len(w.pending))
		w.pending = append(w.pending, data[:k]...)
		data = data[k:]
		if len(w.pending) == chunk {
			cut := len(w.pending)
			for cut > 0 && !transcriptSpace(w.pending[cut-1]) {
				cut--
			}
			if cut == 0 {
				return 0, errMediaHeld
			}
			if _, e := w.writeWindow(w.pending[:cut]); e != nil {
				return 0, e
			}
			w.pending = append(w.pending[:0], w.pending[cut:]...)
		}
	}
	return n, nil
}
func (w *transcriptWindowWriter) finish() error {
	if len(w.pending) > 0 {
		_, e := w.writeWindow(w.pending)
		w.pending = nil
		return e
	}
	return w.ctx.Err()
}
func (w *transcriptWindowWriter) writeWindow(data []byte) (int, error) {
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
	for start > 0 && start < len(window) && (!utf8.RuneStart(window[start]) || w.tokenAware && !transcriptSpace(window[start-1])) {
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
	w := transcriptWindowWriter{ctx: ctx, overlap: overlap, check: check, dst: dst, tokenAware: true}
	return withDecodedTranscript(ctx, v, func(input io.Reader) error {
		if _, e := io.Copy(&w, input); e != nil {
			return e
		}
		return w.finish()
	})
}

type companionFilePresentation struct {
	f                                    *intentFile
	hash, kind                           string
	meta                                 PodcastMeta
	stat                                 unix.Stat_t
	key                                  string
	encoding, representation             string
	skip                                 int
	podcast, id, episode, effective, typ string
}

// A bounded RSS selection page already captures the current qualified asset
// evidence under podcast exclusion. Direct resource/background requests
// still load the live catalogue before opening a file.
type companionFileEvidence struct {
	kind, representation, hash, episode, effective string
	size                                           int64
}

func (d *rssDelivery) openCompanionFilePresentation(ctx context.Context, r *archiveRoots, podcast, id string, classified *PodcastMeta) (v companionFilePresentation, e error) {
	var evidence companionFileEvidence
	var meta PodcastMeta
	e = r.catalogue.read(ctx, func(q *sql.Conn) error {
		if classified != nil {
			meta = *classified
		} else {
			var e error
			meta, e = catalogueMeta(ctx, q, podcast)
			if e != nil {
				return e
			}
			if e = r.catalogue.classify(ctx, q, podcast, &meta); e != nil {
				return e
			}
		}
		return q.QueryRowContext(ctx, `SELECT a.kind,`+companionRepresentationSQL("a")+`,a.sha256,f.size,coalesce(a.episode_id,''),coalesce(a.effective,'') FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.asset_id=? AND a.podcast_id=? AND a.state='retained' AND `+deliverableCompanionSQL("a")+` AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND `+rssRequestSQL+`))`, id, podcast).Scan(&evidence.kind, &evidence.representation, &evidence.hash, &evidence.size, &evidence.episode, &evidence.effective)
	})
	if e != nil {
		return v, e
	}
	return d.openCompanionFileEvidence(ctx, r, podcast, id, meta, evidence)
}

// openExtra opens the file of an extra for a feed or a request. If the file is
// missing, unsafe or of another size, the extra is given up for every feed. If
// it could not be looked at, the error is errInspectionUncertain.
func (d *rssDelivery) openExtra(dir *os.File, podcast, id, hash string, size int64) (*intentFile, error) {
	name := companionFilename(id)
	change, e := d.watchName(dir, name)
	if e != nil {
		return nil, errInspectionUncertain
	}
	f, e := inspectIntentFile(dir, name)
	if e == nil && f != nil {
		e = checkPrivate(f.file, false)
	}
	if e == nil && f != nil && f.size == size {
		f.change, f.podcast, f.object = change, podcast, id
		return f, nil
	}
	missing := f == nil
	f.close()
	if changed := d.settledName(change, podcast, id, nil); changed != nil {
		return nil, changed
	}
	switch {
	case foundUnsafe(e):
		d.mu.Lock()
		d.rejectLooks(podcast, id, change.found())
		d.mu.Unlock()
		return nil, errors.Join(errAcquisitionHeld, e)
	case e != nil:
		return nil, errInspectionUncertain
	}
	d.rejectFile(verificationClassCompanion, podcast, id, hash, size, change.found(), 1)
	if missing {
		return nil, errors.Join(errAcquisitionHeld, unix.ENOENT)
	}
	return nil, errRSSSizeMismatch
}

func (delivery *rssDelivery) openCompanionFileEvidence(ctx context.Context, r *archiveRoots, podcast, id string, meta PodcastMeta, evidence companionFileEvidence) (v companionFilePresentation, e error) {
	v = companionFilePresentation{podcast: podcast, id: id, meta: meta, hash: evidence.hash, episode: evidence.episode, effective: evidence.effective}
	kind, typ, size := evidence.kind, evidence.representation, evidence.size
	mt, _, e := mime.ParseMediaType(typ)
	v.typ, v.representation = mt, typ
	if kind != "artwork" && kind != "chapter-art" && kind != noteImageKind && kind != "chapters" && (kind != "transcript" || size > maxCompanionBytes && (e != nil || (mt != "text/plain" && mt != "application/json" && mt != "application/json+transcript" && !subtitleMIME(mt) && !htmlTranscriptMIME(mt)))) {
		return v, errMediaHeld
	}
	d, e := delivery.extraFolder(ctx, podcast, id)
	if e != nil {
		return v, e
	}
	defer d.Close()
	f, e := delivery.openExtra(d, podcast, id, evidence.hash, size)
	if e != nil {
		return v, e
	}
	if unix.Fstat(int(f.file.Fd()), &v.stat) != nil {
		defer f.close()
		return v, delivery.settled(f, errInspectionUncertain)
	}
	if size > maxLargeCompanionBytes {
		f.close()
		return v, errAcquisitionHeld
	}
	if kind == "transcript" {
		v.encoding, v.skip, e = largeTranscriptEncoding(f, typ)
		if e != nil || size <= int64(v.skip) {
			defer f.close()
			if errors.Is(e, errInspectionUncertain) {
				return v, delivery.settled(f, errInspectionUncertain)
			}
			// The file may be another one than what was archived.
			if e = delivery.settled(f, delivery.verify(ctx, f, evidence.hash)); e == nil {
				return v, errMediaHeld
			}
			if !errors.Is(e, errFileChanged) {
				delivery.rejectUnverified(verificationClassCompanion, podcast, id, evidence.hash, size, f.change.found(), e)
			}
			return v, e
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
	return v.f.size > maxCompanionBytes && (v.kind == "chapters" || (v.kind == "transcript" && (v.typ != "text/plain" || v.encoding != "utf-8" || v.skip != 0)))
}

// qualifyCompanionFile checks one companion file and returns or writes what an
// app receives. With io.Discard as dst only the result of the check is wanted.
func (d *rssDelivery) qualifyCompanionFile(ctx context.Context, v companionFilePresentation, dst io.Writer, base string) (_ []byte, _ string, fault error) {
	defer func() { fault = d.settled(v.f, v.f.verdict(fault)) }()
	defer contained("extra", errMediaHeld, &fault)
	checking("extra")
	if e := d.settled(v.f, d.verify(ctx, v.f, v.hash)); errors.Is(e, errFileChanged) {
		return nil, "", e
	} else if e != nil {
		d.rejectUnverified(verificationClassCompanion, v.podcast, v.id, v.hash, v.f.size, v.f.change.found(), e)
		return nil, "", e
	}
	var data []byte
	mime := "text/plain; charset=utf-8"
	var e error
	if pictureKind(v.kind) {
		mime = "image/jpeg"
		if dst == io.Discard {
			e = servablePicture(ctx, v.f, v.hash)
		} else {
			data, e = largeArtwork(ctx, v.f, true)
		}
	} else if v.f.size <= maxCompanionBytes {
		var original []byte
		original, e = io.ReadAll(backupContextReader{ctx, io.NewSectionReader(v.f.data(), 0, v.f.size)})
		if e == nil {
			if int64(len(original)) != v.f.size {
				return nil, "", errFileChanged
			}
			if catalogueDigest(original) != v.hash {
				return nil, "", d.otherBytes(v)
			}
			ctx, closeMetadata := withMetadataScope(ctx)
			defer closeMetadata()
			data, mime, e = projectSmallCompanion(ctx, d, v.podcast, v.id, base, false, companionAsset{kind: v.kind, mime: v.representation, episode: v.episode, effective: v.effective, body: original}, v.meta)
		}
	} else if v.kind == "chapters" || v.typ == "application/json" || v.typ == "application/json+transcript" {
		if v.kind == "chapters" {
			mime = "application/json+chapters"
		} else {
			mime = "application/json"
		}
		e = d.projectLargeJSON(ctx, v, dst, base)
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
	if unix.Fstat(int(v.f.file.Fd()), &now) != nil {
		return nil, "", errInspectionUncertain
	}
	if !statStable(v.stat, now) || !d.currentChange(v.f) {
		return nil, "", errFileChanged
	}
	return data, mime, nil
}

// otherBytes is for an extra whose bytes are not those that its evidence stands
// for. If nothing says that the file changed meanwhile, it is damaged.
func (d *rssDelivery) otherBytes(v companionFilePresentation) error {
	if e := v.f.verdict(nil); e != nil {
		return e
	}
	if e := d.settled(v.f, nil); e != nil {
		return e
	}
	d.mu.Lock()
	d.verified.remove(rssDigestKey{v.f.id, v.hash})
	d.mu.Unlock()
	d.rejectUnverified(verificationClassCompanion, v.podcast, v.id, v.hash, v.f.size, v.f.change.found(), errRSSDigestMismatch)
	return errRSSDigestMismatch
}

func companionFileFlag(alias string) string {

	return "coalesce(" + alias + ".storage_kind='file',0)"
}

// Stream the typed consumer representation to private staging (or discard
// during feed proof). Keep unknown fields only in the immutable original;
// do not accumulate a document-sized slice or advertise a partial projection.
func (d *rssDelivery) projectLargeJSON(ctx context.Context, v companionFilePresentation, dst io.Writer, base string) error {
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
			ch, extensions, e := decodeProjectedChapter(&p, raw, previous)
			if e != nil {
				return e
			}
			previous = ch.Start
			if e := d.projectChapter(ctx, &p, v.podcast, v.episode, v.id, v.effective, base, &ch); e != nil {
				return e
			}
			projected, e := encodeChapterProjection(&p, ch, extensions)
			if e != nil {
				return e
			}
			return enc.Encode(projected)
		}
		var seg transcriptSegment
		if json.Unmarshal(raw, &seg) != nil || !validTranscriptSegment(&p, seg, previous) {
			return errMediaHeld
		}
		previous = *seg.Start
		return enc.Encode(seg)
	}
	extensions := map[string]json.RawMessage{}
	member := func(name string, raw json.RawMessage) error {
		if !strings.EqualFold(name, "version") {
			if v.kind == "chapters" {
				if value := qualifiedChapterExtension(&p, name, raw, true); value != nil {
					extensions[name] = value
				}
			}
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
	keys := make([]string, 0, len(extensions))
	for k := range extensions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		name, e := json.Marshal(k)
		if e != nil {
			return e
		}
		if _, e = io.WriteString(out, ","+string(name)+":"); e != nil {
			return e
		}
		if e = enc.Encode(extensions[k]); e != nil {
			return e
		}
	}
	_, e = io.WriteString(out, "}")
	return e
}
