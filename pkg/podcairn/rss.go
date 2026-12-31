package podcairn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Archive distribution uses separate random, scoped read-only credentials.
// No upstream request is made by any of these handlers.
const rssPublishedSQL = `EXISTS(SELECT 1 FROM rss_global) AND EXISTS(SELECT 1 FROM rss_podcasts rp WHERE rp.podcast_id=p.podcast_id) AND `
const rssGrantScopeSQL = rssPublishedSQL + rssArchiveScopeSQL
const rssArchiveScopeSQL = `p.held_reason IS NULL AND ` + rssFolderScopeSQL

// A fetch in progress ends by itself, so it delays a request, not its grant.
const rssOpenScopeSQL = `(p.held_reason IS NULL OR p.held_reason='ancillary-fetch') AND ` + rssFolderScopeSQL
const rssFolderScopeSQL = `NOT EXISTS(SELECT 1 FROM deletion_intents di WHERE di.podcast_id=p.podcast_id) AND EXISTS(SELECT 1 FROM folder_claims f WHERE f.podcast_id=p.podcast_id AND f.reason='owned' AND f.exact_name=p.folder_name AND NOT EXISTS(SELECT 1 FROM folder_aliases a WHERE a.claim_key=f.claim_key))`
const rssScopeSQL = rssGrantScopeSQL + ` AND NOT ` + mediaProtectionIncompleteSQL

// An original without a problem is delivered from the podcast folder, a damaged
// one as a repaired copy.
const rssEpisodeSQL = `NOT ` + undeliveredOriginalSQL + ` AND ` + rssArchivedSQL
const rssArchivedSQL = `e.verification_status='verified' AND ` + rssUnverifiedSQL

// rssRequestSQL is for the request of one file. An episode whose recording could
// not be read when it was verified is not in the feed, so that it can't hold it
// up for good. A request of it is answered with what is found then.
const rssRequestSQL = `NOT ` + undeliveredOriginalSQL + ` AND e.verification_status IN ('verified','unreadable','unstable') AND ` + rssUnverifiedSQL
const rssUnverifiedSQL = `e.phase='archived' AND NOT ` + historicalArchiveHoldSQL + ` AND e.hash_origin IN ('acquired_final','approved_replacement') AND e.final_sha256 IS NOT NULL AND e.final_size>0 AND NOT EXISTS(SELECT 1 FROM intents i WHERE i.episode_id=e.episode_id) AND NOT EXISTS(SELECT 1 FROM path_aliases a WHERE a.podcast_id=e.podcast_id AND (a.claim_key=n.claim_key OR a.stem_key=n.stem_key))`

// Cache capacity is only a memory/performance budget, not feed capacity.
// Different files with identical bytes require independent evidence.
const rssFileLimit = 131584

var errRSSDigestMismatch = errors.New("archive digest mismatch")
var errRSSSizeMismatch = fmt.Errorf("archive size mismatch: %w", errAcquisitionHeld)
var errRSSVerificationIncomplete = errors.New("archive digest verification incomplete")

// Retain bounded hash prefixes across request deadlines, not file descriptors.
// Only one request may advance a given prefix. The complete cache is separate
// so an unfinished verification cannot displace all evidence for a feed.
const rssPartialLimit = 16

type rssDigestEvidence struct {
	stat   unix.Stat_t
	change *rssChangeToken
}

type rssDigestProgress struct {
	rssDigestEvidence
	hash   hash.Hash
	offset int64
	busy   bool
	used   time.Time
}

type rssDigestKey struct {
	identity intentIdentity
	digest   string
}

type rssDelivery struct {
	hint             func(context.Context, verificationHint)
	feedPatience     time.Duration // rssFeedPatience
	feedLook         time.Duration // rssFeedLook
	grantWait        time.Duration // sharePodcastWait
	ctx              context.Context
	cancel           context.CancelFunc
	stopping         bool
	proofDone        sync.WaitGroup
	roots            *archiveRoots
	origin           string
	requests         chan struct{}
	streams          chan struct{}
	feeds            chan struct{}
	budgets          resourceBudgets
	longFeeds        chan struct{}
	assemblies       map[string]*rssAssembly
	longHints        rssEvidenceCache[string, bool]
	limiter          authGate
	mu               sync.Mutex
	changes          rssChanges
	verified         rssEvidenceCache[rssDigestKey, rssDigestEvidence]
	partial          map[rssDigestKey]*rssDigestProgress
	proofs           rssEvidenceCache[rssProofKey, rssProofEvidence]
	proofBusy        map[rssProofKey]bool
	proofWorkers     int
	proofWorkerLimit int
	beforeBody       func() // tests change the archive here
	companionProofs  companionProofCache
	looks            rssEvidenceCache[string, fileLook] // by the ID of the episode or extra
	preparation      feedPreparation
}

func newRSSDeliveryWithBudgets(ctx context.Context, roots *archiveRoots, origin string, budgets resourceBudgets) *rssDelivery {
	work, cancel := context.WithCancel(ctx)
	d := &rssDelivery{
		feedPatience: rssFeedPatience, feedLook: rssFeedLook, grantWait: sharePodcastWait,
		ctx: work, cancel: cancel, roots: roots, origin: origin, budgets: budgets,
		requests: make(chan struct{}, budgets.RSSRequests), streams: make(chan struct{}, budgets.RSSStreams),
		feeds: make(chan struct{}, budgets.RSSRequests-budgets.RSSStreams), longFeeds: make(chan struct{}, budgets.RSSLongAssemblies),
		proofWorkerLimit: budgets.RSSProofWorkers, assemblies: make(map[string]*rssAssembly),
		limiter: authGate{clients: make(map[netip.Addr]*clientLimit), requestBurst: max(32, budgets.RSSRequests), requestRate: budgets.RSSRequestsPerSecond},
		partial: make(map[rssDigestKey]*rssDigestProgress), proofBusy: make(map[rssProofKey]bool), looks: rssEvidenceCache[string, fileLook]{limit: budgets.RSSCacheEntries},
		changes:   rssChanges{dirs: rssEvidenceCache[[2]uint64, *rssWatchedDir]{limit: budgets.RSSCacheEntries}, names: rssEvidenceCache[rssWatchedName, *rssChangeToken]{limit: budgets.RSSCacheEntries + budgets.RSSPartialEntries + budgets.RSSProofWorkers}},
		verified:  rssEvidenceCache[rssDigestKey, rssDigestEvidence]{limit: budgets.RSSCacheEntries},
		proofs:    rssEvidenceCache[rssProofKey, rssProofEvidence]{limit: budgets.RSSCacheEntries},
		longHints: rssEvidenceCache[string, bool]{limit: budgets.RSSCacheEntries},
	}
	context.AfterFunc(work, func() { d.mu.Lock(); d.changes.reset(); d.mu.Unlock() })
	if roots != nil {
		roots.results.mu.Lock()
		roots.results.unread = d.unread
		roots.results.mu.Unlock()
	}
	return d
}

