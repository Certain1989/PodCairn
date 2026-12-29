package podcairn

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"
)

const reconciliationWitnessLimit = 8

// A plan is derived from one bounded publisher representation and the current
// catalogue, never from all-against-all metadata comparison. It has no write
// authority. Only the exact unambiguous set may be explicitly confirmed.
type reconciliationEntry struct {
	key, kind, value, reason, episode, evidence string
	observation                                 catalogueObservation
	candidateIDs                                []string
	targetRevision                              string
	overflow, locatorOverlap                    bool
	variants                                    []catalogueObservation
}
type reconciliationPlan struct {
	entries                              map[string]reconciliationEntry
	claimed                              int
	order                                []string
	known, newCount, ambiguous, proposed int
	bulk                                 bool
}

type reconciliationWitness struct {
	id, title, firstLocator, currentLocator string
	phase, finalHash                        string
	finalSize                               int64
	date                                    publicationDate
	length                                  int64
	linkedLocator                           bool
}

func reconciliationKey(ep EpisodeEntry) (kind, value string) {
	if ep.IdentityKind == "guid" {
		return "guid", ep.GUID
	}
	return "locator", ep.EnclosureURL
}

// Each branch uses an exact, subscription-scoped index, with an explicit
// overflow sentinel. A nonunique witness is not a first/last-wins candidate.
const reconciliationWitnessSeek = `SELECT e.episode_id,e.first_title,coalesce(e.exact_locator,''),coalesce(e.current_locator,''),e.first_published,e.first_published_subms,coalesce(e.advisory_length,0),e.phase,coalesce(e.final_sha256,''),coalesce(e.final_size,0),EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=e.podcast_id AND l.episode_id=e.episode_id AND l.locator=?2) FROM (
	SELECT episode_id FROM (SELECT episode_id FROM episodes WHERE podcast_id=?1 AND exact_locator=?2 LIMIT 9)
	UNION SELECT episode_id FROM (SELECT episode_id FROM episodes WHERE podcast_id=?1 AND current_locator=?2 LIMIT 9)
	UNION SELECT episode_id FROM (SELECT DISTINCT episode_id FROM publisher_identity_links WHERE podcast_id=?1 AND locator=?2 LIMIT 9)
	UNION SELECT episode_id FROM (SELECT episode_id FROM episodes WHERE podcast_id=?1 AND first_published=?3 AND first_published_subms=?4 AND first_title=?5 LIMIT 9)
	) candidates CROSS JOIN episodes e ON candidates.episode_id=e.episode_id WHERE e.podcast_id=?1 LIMIT 9`

func reconciliationWitnesses(ctx context.Context, seek *sql.Stmt, podcast string, ep EpisodeEntry) ([]reconciliationWitness, bool, error) {
	rows, err := seek.QueryContext(ctx, podcast, ep.EnclosureURL, dbTime(ep.PubDate), dbSubms(ep.PubDate), ep.Title)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var witnesses []reconciliationWitness
	for rows.Next() {
		var w reconciliationWitness
		if err = rows.Scan(&w.id, &w.title, &w.firstLocator, &w.currentLocator, &w.date.ms, &w.date.subms, &w.length, &w.phase, &w.finalHash, &w.finalSize, &w.linkedLocator); err != nil {
			return nil, false, err
		}
		witnesses = append(witnesses, w)
	}
	return witnesses, len(witnesses) > reconciliationWitnessLimit, rows.Err()
}

func exactLocatorWitness(w reconciliationWitness, ep EpisodeEntry) bool {
	return ep.EnclosureURL == w.firstLocator || ep.EnclosureURL == w.currentLocator || w.linkedLocator
}

