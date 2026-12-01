package podcairn

import (
	"context"
	"database/sql"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// A streaming presentation proof is deliberately narrower than retention.
// Ordinary plain text can be delivered unchanged without materializing the
// original. Encoded forms and URLs need a representation-aware proof; keep
// those large originals private rather than qualifying truncated tokens.
func qualifyLargePlainText(ctx context.Context, f *intentFile, meta *PodcastMeta) error {
	if meta.retentionOnly || !meta.metadataClassified || !meta.descriptiveMetadata {
		return errMediaHeld
	}
	overlap := 64
	for _, s := range meta.privateMetadata {
		if len(s) > 64<<10 {
			return errMediaHeld
		}
		overlap = max(overlap, 4*len(s)+64)
	}
	window := overlap + 64<<10 + 2*utf8.UTFMax
	p := passthroughMetadata{ctx: ctx, meta: meta}
	return scanCompanionText(ctx, f, overlap, func(data []byte) bool {
		s := string(data)
		return !strings.Contains(s, "%") && !strings.Contains(s, "://") && p.notesBounded(s, window)
	})
}

type companionFilePresentation struct {
	f          *intentFile
	hash, kind string
	meta       PodcastMeta
	stat       unix.Stat_t
	key        string
}

func openCompanionFilePresentation(ctx context.Context, r *archiveRoots, podcast, id string, classified *PodcastMeta) (v companionFilePresentation, e error) {
	var kind, typ string
	var size int64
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
		return q.QueryRowContext(ctx, `SELECT a.kind,a.mime,a.sha256,f.size FROM companion_files f JOIN companion_assets a ON a.asset_id=f.asset_id WHERE a.asset_id=? AND a.podcast_id=? AND a.state='retained' AND `+companionIntegritySQL(r.catalogue.version, "a")+` AND (a.episode_id IS NULL OR EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.episode_id=e.episode_id AND n.reason='owned' WHERE e.episode_id=a.episode_id AND e.podcast_id=a.podcast_id AND `+rssEpisodeSQL+`))`, id, podcast).Scan(&kind, &typ, &v.hash, &size)
	})
	if e != nil {
		return v, e
	}
	mt, _, e := mime.ParseMediaType(typ)
	if (kind != "artwork" && kind != "chapter-art") && (e != nil || kind != "transcript" || mt != "text/plain") {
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
	// Only exact unencoded UTF-8 bytes are eligible for direct range delivery.
	// Other valid encodings remain retained, not relabelled as UTF-8.
	if kind == "transcript" {
		encoding, skip, e := largeTranscriptEncoding(f, typ)
		if e != nil || encoding != "utf-8" || skip != 0 {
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
func (d *rssDelivery) qualifyCompanionFile(ctx context.Context, v companionFilePresentation) ([]byte, string, error) {
	if e := d.verify(ctx, v.f, v.hash); e != nil {
		return nil, "", e
	}
	var data []byte
	mime := "text/plain; charset=utf-8"
	var e error
	if v.kind == "artwork" || v.kind == "chapter-art" {
		data, e = largeArtwork(ctx, v.f, true)
		mime = "image/jpeg"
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