// Join bounded proof workers before closing archive descriptors. Admission and
// WaitGroup.Add share the mutex so shutdown cannot race a late worker start.
func (d *rssDelivery) stopAndWait() {
	d.mu.Lock()
	d.stopping = true
	d.cancel()
	d.changes.reset()
	d.mu.Unlock()
	d.proofDone.Wait()
}
func rssVerifier(salt, secret string) string {
	return catalogueDigest([]byte("podcairn/archive-read/v1\x00" + salt + "\x00" + secret))
}
func rssRandom(n int) (string, error) {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return hex.EncodeToString(b), nil
}
func rssGrantSecret() (string, error) {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}
func rssID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
func rssPath(p string) bool { return p == "/archive" || strings.HasPrefix(p, "/archive/") }

// A valid grant for an otherwise eligible podcast is temporarily unavailable
// while a media request has an incomplete protection context. Do not trigger
// a client credential prompt for this ordinary busy interval. An invalid or
// permanently disabled grant still gets the same authentication denial.
func (d *rssDelivery) authorize(w http.ResponseWriter, ctx context.Context, podcast string, cred rssCredential) bool {
	switch d.checkGrant(ctx, podcast, cred) {
	case rssGranted:
		return true
	case rssGrantBusy:
		rssUnavailable(w, "archive busy")
	default:
		d.denyGrant(w, cred)
	}
	return false
}

type rssGrantState uint8

const (
	rssGrantDenied rssGrantState = iota
	rssGrantBusy
	rssGranted
)

// checkGrant waits briefly while a download is opening its media request; that
// interval normally ends as soon as the publisher answers.
func (d *rssDelivery) checkGrant(ctx context.Context, podcast string, cred rssCredential) rssGrantState {
	if !cred.valid() {
		return rssGrantDenied
	}
	wait, cancel := context.WithTimeout(ctx, d.grantWait)
	defer cancel()
	for {
		var salt, verifier string
		var incomplete bool
		e := d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
			return c.QueryRowContext(ctx, `SELECT g.salt,g.verifier,`+mediaProtectionIncompleteSQL+` FROM rss_grants g JOIN podcasts p ON p.podcast_id=g.podcast_id WHERE (CASE WHEN ?1='url' THEN g.grant_id ELSE g.login_name END)=?2 COLLATE NOCASE AND p.podcast_id=?3 AND g.credential_type=?1 AND g.restore_pending=0 AND `+rssPublishedSQL+rssOpenScopeSQL, cred.kind, cred.id, podcast).Scan(&salt, &verifier, &incomplete)
		})
		if ctx.Err() != nil || errors.Is(e, errWriterBusy) {
			return rssGrantBusy
		}
		if e != nil || subtle.ConstantTimeCompare([]byte(verifier), []byte(cred.verifier(salt))) != 1 {
			return rssGrantDenied
		}
		if !incomplete {
			return rssGranted
		}
		if !rssPause(wait, 100*time.Millisecond) {
			return rssGrantBusy
		}
	}
}

// denyGrant reports a well-formed credential that opens nothing. A client's
// first request without any is ordinary and not logged.
func (d *rssDelivery) denyGrant(w http.ResponseWriter, cred rssCredential) {
	if cred.valid() && d.limiter.logDue("credential/"+cred.kind, time.Minute) {
		slog.Warn("private feed access denied", "reason", "unknown, revoked or replaced credential", "action", "compare the podcast client's login or address with the podcast's Private RSS page")
	}
	cred.deny(w)
}