func witnessEvidence(w reconciliationWitness, ep EpisodeEntry) string {
	if ep.Title == "" || ep.Title != w.title || ep.PubDate.IsZero() || !ep.PubDate.Equal(w.date.Time()) || !validNewLocator(ep.EnclosureURL) || w.length > 0 && ep.EnclosureLength > 0 && w.length != ep.EnclosureLength {
		return ""
	}
	if exactLocatorWitness(w, ep) {
		return "exact-locator"
	}
	if w.length > 0 && ep.EnclosureLength == w.length {
		return "migration-metadata"
	}
	return ""
}

func planPublisherReconciliation(ctx context.Context, q reconciliationQuery, podcast string, p feedControl, groups map[string][]catalogueObservation, order []string, matches map[string][]matchedEpisode, claims map[string]int, latest time.Time) (reconciliationPlan, error) {
	plan := reconciliationPlan{entries: make(map[string]reconciliationEntry), claimed: len(claims)}
	// The empty-history case is proved by scoped indexed queries, not inferred
	// from the source generation or the absence of matches in this feed.
	var hasEpisodes, hasDeferrals bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=?1), EXISTS(SELECT 1 FROM publisher_deferrals WHERE podcast_id=?1)`, podcast).Scan(&hasEpisodes, &hasDeferrals); err != nil {
		return plan, err
	}
	var witnessSeek, deferredSeek, witnessHistory *sql.Stmt
	defer func() {
		for _, stmt := range []*sql.Stmt{witnessSeek, deferredSeek, witnessHistory} {
			if stmt != nil {
				_ = stmt.Close()
			}
		}
	}()
	candidateClaims := make(map[string]int)
	var unmatched []reconciliationEntry
	migrationPairs := 0
	overflowLocators := make(map[string]bool)
	overflowMetadata := make(map[string]bool)
	for _, key := range order {
		variants := groups[key]
		if found := matches[key]; len(found) > 0 {
			if len(found) == 1 && len(variants) == 1 && claims[found[0].id] == 1 && validNewLocator(variants[0].ep.EnclosureURL) && corroborateCatalogue(found[0], variants[0].ep, p.source) {
				plan.known++
			} else {
				plan.ambiguous++
			}
			continue
		}
		v := variants[0]
		ep := v.ep
		kind, value := reconciliationKey(ep)
		if value == "" || !validNewLocator(ep.EnclosureURL) {
			plan.ambiguous++
			continue
		}
		if !hasEpisodes && !hasDeferrals {
			if len(variants) == 1 {
				plan.newCount++
			} else {
				plan.ambiguous++
			}
			continue
		}
		entry := reconciliationEntry{key: key, kind: kind, value: value, observation: v, variants: variants}
		var existing bool
		if hasDeferrals {
			if deferredSeek == nil {
				var err error
				deferredSeek, err = q.PrepareContext(ctx, `SELECT EXISTS(SELECT 1 FROM publisher_deferrals WHERE podcast_id=? AND kind=? AND value=?)`)
				if err != nil {
					return plan, err
				}
			}
			if err := deferredSeek.QueryRowContext(ctx, podcast, kind, value).Scan(&existing); err != nil {
				return plan, err
			}
		}
		var firstWitnesses []reconciliationWitness
		seenCandidates := map[string]bool{}
		for i, variant := range variants {
			if !validNewLocator(variant.ep.EnclosureURL) {
				continue
			}
			if !hasEpisodes {
				continue
			}
			if witnessSeek == nil {
				var err error
				witnessSeek, err = q.PrepareContext(ctx, reconciliationWitnessSeek)
				if err != nil {
					return plan, err
				}
			}
			witnesses, overflow, err := reconciliationWitnesses(ctx, witnessSeek, podcast, variant.ep)
			if err != nil {
				return plan, err
			}
			entry.overflow = entry.overflow || overflow
			if overflow {
				overflowLocators[variant.ep.EnclosureURL] = true
				overflowMetadata[reconciliationMetadataKey(variant.ep.Title, variant.ep.PubDate)] = true
			}
			if i == 0 {
				firstWitnesses = witnesses
			}
			for _, w := range witnesses {
				// Exact locator overlap is acquisition-risk evidence even when
				// descriptive metadata contradicts equivalence. Retain the witness;
				// witnessEvidence alone determines whether mapping is supported.
				if !seenCandidates[w.id] {
					seenCandidates[w.id] = true
					entry.candidateIDs = append(entry.candidateIDs, w.id)
					candidateClaims[w.id]++
				}
			}
		}
		if len(firstWitnesses) == 1 && len(entry.candidateIDs) == 1 && len(variants) == 1 && !entry.overflow {
			entry.episode = firstWitnesses[0].id
			entry.locatorOverlap = exactLocatorWitness(firstWitnesses[0], ep)
			entry.evidence = witnessEvidence(firstWitnesses[0], ep)
			w := firstWitnesses[0]
			proof, _ := json.Marshal(struct {
				Phase, Hash, Locator string
				Size, Length         int64
			}{w.phase, w.finalHash, w.currentLocator, w.finalSize, w.length})
			entry.targetRevision = catalogueDigest(proof)
			if entry.evidence != "" && existing {
				if witnessHistory == nil {
					var err error
					witnessHistory, err = q.PrepareContext(ctx, `SELECT locator,title,published,published_subms,coalesce(advisory_length,0) FROM publisher_deferral_witnesses WHERE podcast_id=? AND kind=? AND value=? LIMIT 9`)
					if err != nil {
						return plan, err
					}
				}
				agrees, err := deferredEvidenceAgrees(ctx, witnessHistory, podcast, entry, ep)
				if err != nil {
					return plan, err
				}
				if !agrees {
					entry.evidence = ""
				}
			}
		}
		if len(entry.candidateIDs) > 0 || existing {
			entry.reason = "ambiguous"
		}
		unmatched = append(unmatched, entry)
	}
	if len(overflowLocators) > 0 {
		for i := range unmatched {
			entry := &unmatched[i]
			if entry.evidence == "" && !entry.locatorOverlap {
				continue
			}
			competes, err := overflowCompetes(ctx, q, podcast, entry.episode, overflowLocators, overflowMetadata)
			if err != nil {
				return plan, err
			}
			if competes {
				entry.locatorOverlap = false
				entry.evidence = ""
			}
		}
	}
	// Three distinct unclaimed, noncompeting pairs provide migration context.
	// Exact historical/current locator overlap may demonstrate turnover risk
	// even when descriptive evidence contradicts mapping. It never grants
	// equivalence: each proposed mapping still requires witnessEvidence.
	// A lone resemblance cannot establish bulk turnover; its own unresolved
	// witness remains deferred without holding unrelated new recordings.
	for _, entry := range unmatched {
		if (entry.evidence != "" || entry.locatorOverlap) && claims[entry.episode] == 0 && candidateClaims[entry.episode] == 1 {
			migrationPairs++
		}
	}
	plan.bulk = migrationPairs >= 3
	// A large identity turnover on explicit source rotation is migration
	// evidence even if all descriptive witnesses changed. It cannot prove
	// equivalence. Historically dated unmatched items remain exceptions.
	if !p.acceptedSource.Valid && p.source > 0 && len(unmatched) >= 10 && len(unmatched)*2 >= len(order) && !latest.IsZero() {
		plan.bulk = true
	}
	for _, entry := range unmatched {
		ep := entry.observation.ep
		if entry.evidence != "" && claims[entry.episode] == 0 && candidateClaims[entry.episode] == 1 && (entry.evidence == "exact-locator" || plan.bulk) {
			entry.reason = "candidate"
		} else if entry.reason == "" && plan.bulk && (ep.PubDate.IsZero() || !latest.IsZero() && !ep.PubDate.After(latest)) {
			entry.reason = "bulk-history"
		}
		if entry.reason == "" {
			if len(entry.variants) > 1 {
				plan.ambiguous++
				continue
			}
			plan.newCount++
			continue
		}
		if entry.reason == "candidate" {
			plan.proposed++
		} else {
			plan.ambiguous++
			entry.episode = ""
			entry.evidence = ""
		}
		plan.entries[entry.key] = entry
		plan.order = append(plan.order, entry.key)
	}
	return plan, nil
}

func reconciliationMetadataKey(title string, date time.Time) string {
	return title + "\x00" + date.UTC().Format(time.RFC3339Nano)
}

// A truncated candidate seek cannot establish one-to-one uniqueness for a
// target which may occur beyond the returned prefix. Inspect that particular
// target's witnesses; an unusually long alias history is an explicit exception.
func overflowCompetes(ctx context.Context, q catalogueQuery, podcast, episode string, locators, metadata map[string]bool) (bool, error) {
	var title, first, current string
	var date publicationDate
	if err := q.QueryRowContext(ctx, `SELECT first_title,coalesce(exact_locator,''),coalesce(current_locator,''),first_published,first_published_subms FROM episodes WHERE podcast_id=? AND episode_id=?`, podcast, episode).Scan(&title, &first, &current, &date.ms, &date.subms); err != nil {
		return false, err
	}
	if locators[first] || locators[current] || metadata[reconciliationMetadataKey(title, date.Time())] {
		return true, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT locator FROM publisher_identity_links WHERE podcast_id=? AND episode_id=? LIMIT 9`, podcast, episode)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var locator string
		if err = rows.Scan(&locator); err != nil {
			return false, err
		}
		n++
		if n > 8 || locators[locator] {
			return true, nil
		}
	}
	return false, rows.Err()
}

