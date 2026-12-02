package podcairn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Keep the v1 backup representation. Only an individual entry or a bounded
// header field is decoded at once; the entries array has no lifetime cap.
type manifestDecoder struct {
	d     *json.Decoder
	limit *io.LimitedReader
}

func (r manifestDecoder) token() (json.Token, error) {
	r.limit.N = maxInventoryRecord
	return r.d.Token()
}
func (r manifestDecoder) field(v any) error {
	r.limit.N = maxInventoryRecord
	var raw json.RawMessage
	if e := r.d.Decode(&raw); e != nil || len(raw) > maxInventoryRecord {
		return errCatalogue
	}
	if len(raw) > 0 && raw[0] == '{' && preflightLegacyJSON(raw, false) != nil {
		return errCatalogue
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return errCatalogue
	}
	return nil
}
func (r manifestDecoder) object(fn func(string) error) error {
	t, e := r.token()
	if e != nil || t != json.Delim('{') {
		return errCatalogue
	}
	seen := map[string]bool{}
	for {
		r.limit.N = maxInventoryRecord
		if !r.d.More() {
			break
		}
		t, e = r.token()
		key, ok := t.(string)
		if e != nil || !ok || len(key) > 64 || len(seen) >= 16 || seen[strings.ToLower(key)] {
			return errCatalogue
		}
		seen[strings.ToLower(key)] = true
		if e = fn(key); e != nil {
			return e
		}
	}
	t, e = r.token()
	if e != nil || t != json.Delim('}') {
		return errCatalogue
	}
	return nil
}
func readManifestTree(ctx context.Context, r manifestDecoder) (out treeInventory, result error) {
	db, e := newInventoryIndex(ctx)
	if e != nil {
		return out, e
	}
	out.index = db
	defer func() {
		if result != nil {
			out.close()
		}
	}()
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		return out, e
	}
	defer tx.Rollback()
	entries := false
	e = r.object(func(k string) error {
		switch k {
		case "mount":
			return r.field(&out.Mount)
		case "root":
			return r.field(&out.Root)
		case "entries":
			entries = true
			t, e := r.token()
			if e != nil {
				return e
			}
			if t == nil {
				return nil
			}
			if t != json.Delim('[') {
				return errCatalogue
			}
			for {
				r.limit.N = maxInventoryRecord
				if !r.d.More() {
					break
				}
				if e = ctx.Err(); e != nil {
					return e
				}
				var v inventoryEntry
				if e = r.field(&v); e != nil {
					return e
				}
				if e = insertInventory(ctx, tx, v); e != nil {
					return e
				}
			}
			t, e = r.token()
			if e != nil || t != json.Delim(']') {
				return errCatalogue
			}
			return nil
		default:
			return errCatalogue
		}
	})
	if e != nil || !entries || out.Mount == 0 || out.Root.Path != "." || out.Root.Kind != "dir" {
		return out, errCatalogue
	}
	if e = tx.Commit(); e != nil {
		return out, e
	}
	return out, nil
}
func (m backupManifest) close() {
	for _, v := range m.Trees {
		v.close()
	}
}
func readBackupManifest(ctx context.Context, d *os.File) (m backupManifest, digest string, result error) {
	f, e := openRegularAt(d, backupManifestName, unix.O_RDONLY, 0)
	if e != nil {
		return m, "", e
	}
	defer f.Close()
	if !privateRegular(f) {
		return m, "", errUnsafePath
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(f.Fd()), &before) != nil {
		return m, "", errCatalogue
	}
	h := sha256.New()
	lim := &io.LimitedReader{R: io.TeeReader(backupContextReader{ctx, f}, h), N: maxInventoryRecord}
	r := manifestDecoder{json.NewDecoder(lim), lim}
	m.Trees = map[string]treeInventory{}
	defer func() {
		if result != nil {
			m.close()
		}
	}()
	e = r.object(func(k string) error {
		switch k {
		case "version":
			return r.field(&m.Version)
		case "kind":
			return r.field(&m.Kind)
		case "archive_id":
			return r.field(&m.ArchiveID)
		case "logical_sha256":
			return r.field(&m.LogicalSHA256)
		case "config_root":
			return r.field(&m.ConfigRoot)
		case "reference_hashes":
			return r.field(&m.ReferenceHashes)
		case "external_references":
			return r.field(&m.ExternalReferences)
		case "trees":
			return r.object(func(name string) error {
				if name != "config" && name != "media" {
					return errCatalogue
				}
				v, e := readManifestTree(ctx, r)
				if e == nil {
					m.Trees[name] = v
				}
				return e
			})
		default:
			return errCatalogue
		}
	})
	if e != nil || m.Version != 1 || m.Kind != "v2" || !validRootBinding(m.ArchiveID) || !filepath.IsAbs(m.ConfigRoot) || filepath.Clean(m.ConfigRoot) != m.ConfigRoot || len(m.Trees) != 2 {
		return m, "", errCatalogue
	}
	if _, e = r.token(); e != io.EOF {
		return m, "", errCatalogue
	}
	if lim.N == 0 || unix.Fstat(int(f.Fd()), &after) != nil || !statStable(before, after) {
		return m, "", errCatalogue
	}
	return m, fmt.Sprintf("%x", h.Sum(nil)), nil
}
func currentManifestDigest(ctx context.Context, d *os.File) (string, error) {
	f, e := openRegularAt(d, backupManifestName, unix.O_RDONLY, 0)
	if e != nil {
		return "", e
	}
	defer f.Close()
	if !privateRegular(f) {
		return "", errUnsafePath
	}
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return "", errCatalogue
	}
	return hashInventoryFile(ctx, d, backupManifestName, st, nil)
}
func writeBackupManifest(ctx context.Context, w io.Writer, m backupManifest) error {
	// Marshal only the small header. Trees use ordered cursors.
	header := m
	header.Trees = nil
	raw, e := json.Marshal(header)
	if e != nil {
		return e
	}
	var fields map[string]json.RawMessage
	if e = json.Unmarshal(raw, &fields); e != nil {
		return e
	}
	delete(fields, "trees")
	raw, e = json.Marshal(fields)
	if e != nil {
		return e
	}
	if _, e = w.Write(raw[:len(raw)-1]); e != nil {
		return e
	}
	if _, e = io.WriteString(w, `,"trees":{`); e != nil {
		return e
	}
	for i, name := range []string{"config", "media"} {
		v, ok := m.Trees[name]
		if !ok {
			return errCatalogue
		}
		if i > 0 {
			if _, e = io.WriteString(w, ","); e != nil {
				return e
			}
		}
		root, e := json.Marshal(v.Root)
		if e != nil {
			return e
		}
		if _, e = fmt.Fprintf(w, `%q:{"mount":%d,"root":%s,"entries":[`, name, v.Mount, root); e != nil {
			return e
		}
		first := true
		e = v.each(ctx, false, func(entry inventoryEntry) error {
			if !first {
				if _, e := io.WriteString(w, ","); e != nil {
					return e
				}
			}
			first = false
			b, e := json.Marshal(entry)
			if e != nil {
				return e
			}
			_, e = w.Write(b)
			return e
		})
		if e != nil {
			return e
		}
		if _, e = io.WriteString(w, "]}"); e != nil {
			return e
		}
	}
	_, e = io.WriteString(w, "}}\n")
	return e
}

// All lookups propagate index I/O errors; an unavailable index is not evidence
// that a backed-up path was absent.
func manifestEntry(ctx context.Context, inv treeInventory, path string) (*inventoryEntry, error) {
	v, ok, e := inv.entry(ctx, path)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &v, nil
}