func rssDenied(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="PodCairn archive", charset="UTF-8"`)
	http.Error(w, "Unauthorized", 401)
}

// rssMediaCheckTime bounds the checks before the first byte of a recording.
const rssMediaCheckTime = 55 * time.Second

func rssUnavailable(w http.ResponseWriter, reason string) {
	w.Header().Set("Retry-After", "10")
	http.Error(w, reason, http.StatusServiceUnavailable)
}

// awaitEvidence repeats a check while another request or a background worker
// is still producing the same evidence about the open file f.
func (d *rssDelivery) awaitEvidence(ctx context.Context, f *intentFile, check func() error) error {
	for {
		e := d.settled(f, check())
		if !errors.Is(e, errRSSProofIncomplete) && !errors.Is(e, errRSSVerificationIncomplete) || !rssPause(ctx, 100*time.Millisecond) {
			return e
		}
	}
}

func rssPause(ctx context.Context, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func rssBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "busy", http.StatusTooManyRequests)
}
func (d *rssDelivery) admitStream(w http.ResponseWriter) bool {
	select {
	case d.streams <- struct{}{}:
		return true
	default:
		rssBusy(w)
		return false
	}
}

func (d *rssDelivery) releaseStream() { <-d.streams }

func (d *rssDelivery) serve(w http.ResponseWriter, r *http.Request, ip netip.Addr) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	w.Header().Set("Referrer-Policy", "no-referrer")
	select {
	case d.requests <- struct{}{}:
		defer func() { <-d.requests }()
	default:
		rssBusy(w)
		return
	}
	if !d.limiter.admit(ip, false) {
		rssBusy(w)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", 405)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.URL.Fragment != "" || r.URL.Opaque != "" || r.URL.EscapedPath() != r.URL.Path {
		http.NotFound(w, r)
		return
	}
	p := strings.Split(r.URL.Path, "/")
	if len(p) < 4 || p[0] != "" || p[1] != "archive" || !rssID(p[2]) {
		http.NotFound(w, r)
		return
	}
	cred, p, parsed := parseRSSCredential(r, p)
	if len(p) < 4 {
		http.NotFound(w, r)
		return
	}
	feed := len(p) == 4 && p[3] == "feed.xml"
	media := len(p) == 5 && p[3] == "media" && rssID(p[4])
	asset := len(p) == 5 && p[3] == "asset" && len(p[4]) == 64 && strings.Trim(p[4], "0123456789abcdef") == ""
	embedded := isNoteAssetPath(p)
	if !feed && !media && !asset && !embedded {
		http.NotFound(w, r)
		return
	}
	if !parsed {
		cred.deny(w)
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if feed {
		select {
		case d.feeds <- struct{}{}:
			defer func() { <-d.feeds }()
		default:
			rssBusy(w)
			return
		}
		// Complete feed assembly is admitted separately and cancellable. A
		// fixed total deadline cannot bound an arbitrarily large history.
		ctx, cancel = context.WithCancel(r.Context())
	} else {
		ctx, cancel = context.WithTimeout(r.Context(), 15*time.Minute)
	}
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	r = r.WithContext(ctx)
	// Admission itself remains short even when a subsequently authorized
	// feed can assemble in the cancellable long slot.
	authCtx, stopAuth := context.WithTimeout(ctx, 8*time.Second)
	authorized := d.authorize(w, authCtx, p[2], cred)
	stopAuth()
	if !authorized {
		return
	}
	d.limiter.signedIn(ip)

	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-forwarded-") || strings.EqualFold(name, "Forwarded") || strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "X-PodCairn-User") {
			r.Header.Del(name)
		}
	}
	if feed {
		d.feed(w, r, p[2], cred)
		return
	}
	if ranges := r.Header.Values("Range"); len(ranges) > 1 || len(ranges) == 1 && (len(ranges[0]) > 128 || strings.Contains(ranges[0], ",")) {
		http.Error(w, "only one byte range supported", 416)
		return
	}
	until := time.Now().Add(rssMediaCheckTime)
	if d.serveFile(ctx, w, r, cred, p, until) && d.serveFile(ctx, w, r, cred, p, until) {
		rssUnavailable(w, "archive unavailable")
	}
}

// serveFile answers a request of one file from its admission on. If the file
// changed while it was examined, it reports that and has written nothing.
func (d *rssDelivery) serveFile(ctx context.Context, w http.ResponseWriter, r *http.Request, cred rssCredential, p []string, until time.Time) (changed bool) {
	asset, embedded := p[3] == "asset", isNoteAssetPath(p)
	unlock, ok := sharePodcast(ctx, p[2])
	if !ok {
		rssUnavailable(w, "archive busy")
		return
	}
	defer unlock() // at the latest
	// Recheck the grant at admission under the same podcast lock used for
	// repair/deletion. The open file pins the admitted inode, not a pathname.
	if !d.authorize(w, ctx, p[2], cred) {
		unlock()
		return
	}
	// Right before a body is sent, the grant and what the podcast keeps private
	// have to be those that it was examined with.
	commits := d.roots.catalogue.commits.Load()
	admitted := func(key string) bool {
		if d.beforeBody != nil {
			d.beforeBody()
		}
		if !d.authorize(w, ctx, p[2], cred) {
			return false
		}
		if !d.sameDisclosure(ctx, p[2], key, commits) {
			rssUnavailable(w, "archive busy")
			return false
		}
		return true
	}
	examined := func() (func() bool, error) {
		key, e := d.disclosureContext(ctx, p[2])
		return func() bool { return admitted(key) }, e
	}
	if embedded {
		authorized, e := examined()
		unlock()
		if e != nil {
			rssUnavailable(w, "archive unavailable")
			return
		}
		imageCtx, stop := context.WithTimeout(ctx, 25*time.Second)
		b, e := embeddedNoteImageContent(imageCtx, d.roots, p[2], p[4], p[5])
		e = orLate(imageCtx, e)
		stop()
		if e != nil {
			companionRefused(w, r, e)
			return
		}
		serveAssetBytes(ctx, d, w, r, b, "image/jpeg", authorized)
		return
	}
	class := verificationClassAudio
	var item rssFile
	var f *intentFile
	var e error
	before := d.fromNow()
	if asset {
		if item, e = d.companionRecording(ctx, p[2], p[4], nil, ""); e == nil {
			class = verificationClassCompanion
			f, e = d.openCompanionRecording(ctx, p[2], item)
		} else if errors.Is(e, sql.ErrNoRows) {
			authorized, e := examined()
			if e != nil {
				unlock()
				rssUnavailable(w, "archive unavailable")
				return
			}
			return serveCompanion(ctx, d, w, r, p[2], p[4], cred.base(d.origin, p[2]), unlock, authorized)
		}
	} else if item, e = d.episode(ctx, p[2], p[4]); e == nil {
		f, e = d.open(ctx, p[2], item)
	}
	unlock()
	if errors.Is(e, errFileChanged) {
		return true
	}
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) || d.rejectUnopened(class, p[2], item, before, e) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "archive unavailable", 503)
		}
		return
	}
	defer f.close()
	// Bounded verification before any bytes are served, caching only the exact
	// immutable inode/stat and expected digest. No lock is held during hashing
	// or streaming. Unexpected external filesystem changes are unsupported.
	rc := http.NewResponseController(w)
	if e = rc.SetWriteDeadline(time.Now().Add(rssMediaCheckTime + 5*time.Second)); e != nil && !errors.Is(e, http.ErrNotSupported) {
		return
	}
	checkCtx, done := context.WithDeadline(ctx, until)
	defer done()
	d.trustStamp(f, item)
	if e = d.awaitEvidence(checkCtx, f, func() error { return d.verify(checkCtx, f, item.hash) }); errors.Is(e, errFileChanged) {
		return true
	}
	d.rejectUnverified(class, p[2], item.id, item.hash, item.size, f.change.found(), e)
	if refused(e) {
		http.NotFound(w, r)
		return
	}
	if e != nil {
		rssUnavailable(w, "archive unavailable")
		return
	}
	var allowed bool
	proofCtx := context.WithValue(d.roots.withPictureResults(checkCtx, p[2]), proofEndKey{}, new(proofEnd))
	proofErr := d.awaitEvidence(checkCtx, f, func() (e error) {
		allowed, e = d.archiveProof(proofCtx, f, item)
		return e
	})
	done()
	if errors.Is(proofErr, errFileChanged) {
		return true
	}
	if proofErr != nil {
		rssUnavailable(w, "archive unavailable")
		return
	}
	if !allowed {
		http.NotFound(w, r)
		return
	}
	// Proof work is bounded by the request pool, not by the smaller
	// transfer pool. A cold proof must not occupy a warm stream slot.
	if !d.admitStream(w) {
		return
	}
	defer d.releaseStream()
	if !admitted(item.proofContext) {
		return
	}
	if d.settled(f, nil) != nil {
		return true
	}
	w.Header().Set("Content-Type", item.mime)
	w.Header().Set("ETag", `"`+item.deliveredHash()+`"`)
	w.Header().Set("Accept-Ranges", "bytes")
	sw := &rssStreamWriter{ResponseWriter: w, controller: rc, ctx: ctx}
	if e = sw.deadline(); e != nil {
		return
	}
	http.ServeContent(sw, r, "archive", time.Time{}, io.NewSectionReader(f.content(), 0, f.contentSize()))
	return
}

type rssStreamWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	ctx        context.Context
}

func (w *rssStreamWriter) deadline() error {
	if e := w.ctx.Err(); e != nil {
		return e
	}
	t := time.Now().Add(10 * time.Second)
	if end, ok := w.ctx.Deadline(); ok && end.Before(t) {
		t = end
	}
	e := w.controller.SetWriteDeadline(t)
	if errors.Is(e, http.ErrNotSupported) {
		return nil
	}
	return e
}
func (w *rssStreamWriter) Write(b []byte) (int, error) {
	if e := w.deadline(); e != nil {
		return 0, e
	}
	return w.ResponseWriter.Write(b)
}
func (w *rssStreamWriter) WriteHeader(code int) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.ResponseWriter.WriteHeader(code)
}

type rssFile struct {
	id, folder, name, hash, mime, title string
	format                              string // set when the owned name does not tell it
	guid                                string // the episode's own RSS GUID, for the owner disclosure rule
	published                           publicationDate
	size                                int64
	ordinal                             uint32
	restricted                          bool
	proofMeta                           *PodcastMeta
	proofContext                        string
	compared                            *comparedText // see archiveProof
	stamp                               string        // file state when the bytes last matched hash
	scan                                string        // audio frame result for the delivered bytes
	copy                                *deliveryCopy
}

func (f rssFile) copyHash() string {
	if f.copy == nil {
		return ""
	}
	return f.copy.hash
}

func (f rssFile) deliveredSize() int64 {
	if f.copy == nil {
		return f.size
	}
	return f.copy.size
}

func (f rssFile) deliveredHash() string {
	if f.copy == nil {
		return f.hash
	}
	return f.copy.hash
}

// loadCopy looks for the repaired copy of an original that is not delivered as
// it is. The result keeps the original's own size, digest and stamp.
func (f *rssFile) loadCopy(ctx context.Context, q catalogueQuery, protected bool) (e error) {
	if !protected {
		return nil
	}
	if f.copy, e = storedDeliveryCopy(ctx, q, f.id, f.hash, f.size); e == nil {
		f.scan = f.copy.scan
	}
	return e
}

// reserved is a file name that states the recorded format.
func (f rssFile) reserved() string {
	if f.format != "" {
		return "recording" + mediaForFormat(f.format).extension
	}
	return f.name
}

func rssMIME(format string) string {
	switch format {
	case "mp1", "mp2", "mp3":
		return "audio/mpeg"
	case "webm":
		return "audio/webm"
	case "mka":
		return "audio/x-matroska"
	case "wv":
		return "audio/x-wavpack"
	case "au":
		return "audio/basic"
	case "3gp":
		return "audio/3gpp"
	case "3g2":
		return "audio/3gpp2"
	case "m4a", "m4b", "mp4":
		return "audio/mp4"
	case "mov":
		return "video/quicktime"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case "w64":
		return "audio/x-w64"
	case "aac", "loas":
		return "audio/aac"
	case "ac3":
		return "audio/ac3"
	case "eac3":
		return "audio/eac3"
	case "amr":
		return "audio/amr"
	case "awb":
		return "audio/amr-wb"
	case "aiff":
		return "audio/aiff"
	case "wma":
		return "audio/x-ms-wma"
	case "asf":
		return "application/vnd.ms-asf"
	case "tta":
		return "audio/x-tta"
	case "caf":
		return "audio/x-caf"
	case "spx":
		return "audio/speex"
	case "ogg", "opus", "oga":
		return "audio/ogg"
	}
	return ""
}
func (d *rssDelivery) episode(ctx context.Context, podcast, id string) (rssFile, error) {
	var f rssFile
	var format string
	e := d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		meta, e := catalogueMeta(ctx, c, podcast)
		if e != nil {
			return e
		}
		if e := d.roots.catalogue.classify(ctx, c, podcast, &meta); e != nil {
			return e
		}
		f.restricted = meta.MetadataContextRestricted
		f.proofMeta = &meta
		f.proofContext = archiveProofContext(&meta)
		var protected bool
		if e := c.QueryRowContext(ctx, `SELECT e.episode_id,p.folder_name,n.exact_name,e.final_sha256,e.final_size,e.format,e.ordinal,e.published,e.published_subms,CASE WHEN e.identity_kind='guid' THEN e.guid ELSE '' END,coalesce(e.final_stamp,''),coalesce(e.final_scan,''),EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=e.episode_id) FROM podcasts p JOIN episodes e ON e.podcast_id=p.podcast_id JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE p.podcast_id=? AND e.episode_id=? AND `+rssScopeSQL+` AND `+rssRequestSQL, podcast, id).Scan(&f.id, &f.folder, &f.name, &f.hash, &f.size, &format, &f.ordinal, &f.published.ms, &f.published.subms, &f.guid, &f.stamp, &f.scan, &protected); e != nil {
			return e
		}
		return f.loadCopy(ctx, c, protected)
	})
	if e != nil {
		return f, e
	}
	if !validQualifiedMedia(format, f.name) {
		return f, errAcquisitionHeld
	}
	f.mime = rssMIME(format)
	return f, nil
}
func (d *rssDelivery) open(ctx context.Context, podcast string, item rssFile) (*intentFile, error) {
	if item.copy != nil {
		dir, e := protectedDirectory(ctx, d.roots, podcast, false)
		if e != nil {
			return nil, e
		}
		defer dir.Close()
		if e = checkFinalNames(ctx, dir, item.name, true); e != nil {
			return nil, e
		}
		return d.openRSSFileAt(podcast, dir, item, privateFileMode)
	}
	if e := checkFolderName(ctx, d.roots.media, item.folder); e != nil {
		return nil, e
	}
	dir, e := d.roots.openMediaDirectory(item.folder)
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	if e = checkFinalNames(ctx, dir, item.name, true); e != nil {
		return nil, e
	}
	return d.openRSSFileAt(podcast, dir, item, d.roots.permissions.fileMode(false))
}
func (d *rssDelivery) openRSSFileAt(podcast string, dir *os.File, item rssFile, mode uint32) (*intentFile, error) {
	change, e := d.watchName(dir, item.name)
	if e != nil {
		return nil, e
	}
	f, e := rssOpenAt(dir, item, mode)
	if e != nil {
		if e = d.settledName(change, podcast, item.id, e); !errors.Is(e, errFileChanged) {
			e = unopenedError{e, change.found()}
		}
		return nil, e
	}
	f.change, f.podcast, f.object = change, podcast, item.id
	if item.copy != nil {
		f.recipe = item.copy.recipe
	}
	return f, nil
}
func rssOpenAt(dir *os.File, item rssFile, mode uint32) (*intentFile, error) {
	f, e := inspectIntentFile(dir, item.name)
	if e != nil {
		return nil, e
	}
	if f == nil {
		return nil, unix.ENOENT
	}
	if f.links == 1 && f.mode == mode && f.size != item.size {
		f.close()
		return nil, errRSSSizeMismatch
	}
	if f.links != 1 || f.mode != mode || f.size <= 0 || f.size > maxEpisodeBytes {
		f.close()
		return nil, errAcquisitionHeld
	}
	return f, nil
}

// rejectFile is called when a file is missing or has other bytes, by a feed or
// a download. No feed lists it any more, and it is checked soon.
func (d *rssDelivery) rejectFile(class int, podcast, object, digest string, size int64, at foundAt, reason uint8) {
	d.mu.Lock()
	d.rejectLooks(podcast, object, at)
	d.mu.Unlock()
	if d.hint == nil {
		return
	}
	// The finding counts also if the request has ended meanwhile, but nobody
	// waits long for the catalogue to note it.
	note, cancel := context.WithTimeout(d.ctx, time.Second)
	defer cancel()
	d.hint(note, verificationHint{key: verificationHintKey{archive: d.roots.id, podcast: podcast, object: object, digest: digest, size: size, class: class}, reasons: reason})
}

// rejectUnopened is for a recording that could not be opened. It reports whether
// that is a refusal. If only nobody could look at the file, its result stays.
// before is from before the file and its folder were opened.
func (d *rssDelivery) rejectUnopened(class int, podcast string, item rssFile, before foundAt, e error) bool {
	at := before
	if watched := (unopenedError{}); errors.As(e, &watched) {
		at = watched.at
	}
	switch {
	case errors.Is(e, unix.ENOENT) || errors.Is(e, errRSSSizeMismatch):
		d.rejectFile(class, podcast, item.id, item.hash, item.size, at, 1)
	case foundUnsafe(e) || errors.Is(e, errAcquisitionHeld):
		if item.id != "" {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.rejectLooks(podcast, item.id, at)
		}
	case errors.Is(e, errOccupied):
		// A second file with such a name says nothing about this one.
	default:
		return false
	}
	return true
}

// rejectUnverified is for a file whose bytes were not confirmed, because they
// are others, or because it changed or became unsafe meanwhile. If they could
// only not be read, or not to the end, the result stays.
func (d *rssDelivery) rejectUnverified(class int, podcast, object, digest string, size int64, at foundAt, e error) {
	switch {
	case errors.Is(e, errRSSDigestMismatch):
		d.rejectFile(class, podcast, object, digest, size, at, 2)
	case refused(e):
		d.mu.Lock()
		defer d.mu.Unlock()
		d.rejectLooks(podcast, object, at)
	}
}

// fileStamp names the exact file state behind a digest check. The device
// number is left out because it can change with a reboot or remount.
//
// The stored form has no sign, so a file dated before 1970 has no stamp and is
// read again when needed.
func fileStamp(v unix.Stat_t) string {
	if v.Mtim.Sec < 0 || v.Ctim.Sec < 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d.%d:%d.%d", v.Ino, v.Size, v.Mtim.Sec, v.Mtim.Nsec, v.Ctim.Sec, v.Ctim.Nsec)
}

// trustStamp accepts the durable result of an earlier complete digest check
// while the opened file is unchanged since then, so that a restart or a first
// subscription does not read a whole archive again.
func (d *rssDelivery) trustStamp(f *intentFile, item rssFile) bool {
	same, _, _ := d.trustState(f, item.hash, item.stamp)
	return same
}

// trustState reports whether the file is as it was when it had this stamp, and
// which one it has now.
func (d *rssDelivery) trustState(f *intentFile, hash, stamp string) (same bool, now string, _ error) {
	var v unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &v) != nil {
		return false, "", errInspectionUncertain
	}
	if now = fileStamp(v); stamp == "" || now != stamp || v.Size != f.size {
		return false, now, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.changes.valid(f.change) {
		return false, now, errInspectionUncertain
	}
	key := rssDigestKey{f.id, hash}
	if old, ok := d.verified.get(key); !ok || old.change != f.change || !statStable(old.stat, v) {
		d.verified.put(key, rssDigestEvidence{v, f.change})
	}
	return true, now, nil
}

func (d *rssDelivery) verify(ctx context.Context, f *intentFile, expected string) error {
	return d.verifyStep(ctx, f, expected, maxEpisodeBytes)
}

// endedEarly is the result if a read returned less than the file had before. It
// is refused if it became shorter. Otherwise it was not read.
func (f *intentFile) endedEarly(before unix.Stat_t) error {
	var after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &after) != nil || statStable(before, after) {
		return errInspectionUncertain
	}
	return errAcquisitionHeld
}

// A request may stop at a deadline or byte limit and resume on a later safe
// open. No prefix is evidence of a valid file until its entire digest matches.
// The caller still owns the checked descriptor; the cache keeps only hash
// state and identity/stat evidence, and never reopens a path itself.
func (d *rssDelivery) verifyStep(ctx context.Context, f *intentFile, expected string, budget int64) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	if f == nil || f.size <= 0 || f.size > maxEpisodeBytes || budget <= 0 {
		return errAcquisitionHeld
	}
	var before, after unix.Stat_t
	if unix.Fstat(int(f.file.Fd()), &before) != nil {
		return errInspectionUncertain
	}
	acl := checkNoACL(int(f.file.Fd()), false)
	if errors.Is(acl, errInspectionUncertain) {
		return acl
	}
	if acl != nil || before.Size != f.size || uint64(before.Nlink) != f.links || before.Mode&07777 != f.mode || !serviceOwned(before) {
		return errAcquisitionHeld
	}
	key := rssDigestKey{f.id, expected}
	d.mu.Lock()
	if !d.changes.valid(f.change) {
		d.mu.Unlock()
		return errRSSVerificationIncomplete
	}
	if old, ok := d.verified.get(key); ok {
		if old.change == f.change && statStable(old.stat, before) {
			d.mu.Unlock()
			return nil
		}
		d.verified.remove(key)
	}
	p := d.partial[key]
	if p != nil && p.busy {
		d.mu.Unlock()
		return errRSSVerificationIncomplete
	}
	if p != nil && (p.change != f.change || !statStable(p.stat, before)) {
		delete(d.partial, key)
		p = nil
	}
	if p == nil {
		if len(d.partial) >= d.budgets.effective().RSSPartialEntries {
			var oldest rssDigestKey
			var oldestTime time.Time
			found := false
			for k, v := range d.partial {
				if !v.busy && (!found || v.used.Before(oldestTime)) {
					oldest, oldestTime, found = k, v.used, true
				}
			}
			if !found {
				d.mu.Unlock()
				return errRSSVerificationIncomplete
			}
			delete(d.partial, oldest)
		}
		p = &rssDigestProgress{rssDigestEvidence: rssDigestEvidence{before, f.change}, hash: sha256.New()}
		d.partial[key] = p
	}
	p.busy = true
	d.mu.Unlock()
	// A busy entry cannot be removed or mutated by another verifier. All
	// error paths discard it unless the prefix was read from a stable inode.
	keep := false
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if keep {
			p.busy = false
			p.used = time.Now()
		} else {
			delete(d.partial, key)
		}
	}()
	buf := make([]byte, 64<<10)
	var stopped error
	for p.offset < f.size {
		if e := ctx.Err(); e != nil {
			stopped = e
			break
		}
		if budget == 0 {
			stopped = errRSSVerificationIncomplete
			break
		}
		n := min(int64(len(buf)), f.size-p.offset, budget)
		got, e := f.data().ReadAt(buf[:int(n)], p.offset)
		if e != nil && e != io.EOF {
			return errInspectionUncertain
		}
		if int64(got) != n {
			return f.endedEarly(before)
		}
		_, _ = p.hash.Write(buf[:got])
		p.offset += int64(got)
		budget -= int64(got)
	}
	if unix.Fstat(int(f.file.Fd()), &after) != nil {
		return errInspectionUncertain
	}
	if !statStable(before, after) {
		return errAcquisitionHeld
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.changes.valid(f.change) {
		return errRSSVerificationIncomplete
	}
	if stopped != nil {
		keep = true
		return stopped
	}
	if hex.EncodeToString(p.hash.Sum(nil)) != expected {
		return errRSSDigestMismatch
	}
	d.verified.put(key, rssDigestEvidence{after, f.change})
	return ctx.Err()
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}
type rssGUID struct {
	Permanent bool   `xml:"isPermaLink,attr"`
	Value     string `xml:",chardata"`
}
type rssItem struct {
	Title       string         `xml:"title"`
	GUID        rssGUID        `xml:"guid"`
	Date        string         `xml:"pubDate,omitempty"`
	Enclosure   rssEnclosure   `xml:"enclosure"`
	Description string         `xml:"description,omitempty"`
	Summary     string         `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd summary,omitempty"`
	Encoded     string         `xml:"http://purl.org/rss/1.0/modules/content/ encoded,omitempty"`
	Chapters    *rssAssetRef   `xml:"podcast:chapters,omitempty"`
	Transcripts []rssAssetRef  `xml:"podcast:transcript,omitempty"`
	Artwork     *rssAssetImage `xml:"itunes:image,omitempty"`
	MediaImage  *rssThumbnail  `xml:"http://search.yahoo.com/mrss/ thumbnail,omitempty"`
}
type rssAssetRef struct {
	URL      string `xml:"url,attr"`
	MIME     string `xml:"type,attr"`
	Language string `xml:"language,attr,omitempty"`
	Relation string `xml:"rel,attr,omitempty"`
}
type rssAssetImage struct {
	Href string `xml:"href,attr"`
}
type rssThumbnail struct {
	URL string `xml:"url,attr"`
}
type rssImage struct {
	URL         string `xml:"url"`
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description,omitempty"`
}
type rssChannel struct {
	PublisherMetadata string `xml:"-"`
	supplements       *rssSupplements
	Title             string         `xml:"title"`
	Link              string         `xml:"link"`
	Description       string         `xml:"description,omitempty"`
	Summary           string         `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd summary,omitempty"`
	Encoded           string         `xml:"http://purl.org/rss/1.0/modules/content/ encoded,omitempty"`
	Block             string         `xml:"itunes:block"`
	ITunesImage       *rssAssetImage `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd image,omitempty"`
	MediaImage        *rssThumbnail  `xml:"http://search.yahoo.com/mrss/ thumbnail,omitempty"`
	Image             *rssImage      `xml:"image,omitempty"`
	Items             []rssItem      `xml:"item"`
}

