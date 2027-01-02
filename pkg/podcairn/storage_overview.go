package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const storagePageSize = 30

// Logical retained bytes are recorded ownership evidence, not a live disk
// inventory. Count asset rows, not their potentially many declarations/versions.
type storageAmounts struct {
	Episodes, Archived, Assets                  int64
	Audio, Blob, Files, Artwork, IntentReserved int64
	Logical                                     int64
}

func (a *storageAmounts) total() error {
	var e error
	a.Logical, e = checkedArchiveBytes(a.Audio, a.Blob, a.Files, a.Artwork)
	return e
}
func (a *storageAmounts) add(b storageAmounts) error {
	for _, p := range []struct {
		dst   *int64
		value int64
	}{
		{&a.Episodes, b.Episodes}, {&a.Archived, b.Archived}, {&a.Assets, b.Assets},
		{&a.Audio, b.Audio}, {&a.Blob, b.Blob}, {&a.Files, b.Files}, {&a.Artwork, b.Artwork}, {&a.IntentReserved, b.IntentReserved},
	} {
		n, e := checkedArchiveBytes(*p.dst, p.value)
		if e != nil {
			return e
		}
		*p.dst = n
	}
	return a.total()
}
func readStorageAmounts(ctx context.Context, q *sql.Conn, id string) (a storageAmounts, e error) {
	// The final size includes originals retained privately. Missing/damaged or
	// partly deleted objects retain their recorded size until catalogue removal.
	e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(phase='archived'),0),coalesce(sum(CASE WHEN phase='archived' THEN final_size ELSE 0 END),0) FROM episodes WHERE podcast_id=?`, id).Scan(&a.Episodes, &a.Archived, &a.Audio)
	if e != nil {
		return
	}
	e = q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE WHEN f.asset_id IS NULL THEN length(a.body) ELSE 0 END),0),coalesce(sum(f.size),0) FROM companion_assets a LEFT JOIN companion_files f ON f.asset_id=a.asset_id WHERE a.podcast_id=? AND a.state='retained'`, id).Scan(&a.Assets, &a.Blob, &a.Files)
	if e != nil {
		return
	}
	e = q.QueryRowContext(ctx, `SELECT coalesce(sum(size),0) FROM artwork_evidence WHERE podcast_id=?`, id).Scan(&a.Artwork)
	if e != nil {
		return
	}
	e = q.QueryRowContext(ctx, `SELECT coalesce(sum(i.reserved_bytes),0) FROM intents i JOIN episodes e ON e.episode_id=i.episode_id WHERE e.podcast_id=?`, id).Scan(&a.IntentReserved)
	if e == nil {
		e = a.total()
	}
	return
}

type filesystemStorage struct {
	Root                                           string
	Available, Capacity, Reserved, Floor, Headroom int64
	Known, Shared                                  bool
	Device                                         uint64
	Observed                                       time.Time
	Deferral                                       *diskDeferral
}

// Use the very same device identity and ledger as reserveSharedDisk. The
// lock is try-only: a stats request must not impede disk admission.
func (l *diskLedger) storageSnapshot(device uint64, space diskSpace, name string) filesystemStorage {
	v := filesystemStorage{Root: name, Device: device, Observed: time.Now().UTC()}
	avail, total, e := space()
	if !l.TryLock() {
		return v
	}
	v.Reserved = poolOf(device).promised(l.reserved)
	policy := l.policy
	if last, ok := l.deferred[device]; ok {
		v.Deferral = &last
	}
	l.Unlock()
	if e != nil || avail < 0 || total < avail {
		return v
	}
	v.Known = true
	v.Available = avail
	v.Capacity = total
	v.Floor = policy.floor(total)
	v.Headroom = max(0, avail-v.Floor)
	v.Headroom = max(0, v.Headroom-v.Reserved)
	return v
}
func rootDevice(d *os.File) (uint64, bool) {
	if d == nil {
		return 0, false
	}
	var st unix.Stat_t
	if unix.Fstat(int(d.Fd()), &st) != nil {
		return 0, false
	}
	if notePool(d, uint64(st.Dev)) != nil {
		return 0, false
	}
	return uint64(st.Dev), true
}
func rootStoragePair(r *archiveRoots) (filesystemStorage, filesystemStorage) {
	c, m := filesystemStorage{Root: "Configuration"}, filesystemStorage{Root: "Media"}
	cd, ck := rootDevice(r.config)
	md, mk := rootDevice(r.media)
	if ck {
		c = sharedDisk.storageSnapshot(cd, func() (int64, int64, error) { return availableDisk(r.config) }, c.Root)
	}
	if ck && mk && cd == md {
		m = c
		m.Root = "Media"
		m.Shared = true
	} else if mk {
		m = sharedDisk.storageSnapshot(md, func() (int64, int64, error) { return availableDisk(r.media) }, m.Root)
	}
	return c, m
}

type catalogueDiskSize struct {
	Known             bool
	Length, Allocated int64
	Observed          time.Time
}