func deferredEvidenceAgrees(ctx context.Context, q *sql.Stmt, podcast string, entry reconciliationEntry, ep EpisodeEntry) (bool, error) {
	rows, err := q.QueryContext(ctx, podcast, entry.kind, entry.value)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	described := map[string]bool{}
	for rows.Next() {
		var old EpisodeEntry
		var date publicationDate
		if err = rows.Scan(&old.EnclosureURL, &old.Title, &date.ms, &date.subms, &old.EnclosureLength); err != nil {
			return false, err
		}
		old.PubDate = date.Time()
		n++
		if n > 8 || conflictingIndependentEvidence(old, ep) || ((old.Title == "" || old.PubDate.IsZero()) && old.EnclosureURL != ep.EnclosureURL) {
			return false, nil
		}
		described[witnessDescription(old.Title, date, old.EnclosureLength)] = true
	}
	// A full set of different descriptions may leave out a further one.
	return n > 0 && len(described) < reconciliationWitnessLimit, rows.Err()
}

func witnessDescription(title string, date publicationDate, length int64) string {
	b, _ := json.Marshal([]any{title, date.ms, date.subms, length})
	return string(b)
}

// Store only distinct evidence, not a poll journal. The limit concerns this
// entry alone: it stays undecided and the rest of the feed is accepted.
func retainPublisherDeferral(ctx context.Context, tx feedMutationQuery, podcast string, source, generation int64, entry reconciliationEntry) error {
	ep := entry.observation.ep
	if _, err := tx.ExecContext(ctx, `INSERT INTO publisher_deferrals(podcast_id,kind,value,source_generation,generation,reason) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, podcast, entry.kind, entry.value, source, generation, entry.reason); err != nil {
		return err
	}
	witness, err := json.Marshal(struct {
		Locator, Title string
		Date           time.Time
		Length         int64
	}{ep.EnclosureURL, ep.Title, ep.PubDate, ep.EnclosureLength})
	if err != nil {
		return err
	}
	digest := catalogueDigest(witness)
	var count int
	var exists bool
	if err = scanCatalogueRow(ctx, tx, `SELECT count(*),coalesce(max(digest=?),0) FROM publisher_deferral_witnesses WHERE podcast_id=? AND kind=? AND value=?`, []any{digest, podcast, entry.kind, entry.value}, &count, &exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	if count >= reconciliationWitnessLimit {
		room, err := makeWitnessRoom(ctx, tx, podcast, entry, ep)
		if err != nil || !room {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO publisher_deferral_witnesses(podcast_id,kind,value,digest,locator,title,published,published_subms,advisory_length) VALUES(?,?,?,?,?,?,?,?,?)`, podcast, entry.kind, entry.value, digest, ep.EnclosureURL, ep.Title, dbTime(ep.PubDate), dbSubms(ep.PubDate), dbPositive(ep.EnclosureLength))
	return err
}