// privateOriginals is the podcast's private directory, opened by the first
// episode of a feed that is delivered as a repaired copy.
type privateOriginals struct {
	dir   *os.File
	names *directoryIndex

	listed foundAt // see listFolder
	gone   error   // there is no such folder, or it is unsafe
}

// listFolder reads the names in a folder. That one is missing applies to looks
// from before.
func (d *rssDelivery) listFolder(ctx context.Context, dir *os.File) (*directoryIndex, foundAt, error) {
	before := d.fromNow()
	names, e := snapshotDirectory(ctx, dir)
	return names, before, e
}

func (v *privateOriginals) open(ctx context.Context, d *rssDelivery, podcast string) (e error) {
	if v.dir != nil || v.gone != nil {
		return v.gone
	}
	v.listed = d.fromNow()
	dir, e := protectedDirectory(ctx, d.roots, podcast, false)
	if errors.Is(e, unix.ENOENT) || foundUnsafe(e) {
		v.gone = e // for all of its episodes in this feed
	}
	if e != nil {
		return e
	}
	if v.names, v.listed, e = d.listFolder(ctx, dir); e != nil {
		dir.Close()
		return e
	}
	v.dir = dir
	return nil
}

func (v *privateOriginals) stable() bool { return v.dir == nil || v.names.stable(v.dir) }