// Only these fixed, root-relative catalogue files are inspected. No symlink,
// tree walk, checkpoint, or SQLite mutation is necessary for this observation.
func catalogueDiskStorage(root, opened *os.File) catalogueDiskSize {
	v := catalogueDiskSize{Observed: time.Now().UTC()}
	if root == nil || opened == nil {
		return v
	}
	var actual unix.Stat_t
	if unix.Fstat(int(opened.Fd()), &actual) != nil {
		return v
	}
	for i, name := range []string{catalogueName, catalogueName + "-wal", catalogueName + "-shm", catalogueName + "-journal"} {
		var st unix.Stat_t
		e := unix.Fstatat(int(root.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if i > 0 && errors.Is(e, unix.ENOENT) {
			continue
		}
		if e != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size < 0 || st.Blocks < 0 || st.Blocks > math.MaxInt64/512 {
			return catalogueDiskSize{Observed: v.Observed}
		}
		if i == 0 && (st.Dev != actual.Dev || st.Ino != actual.Ino) {
			return catalogueDiskSize{Observed: v.Observed}
		}
		v.Length, e = checkedArchiveBytes(v.Length, st.Size)
		if e != nil {
			return catalogueDiskSize{Observed: v.Observed}
		}
		v.Allocated, e = checkedArchiveBytes(v.Allocated, st.Blocks*512)
		if e != nil {
			return catalogueDiskSize{Observed: v.Observed}
		}
	}
	v.Known = true
	return v
}

type storageArchive struct {
	ID   string
	Meta PodcastMeta
	storageAmounts
}
type storageView struct {
	liveView
	CSRF, Sort, Next, First string
	Continued               bool
	Total                   storageAmounts
	Archives                int
	Rows                    []storageArchive
	Config, Media           filesystemStorage
	Database                catalogueDiskSize
}

func storageURL(order string, bytes int64, id string) string {
	q := url.Values{"sort": {order}}
	if id != "" {
		q.Set("after", id)
		q.Set("bytes", strconv.FormatInt(bytes, 10))
	}
	return "/storage?" + q.Encode()
}
func storageKey(a storageArchive, order string) int64 {
	switch order {
	case "audio":
		return a.Audio
	case "companions":
		return a.Logical - a.Audio
	case "episodes":
		return a.Archived
	default:
		return a.Logical
	}
}
func storageLess(a, b storageArchive, order string) bool {
	x, y := storageKey(a, order), storageKey(b, order)
	return x > y || x == y && a.ID < b.ID
}
func readStorageOverview(ctx context.Context, r *archiveRoots, order string, after string, afterBytes int64) (storageView, error) {
	return captureStable(ctx, r.catalogue, func(ctx context.Context, s *managementCapture) (storageView, error) {
		return captureStorageOverview(ctx, s, r, order, after, afterBytes)
	})
}

func captureStorageOverview(ctx context.Context, s *managementCapture, r *archiveRoots, order string, after string, afterBytes int64) (storageView, error) {
	v := storageView{Sort: order, Continued: after != "", First: storageURL(order, 0, ""), liveView: newLiveView(false)}
	cursor := ""
	for {
		var ids []string
		e := s.read(ctx, func(q *sql.Conn) error {
			var e error
			ids, e = catalogueIDPage(ctx, q, cursor, false, subscriptionPageSize)
			return e
		})
		if e != nil {
			return storageView{}, e
		}
		for _, id := range ids {
			cursor = id
			v.Archives++
			row := storageArchive{ID: id}
			e = s.read(ctx, func(q *sql.Conn) error { var e error; row.storageAmounts, e = readStorageAmounts(ctx, q, id); return e })
			if e != nil {
				return storageView{}, e
			}
			if e = v.Total.add(row.storageAmounts); e != nil {
				return storageView{}, e
			}
			key := storageKey(row, order)
			if after != "" && (key > afterBytes || key == afterBytes && id <= after) {
				continue
			}
			i := sort.Search(len(v.Rows), func(i int) bool { return storageLess(row, v.Rows[i], order) })
			if i >= storagePageSize+1 {
				continue
			}
			v.Rows = append(v.Rows, storageArchive{})
			copy(v.Rows[i+1:], v.Rows[i:])
			v.Rows[i] = row
			if len(v.Rows) > storagePageSize+1 {
				v.Rows = v.Rows[:storagePageSize+1]
			}
		}
		if len(ids) < subscriptionPageSize {
			break
		}
	}
	if len(v.Rows) > storagePageSize {
		v.Rows = v.Rows[:storagePageSize]
		last := v.Rows[len(v.Rows)-1]
		v.Next = storageURL(order, storageKey(last, order), last.ID)
	}
	for i := range v.Rows {
		ctx, closeMetadata := withMetadataScope(ctx)
		m, e := s.metadata(ctx, v.Rows[i].ID)
		if e != nil {
			closeMetadata()
			return storageView{}, e
		}
		v.Rows[i].Meta = publicMeta(m)
		closeMetadata()
	}
	if e := s.check(ctx); e != nil {
		return storageView{}, e
	}
	v.Config, v.Media = rootStoragePair(r)
	v.Database = catalogueDiskStorage(r.config, r.catalogue.file)
	return v, nil
}
func (app *App) handleStorageOverview(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil {
		http.NotFound(w, r)
		return
	}
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		http.Error(w, "This filter can’t be used. Start again from the unfiltered list.", 400)
		return
	}
	for k, v := range q {
		if (k != "sort" && k != "after" && k != "bytes") || len(v) != 1 {
			http.Error(w, "This filter can’t be used. Start again from the unfiltered list.", 400)
			return
		}
	}
	order := q.Get("sort")
	if order == "" {
		order = "total"
	}
	if order != "total" && order != "audio" && order != "companions" && order != "episodes" {
		http.Error(w, "This order can’t be used. Choose one from the list.", 400)
		return
	}
	after := q.Get("after")
	var key int64
	if after != "" {
		key, e = strconv.ParseInt(q.Get("bytes"), 10, 64)
		if e != nil || key < 0 || !validRootBinding(after) {
			http.Error(w, "This page of the list doesn’t exist.", 400)
			return
		}
	} else if q.Has("after") || q.Has("bytes") {
		http.Error(w, "This page of the list doesn’t exist.", 400)
		return
	}
	v, e := readStorageOverview(r.Context(), app.Roots, order, after, key)
	if e != nil {
		app.unavailablePage(w, r, "The storage overview could not be read.")
		return
	}
	v.CSRF = csrfToken(r)
	app.render(w, r, "storage.html", v)
}