// At the limit a further address for the same title, date and length says
// nothing new, unless an episode has it. Of several addresses with one
// description, one gives way to evidence that does say something new. When
// every description differs, the entry stays ambiguous for good.
func makeWitnessRoom(ctx context.Context, tx feedMutationQuery, podcast string, entry reconciliationEntry, ep EpisodeEntry) (bool, error) {
	owned := func(locator string) (known bool, err error) {
		err = scanCatalogueRow(ctx, tx, `SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id=?1 AND exact_locator=?2) OR EXISTS(SELECT 1 FROM episodes WHERE podcast_id=?1 AND current_locator=?2) OR EXISTS(SELECT 1 FROM publisher_identity_links WHERE podcast_id=?1 AND locator=?2)`, []any{podcast, locator}, &known)
		return known, err
	}
	type stored struct{ digest, locator, description string }
	var held []stored
	described := map[string]int{}
	rows, err := tx.QueryContext(ctx, `SELECT digest,locator,title,published,published_subms,coalesce(advisory_length,0) FROM publisher_deferral_witnesses WHERE podcast_id=? AND kind=? AND value=? ORDER BY digest`, podcast, entry.kind, entry.value)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var w stored
		var title string
		var date publicationDate
		var length int64
		if err = rows.Scan(&w.digest, &w.locator, &title, &date.ms, &date.subms, &length); err != nil {
			return false, err
		}
		w.description = witnessDescription(title, date, length)
		described[w.description]++
		held = append(held, w)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	date := publicationDate{subms: dbSubms(ep.PubDate)}
	date.ms.Int64, date.ms.Valid = dbTime(ep.PubDate).(int64)
	news := described[witnessDescription(ep.Title, date, max(ep.EnclosureLength, 0))] == 0
	if !news {
		known, err := owned(ep.EnclosureURL)
		if err != nil || !known {
			return false, err
		}
	}
	victim := ""
	for _, w := range held {
		if described[w.description] < 2 {
			continue
		}
		known, err := owned(w.locator)
		if err != nil {
			return false, err
		}
		if !known {
			victim = w.digest
			break
		}
		if news && victim == "" {
			victim = w.digest
		}
	}
	if victim == "" {
		return false, nil
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM publisher_deferral_witnesses WHERE podcast_id=? AND kind=? AND value=? AND digest=?`, podcast, entry.kind, entry.value, victim)
	return err == nil, err
}

// The current exact identity, when independently accepted, still has ordinary
// authority. An absent historical pending item with a matching deferred
// witness must not start work from the previous representation.
func publisherWorkEligibilitySQL(e string) string {
	return `(` + e + `.availability='present' OR (NOT EXISTS(SELECT 1 FROM publisher_deferral_witnesses w WHERE w.podcast_id=` + e + `.podcast_id AND w.locator=` + e + `.exact_locator) AND NOT EXISTS(SELECT 1 FROM publisher_deferral_witnesses w WHERE w.podcast_id=` + e + `.podcast_id AND w.locator=` + e + `.current_locator) AND NOT EXISTS(SELECT 1 FROM publisher_deferral_witnesses w WHERE w.podcast_id=` + e + `.podcast_id AND w.published=` + e + `.first_published AND w.published_subms=` + e + `.first_published_subms AND w.title=` + e + `.first_title) AND NOT EXISTS(SELECT 1 FROM publisher_identity_links l JOIN publisher_deferral_witnesses w ON w.podcast_id=l.podcast_id AND w.locator=l.locator WHERE l.podcast_id=` + e + `.podcast_id AND l.episode_id=` + e + `.episode_id) AND NOT EXISTS(SELECT 1 FROM publisher_deferrals d WHERE d.podcast_id=` + e + `.podcast_id AND d.reason='bulk-history')))`
}

// Bind the operator-visible candidate set to exact identities, evidence and
// recording IDs. The representation digest separately binds all raw items.
func reconciliationDigest(plan reconciliationPlan) string {
	type mapping struct {
		Kind, Value, Reason, Episode, Evidence, Revision string
		Candidates                                       []string
		Overflow                                         bool
	}
	keys := append([]string(nil), plan.order...)
	sort.Strings(keys)
	out := make([]mapping, 0, len(keys))
	for _, k := range keys {
		v := plan.entries[k]
		ids := append([]string(nil), v.candidateIDs...)
		sort.Strings(ids)
		out = append(out, mapping{v.kind, v.value, v.reason, v.episode, v.evidence, v.targetRevision, ids, v.overflow})
	}
	b, _ := json.Marshal(struct {
		Mappings                        []mapping
		Known, New, Ambiguous, Proposed int
		Bulk                            bool
	}{out, plan.known, plan.newCount, plan.ambiguous, plan.proposed, plan.bulk})
	return catalogueDigest(b)
}

// A confirmation is tied to the exact original scope, fresh publisher
// representation and recomputed proposal. It grants no media byte proof.
var errStaleReconciliation = errors.New("publisher reconciliation changed; preview again")

type reconciliationConfirmation struct {
	original, snapshot, proposal string
	token                        string // exclusive offline confirmation only; checked inside the transaction
	source, generation           int64
	mappings, distinctAll        bool
	distinct                     map[string]bool // opaque identity-key digests, never submitted locators
}

func reconciliationEntryID(entry reconciliationEntry) string {
	return catalogueDigest([]byte(entry.kind + "\x00" + entry.value))
}

func distinctEligible(entry reconciliationEntry) bool {
	return len(entry.variants) == 1 && validNewLocator(entry.observation.ep.EnclosureURL) && (entry.kind == "guid" || !entry.observation.ep.PubDate.IsZero() && entry.observation.ep.Title != "")
}

func reconciliationToken(podcast string, c reconciliationConfirmation, scope feedScope, snapshot, proposal string) string {
	// Every member has a fixed JSON-representable type.
	proof, _ := json.Marshal([]any{podcast, c.source, c.generation, c.original, scope.requested, scope.effective, snapshot, proposal})
	return catalogueDigest(proof)
}

func applyPublisherConfirmation(ctx context.Context, tx *sql.Tx, podcast string, p feedControl, scope feedScope, snapshot string, plan *reconciliationPlan, matches map[string][]matchedEpisode, c *reconciliationConfirmation) (map[string]bool, error) {
	proposal := reconciliationDigest(*plan)
	if c.token != "" {
		if c.token != reconciliationToken(podcast, *c, scope, snapshot, proposal) {
			return nil, errStaleReconciliation
		}
	} else if c.snapshot != snapshot || c.proposal != proposal {
		return nil, errStaleReconciliation
	}
	var remove, insert *sql.Stmt
	seeks := map[string]*sql.Stmt{}
	defer func() {
		for _, stmt := range []*sql.Stmt{remove, insert} {
			if stmt != nil {
				_ = stmt.Close()
			}
		}
		for _, stmt := range seeks {
			_ = stmt.Close()
		}
	}()
	distinct := map[string]bool{}
	seenSelections := 0
	for _, key := range plan.order {
		entry := plan.entries[key]
		selected := c.distinct[reconciliationEntryID(entry)]
		if selected {
			seenSelections++
		}
		chooseDistinct := selected || c.distinctAll && entry.reason != "candidate" && distinctEligible(entry)
		chooseMapping := c.mappings && entry.reason == "candidate" && !chooseDistinct
		if !chooseDistinct && !chooseMapping {
			continue
		}
		if !distinctEligible(entry) {
			return nil, errStaleReconciliation
		}
		if remove == nil {
			var err error
			remove, err = tx.PrepareContext(ctx, `DELETE FROM publisher_deferrals WHERE podcast_id=? AND kind=? AND value=?`)
			if err != nil {
				return nil, err
			}
		}
		if _, err := remove.ExecContext(ctx, podcast, entry.kind, entry.value); err != nil {
			return nil, err
		}
		if chooseDistinct {
			distinct[key] = true
		} else {
			raw, err := json.Marshal(entry.observation.item)
			if err != nil {
				return nil, err
			}
			ep := entry.observation.ep
			if insert == nil {
				insert, err = tx.PrepareContext(ctx, `INSERT INTO publisher_identity_links(podcast_id,episode_id,kind,value,source_generation,generation,snapshot_sha256,locator,evidence,item_sha256,advisory_length,confirmed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`)
				if err != nil {
					return nil, err
				}
			}
			if _, err = insert.ExecContext(ctx, podcast, entry.episode, entry.kind, entry.value, p.source, p.generation+1, snapshot, ep.EnclosureURL, entry.evidence, catalogueDigest(raw), dbPositive(ep.EnclosureLength), time.Now().UnixMilli()); err != nil {
				return nil, err
			}
			kind, value := reconciliationKey(ep)
			seek := seeks[kind]
			if seek == nil {
				seek, err = tx.PrepareContext(ctx, feedIdentitySeek(kind))
				if err != nil {
					return nil, err
				}
				seeks[kind] = seek
			}
			found, err := scanFeedIdentity(seek.QueryContext(ctx, podcast, value, kind))
			if err != nil {
				return nil, err
			}
			if len(found) != 1 || found[0].id != entry.episode || !found[0].confirmed || !corroborateCatalogue(found[0], ep, p.source) {
				return nil, errStaleReconciliation
			}
			matches[key] = found
		}
		delete(plan.entries, key)
	}
	if seenSelections != len(c.distinct) {
		return nil, errStaleReconciliation
	}
	return distinct, nil
}

// Prepare a read-only proposal for an explicitly selected source. The same
// plan is recomputed inside the checked commit after a fresh validated fetch.
func publisherReconciliationPlan(ctx context.Context, q reconciliationQuery, podcast string, p feedControl, scope feedScope, feed *RSSFeed) (reconciliationPlan, string, error) {
	groups, order, hash, err := validatedFeedObservations(feed)
	if err != nil {
		return reconciliationPlan{}, "", err
	}
	if p.locator != scope.requested {
		if p.source == math.MaxInt64 || p.generation >= math.MaxInt64-1 {
			return reconciliationPlan{}, "", errStaleReconciliation
		}
		p.source++
		p.generation++
		p.locator = scope.requested
		p.acceptedSource = sql.NullInt64{}
		p.acceptedGeneration = sql.NullInt64{}
	}
	if p.held != "" || p.filters.Retired || p.source != scope.source || p.generation != scope.generation || p.locator != scope.requested || p.generation == math.MaxInt64 {
		return reconciliationPlan{}, "", errStaleReconciliation
	}
	var latest publicationDate
	if err = q.QueryRowContext(ctx, `SELECT first_published,first_published_subms FROM episodes WHERE podcast_id=? AND ordinal IS NOT NULL AND first_published IS NOT NULL ORDER BY first_published DESC,first_published_subms DESC LIMIT 1`, podcast).Scan(&latest.ms, &latest.subms); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return reconciliationPlan{}, "", err
	}
	matches, claims, err := currentPublisherMatches(ctx, q, podcast, groups, order)
	if err != nil {
		return reconciliationPlan{}, "", err
	}
	plan, err := planPublisherReconciliation(ctx, q, podcast, p, groups, order, matches, claims, latest.Time())
	return plan, hash, err
}