func (v *privateOriginals) close() {
	if v.dir != nil {
		v.names.close()
		v.dir.Close()
	}
}

type rssDocument struct {
	XMLName   xml.Name   `xml:"rss"`
	Version   string     `xml:"version,attr"`
	ITunes    string     `xml:"xmlns:itunes,attr"`
	PodcastNS string     `xml:"xmlns:podcast,attr,omitempty"`
	Channel   rssChannel `xml:"channel"`
}

func (d *rssDelivery) rssFilePage(ctx context.Context, podcast, folder string, meta *PodcastMeta, proofContext string, after uint32) (files []rssFile, result error) {
	result = d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, e := c.QueryContext(ctx, `SELECT e.episode_id,n.exact_name,e.final_sha256,e.final_size,e.format,`+publisherDisplayTitleSQL+`,e.published,e.published_subms,e.ordinal,CASE WHEN e.identity_kind='guid' THEN e.guid ELSE '' END,coalesce(e.final_stamp,''),coalesce(e.final_scan,''),EXISTS(SELECT 1 FROM protected_originals pr WHERE pr.episode_id=e.episode_id) FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND `+rssEpisodeSQL+` AND e.ordinal>? ORDER BY e.ordinal,e.episode_id LIMIT ?`, podcast, after, rssEpisodeBatch)
		if e != nil {
			return e
		}
		defer rows.Close()
		var protected []bool
		for rows.Next() {
			var f rssFile
			protected = append(protected, false)
			var format string
			f.folder = folder
			f.restricted = meta.MetadataContextRestricted
			f.proofMeta = meta
			f.proofContext = proofContext
			if e = rows.Scan(&f.id, &f.name, &f.hash, &f.size, &format, &f.title, &f.published.ms, &f.published.subms, &f.ordinal, &f.guid, &f.stamp, &f.scan, &protected[len(protected)-1]); e != nil {
				return e
			}
			if !validQualifiedMedia(format, f.name) {
				return errAcquisitionHeld
			}
			f.mime = rssMIME(format)
			f.title = episodeLabel(meta, &EpisodeEntry{Title: f.title})
			files = append(files, f)
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if e = rows.Close(); e != nil {
			return e
		}
		for i := range files {
			if e = files[i].loadCopy(ctx, c, protected[i]); e != nil {
				return e
			}
		}
		return nil
	})
	return files, result
}

// How long a feed request waits for another holder of the podcast or of the
// long assembly slot, including the attempts themselves. Time spent assembling
// in that slot is not limited by it.
const rssFeedPatience = 2 * time.Minute

// How long a feed request looks at files whose result is stored. On a slow disk
// the remaining ones are listed as they were seen last; the preparation looks
// at them afterwards. A file without a result is always read before it is listed.
const rssFeedLook = 3 * time.Second

// feed answers with the complete feed. Podcast clients do not retry a failed
// subscription, so an assembly that exceeds the short ordinary budget goes on
// in the cancellable long slot within the same request.
func (d *rssDelivery) feed(w http.ResponseWriter, r *http.Request, podcast string, cred rssCredential) {
	reason := d.assembleFeed(w, r, podcast, cred, nil)
	if reason == "" {
		return
	}
	if e := http.NewResponseController(w).SetWriteDeadline(time.Time{}); e != nil && !errors.Is(e, http.ErrNotSupported) {
		return
	}
	const pause = 250 * time.Millisecond
	for waited := time.Duration(0); waited < d.feedPatience && rssPause(r.Context(), pause); {
		start := time.Now()
		admitted := false
		if reason = d.assembleFeed(w, r, podcast, cred, &admitted); reason == "" {
			return
		}
		waited += pause
		if !admitted {
			waited += time.Since(start)
		}
	}
	// The next attempt of the app then finds a prepared feed.
	d.prepare(podcast)
	if r.Context().Err() != nil {
		slog.Warn("private feed request ended before the feed was ready", "podcast", publicID(podcast), "waiting", reason, "action", "PodCairn goes on preparing the feed; retry in the podcast client")
		return
	}
	slog.Warn("private feed not delivered", "podcast", publicID(podcast), "reason", reason, "action", "retry in the podcast client later")
	rssUnavailable(w, reason)
}

// episodeAllowed reports whether an episode is listed in a complete feed, or why
// that is not known yet. dir holds its file. The caller holds the podcast.
func (d *rssDelivery) episodeAllowed(ctx context.Context, podcast string, dir *os.File, item rssFile, mode uint32) (allowed bool, reason string) {
	if feedChecksOf(ctx).unopened(item) {
		return true, ""
	}
	_, e := startingAgain(func() (_ struct{}, e error) {
		allowed, reason, e = d.episodeAllowedOnce(ctx, podcast, dir, item, mode)
		return struct{}{}, e
	})
	if e != nil {
		return false, "archive feed verification incomplete"
	}
	return allowed, reason
}

// episodeAllowedOnce checks an episode from opening its file on. Its only error
// is errFileChanged.
func (d *rssDelivery) episodeAllowedOnce(ctx context.Context, podcast string, dir *os.File, item rssFile, mode uint32) (allowed bool, reason string, _ error) {
	start, before := time.Now(), d.fromNow()
	f, e := d.openRSSFileAt(podcast, dir, item, mode)
	if errors.Is(e, errFileChanged) {
		return false, "", e
	}
	if e != nil {
		if d.rejectUnopened(verificationClassAudio, podcast, item, before, e) {
			return false, "", nil
		}
		return false, "archive feed unavailable", nil
	}
	defer f.close()
	d.trustStamp(f, item)
	if e = d.settled(f, d.verify(ctx, f, item.hash)); errors.Is(e, errFileChanged) {
		return false, "", e
	}
	d.rejectUnverified(verificationClassAudio, podcast, item.id, item.hash, item.size, f.change.found(), e)
	if refused(e) {
		return false, "", nil
	}
	if e != nil {
		// A deadline or failed verification is not permission to emit a
		// partial history. Successful digests and stable incomplete prefixes survive the retry.
		return false, "archive feed verification incomplete", nil
	}
	allowed, e = d.archiveProof(ctx, f, item)
	if e = d.settled(f, e); errors.Is(e, errFileChanged) {
		return false, "", e
	}
	if errors.Is(e, errCheckFault) {
		leftOutNow(ctx)
		return false, "", nil // a fault holds back only this recording
	}
	if e != nil {
		if errors.Is(e, errRSSProofIncomplete) {
			d.noteLongFeed(podcast)
		}
		return false, "archive feed qualification incomplete", nil
	}
	feedChecksOf(ctx).looked(item.id, "", start, f)
	return allowed, "", nil
}

// assembleFeed makes one attempt. It returns "" once a response was written,
// or why the feed is not complete yet, having written nothing. An attempt with
// admitted waits for the long assembly slot and tells whether it got it.
func (d *rssDelivery) assembleFeed(w http.ResponseWriter, r *http.Request, podcast string, cred rssCredential, admitted *bool) string {
	wait := admitted != nil
	ordinary, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	ctx := ordinary
	unlock, ok := sharePodcast(ctx, podcast)
	if !ok {
		return "archive busy"
	}
	defer unlock()
	switch d.checkGrant(ctx, podcast, cred) {
	case rssGrantDenied:
		d.denyGrant(w, cred)
		return ""
	case rssGrantBusy:
		return "archive busy"
	}
	long := false
	// Only authorized work can create a retry hint. The bounded cache is
	// advisory; it confers no authority or entitlement to the single slot.
	defer func() {
		if !long && errors.Is(ordinary.Err(), context.DeadlineExceeded) {
			d.noteLongFeed(podcast)
		}
	}()
	finishAssembly := unlock
	admitLong := func() bool {
		next, finish, ok := d.beginLongAssembly(r.Context(), podcast, unlock)
		if !ok {
			return false
		}
		// The slot owns cleanup from here; the deferred finish releases it.
		ctx, finishAssembly, long = next, finish, true
		if wait {
			*admitted = true
		}
		return true
	}
	defer func() {
		if long {
			finishAssembly()
		}
	}()
	// A hint reflects a previous cost, not a mandatory admission class.
	// If the slot is occupied, attempt the bounded ordinary path; warm
	// proofs may now fit. Never replace its deadline on failed admission.
	if wait || d.prefersLongFeed(podcast) {
		if !admitLong() && wait {
			return "archive feed waiting for another large feed"
		}
	}
	var meta PodcastMeta
	var folder string
	var large bool
	e := d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		if e := c.QueryRowContext(ctx, `SELECT p.folder_name FROM podcasts p WHERE p.podcast_id=? AND `+rssScopeSQL, podcast).Scan(&folder); e != nil {
			return e
		}
		var e error
		meta, e = catalogueMeta(ctx, c, podcast)
		if e != nil {
			return e
		}
		if e = c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e JOIN path_claims n ON n.podcast_id=e.podcast_id AND n.episode_id=e.episode_id AND n.reason='owned' WHERE e.podcast_id=? AND `+rssEpisodeSQL+` LIMIT 1 OFFSET ?)`, podcast, rssLargeEpisodeThreshold).Scan(&large); e != nil {
			return e
		}

		if !large {
			return c.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM companion_assets WHERE podcast_id=? AND state='retained' AND kind='transcript' LIMIT 1 OFFSET ?) OR EXISTS(SELECT 1 FROM private_locators WHERE podcast_id=? LIMIT 1 OFFSET ?)`, podcast, rssLargeCompanionThreshold, podcast, 4096).Scan(&large)
		}
		return nil
	})
	if e != nil {
		return "archive feed unavailable or exceeds limit"
	}
	dir, e := d.roots.openMediaDirectory(folder)
	if e != nil {
		return "archive unavailable"
	}
	defer dir.Close()
	if !large {
		for _, root := range []*os.File{dir, d.roots.media} {
			probe, e := openArchiveDir(anchorDir(root))
			if e != nil {
				return "archive unavailable"
			}
			names, e := probe.Readdirnames(rssLargeEpisodeThreshold + 1)
			probe.Close()
			if e != nil && e != io.EOF {
				return "archive unavailable"
			}
			if len(names) > rssLargeEpisodeThreshold {
				large = true
				break
			}
		}
	}
	// Cardinality, like an earlier cost hint, is not proof that the current
	// request needs long admission. If a rival holds the slot, keep the
	// original ordinary deadline and attempt a complete qualified response.
	if large && !long {
		admitLong()
	}

	if e = d.roots.catalogue.read(ctx, func(c *sql.Conn) error {
		return d.roots.catalogue.classify(ctx, c, podcast, &meta)
	}); e != nil {
		return "archive feed unavailable"
	}
	if e = checkFolderName(ctx, d.roots.media, folder); e != nil {
		return "archive unavailable"
	}
	snap, listed, e := d.listFolder(ctx, dir)
	if e != nil {
		return "archive unavailable"
	}
	defer snap.close()
	private := &privateOriginals{}
	defer private.close()

	companionContext := archiveProofContext(&meta)
	ctx, checks := d.withFeedChecks(ctx, podcast, &meta, companionContext, d.feedLook)
	base := cred.base(d.origin, podcast)
	title := podcastLabel(&meta)
	if titleWithheld(&meta) && d.limiter.logDue(podcast+"/title", 24*time.Hour) {
		noteWithheldTitle(podcast)
	}
	doc := rssDocument{Version: "2.0", PodcastNS: podcastNamespace, ITunes: "http://www.itunes.com/dtds/podcast-1.0.dtd", Channel: rssChannel{Title: title, Link: base + "/feed.xml", Block: "Yes"}}
	roles, rssGeneration, knownRoles, e := d.showArtwork(ctx, podcast, base, &meta, companionContext)
	if e != nil {
		if errors.Is(e, errRSSProofIncomplete) {
			d.noteLongFeed(podcast)
		}
		return "archive artwork qualification incomplete"
	}
	// Only explicitly observed roles can name show artwork. The management
	// JPEG sidecar has no publisher-role provenance and is not an RSS resource.
	if roles["rss"] != "" {
		doc.Channel.Image = &rssImage{URL: roles["rss"], Title: title, Link: base + "/feed.xml"}
	}
	if roles["itunes"] != "" {
		doc.Channel.ITunesImage = &rssAssetImage{Href: roles["itunes"]}
	}
	if roles["media"] != "" {
		doc.Channel.MediaImage = &rssThumbnail{URL: roles["media"]}
	}
	extra, e := d.supplements(ctx, podcast, base, []string{""}, &meta, companionContext)
	if e != nil {
		if errors.Is(e, errRSSProofIncomplete) {
			d.noteLongFeed(podcast)
		}
		return "archive companion qualification incomplete"
	}
	var showState companionRSSState
	e = visitCompanionRSSRefs(ctx, d.roots.catalogue, podcast, []string{""}, func(page []companionRSSRow) error {
		for _, row := range page {
			if row.ref.kind != "notes" {
				continue
			}
			if e := d.emitCompanionRSS(ctx, podcast, base, "", row.ref, &showState, &meta, companionContext, nil, func(a companionRSSRef, p companionProof) error {
				if a.kind == "notes" && a.role != "metadata" {
					p.excerpt = presentNoteImages(p.excerpt, base, a.id, extra[""].linkedImages())
				}
				if a.kind == "notes" && p.excerpt != "" && !meta.MetadataContextRestricted {
					switch a.role {
					case "summary":
						doc.Channel.Summary = p.excerpt
					case "encoded":
						doc.Channel.Encoded = p.excerpt
					case "metadata":
						doc.Channel.PublisherMetadata = p.excerpt
						if knownRoles && a.generation == rssGeneration {
							applyPublisherImage(p.excerpt, doc.Channel.Image)
						}
					default:
						doc.Channel.Description = p.excerpt
					}
				}
				return nil
			}); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		if errors.Is(e, errRSSProofIncomplete) {
			d.noteLongFeed(podcast)
		}
		return "archive companion qualification incomplete"
	}
	doc.Channel.supplements = extra[""]
	spool := &rssSpool{ctx: ctx, dir: d.roots.private}
	defer spool.close()
	if _, e = spool.Write([]byte(xml.Header)); e != nil {
		return "archive feed unavailable"
	}
	enc := xml.NewEncoder(spool)
	if e = beginRSSDocument(enc, doc); e != nil {
		return "archive feed unavailable"
	}
	batch := make([]rssFile, 0, rssEpisodeBatch)
	flush := func() error {
		e := d.encodeRSSBatch(ctx, enc, podcast, base, batch, &meta, companionContext)
		batch = batch[:0]
		return e
	}
	after := uint32(0)
	for {
		files, e := d.rssFilePage(ctx, podcast, folder, &meta, companionContext, after)
		if e != nil {
			return "archive feed unavailable"
		}
		if len(files) == 0 {
			break
		}
		after = files[len(files)-1].ordinal
		for _, item := range files {
			if ctx.Err() != nil {
				return "archive feed unavailable"
			}
			dir, snap, at, mode := dir, snap, listed, d.roots.permissions.fileMode(false)
			if item.copy != nil {
				if e := private.open(ctx, d, podcast); e != nil {
					if d.rejectUnopened(verificationClassAudio, podcast, item, private.listed, e) {
						continue // the others are in an ordinary folder
					}
					return "archive unavailable"
				}
				dir, snap, at, mode = private.dir, private.names, private.listed, privateFileMode
			}
			n, e := snap.stemCount(ctx, claimStem(item.name))
			if e != nil {
				return "archive feed unavailable"
			}
			if n == 0 {
				d.rejectFile(verificationClassAudio, podcast, item.id, item.hash, item.size, at, 1)
			}
			if n != 1 {
				continue
			}
			allowed, reason := d.episodeAllowed(ctx, podcast, dir, item, mode)
			if reason != "" {
				return reason
			}
			if !allowed {
				continue
			}
			batch = append(batch, item)
			if len(batch) == rssEpisodeBatch {
				if e = flush(); e != nil {
					if errors.Is(e, errRSSProofIncomplete) {
						d.noteLongFeed(podcast)
					}
					return "archive companion qualification incomplete"
				}
			}
		}
	}
	if e = flush(); e != nil {
		if errors.Is(e, errRSSProofIncomplete) {
			d.noteLongFeed(podcast)
		}
		return "archive companion qualification incomplete"
	}
	// Reopen the anchored name after all proof batches, not just the
	// original descriptor: a replaced folder must not admit a stale feed.
	current, e := d.roots.openMediaDirectory(folder)
	if e != nil {
		return "archive feed unavailable"
	}
	stable := snap.stable(dir) && snap.stable(current) && private.stable()
	current.Close()
	if !stable || checkFolderName(ctx, d.roots.media, folder) != nil {
		return "archive feed unavailable"
	}
	if e = endRSSDocument(enc); e != nil || ctx.Err() != nil {
		return "archive feed unavailable or exceeds response budget"
	}
	body, e := spool.reader()
	if e != nil {
		return "archive feed unavailable"
	}
	// Grant and all catalogue/ownership evidence were checked under the
	// podcast lock. The response is now complete and immutable. Release the
	// lock before transfer, just as for admitted media streams.
	if spool.file != nil && r.Method != http.MethodHead {
		if !d.admitStream(w) {
			return ""
		}
		defer d.releaseStream()
	}
	if !d.authorize(w, ctx, podcast, cred) {
		return ""
	}
	if !long {
		d.clearLongFeedHint(podcast)
	}
	finishAssembly()
	if checks != nil && checks.unseen {
		d.prepare(podcast)
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.FormatInt(spool.size, 10))
	if r.Method != http.MethodHead {
		sw := &rssStreamWriter{ResponseWriter: w, controller: http.NewResponseController(w), ctx: r.Context()}
		if sw.deadline() != nil {
			return ""
		}
		_, _ = io.CopyBuffer(sw, body, make([]byte, 64<<10))
	}
	return ""
}
