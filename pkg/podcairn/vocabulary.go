package podcairn

import "strings"

// Words that grow with the product live here, not in the schema. The
// catalogue constrains such a column only to a bounded token, so supporting a
// further audio format, companion kind or receiver needs no schema change. Each
// list below becomes a catalogue invariant: a transaction that stores an
// unlisted word is rolled back, and an archive holding one is not opened.
//
// State machines, verification states and address privacy roles are different:
// code must handle every such state, so those stay constrained in the schema.
type catalogueWords struct {
	table, column, anchor string
	domain                invariantDomain
	words                 []string
	// where narrows the rows; empty covers every row of the table.
	where string
	since int
}

const (
	artworkKind    = "artwork"
	chapterArtKind = "chapter-art"
	chaptersKind   = "chapters"
	transcriptKind = "transcript"
	notesKind      = "notes"
	audioKind      = "audio"
)

// companionKinds lists what a companion asset can be. Notes are kept inline
// and never declared as an address.
var declaredCompanionKinds = []string{artworkKind, chaptersKind, transcriptKind, chapterArtKind, noteImageKind, audioKind, wavPackCorrectionKind}
var companionKinds = append([]string{notesKind}, declaredCompanionKinds...)

// pictureKind says that companions of this kind are single pictures.
func pictureKind(kind string) bool {
	return kind == artworkKind || kind == chapterArtKind || kind == noteImageKind
}

var showArtworkRoles = []string{"rss", "itunes", "media"}
var episodeArtworkRoles = []string{"itunes", "media"}

var showSupplementRoles = []string{imageRole, personRole, noteImageRole, trailerRole}
var episodeSupplementRoles = []string{imageRole, personRole, noteImageRole, alternateRole, replacementRole}

var mediaRestrictionReasons = []string{"interrupted-context", "locator-capacity", "locator-unqualified"}

var protectedReasons = []string{"unqualified-media", "unqualified-media-metadata", "unqualified-embedded-artwork", "unqualified-media-codec", "unqualified-media-disclosure", "media-inspection-limit", unprovenTransferReason}

// unprovenTransferReason: the audio passed every check, but neither the server
// nor the feed said how long it is.
const unprovenTransferReason = "unproven-transfer"

var retryOperations = []string{"feed", "media", "cover", "server"}

var catalogueBackupResults = []string{"never", "running", "success", "retention-incomplete", "insufficient-space", "unsafe-mount", "interrupted", "snapshot-unverified"}

var notificationFailures = []string{"invalid-configuration", "invalid-event", "destination-denied", "cancelled", "timeout", "tls-rejected", "connection-failed", "response-incomplete", "authentication-rejected", "rate-limited", "redirect-rejected", "receiver-failed", "request-rejected"}
var notificationTestResults = append([]string{"pending", "accepted", "interrupted", "superseded"}, notificationFailures...)
var archiveNotificationRules = []string{"storage", "scheduler", "verification", "snapshot", summaryRule}
var podcastNotificationRules = []string{"feed", "identity", "media", "cover", "companion", "repair", "integrity", decisionRule, quietRule}

var transcriptMIMEs = []string{"text/plain", "text/vtt", "text/srt", "application/x-subrip", "text/html", "application/xhtml+xml", "application/json", "application/json+transcript"}

func catalogueVocabulary() []catalogueWords {
	return []catalogueWords{
		{table: "podcasts", column: "audio_format", anchor: "podcast_id", domain: podcastDomain, words: audioFormats},
		{table: "media_context_restrictions", column: "reason", words: mediaRestrictionReasons},
		{table: "protected_originals", column: "reason", anchor: "episode_id", domain: episodeDomain, words: protectedReasons},
		{table: "media_findings", column: "finding", anchor: "episode_id", domain: episodeDomain, words: mediaFindings, since: 37},
		{table: "delivery_copies", column: "outcome", anchor: "episode_id", domain: episodeDomain, words: copyOutcomes, since: 37},
		{table: "upstream_retry", column: "operation", words: retryOperations},
		{table: "companion_assets", column: "kind", anchor: "asset_id", domain: assetDomain, words: companionKinds},
		{table: "companion_declarations", column: "kind", anchor: "podcast_id", domain: podcastDomain, words: declaredCompanionKinds},
		{table: "artwork_roles", column: "role", anchor: "podcast_id", domain: podcastDomain, words: showArtworkRoles, where: "episode_key=''"},
		{table: "artwork_roles", column: "role", anchor: "podcast_id", domain: podcastDomain, words: episodeArtworkRoles, where: "episode_key!=''"},
		{table: "supplement_roles", column: "role", anchor: "podcast_id", domain: podcastDomain, words: showSupplementRoles, where: "episode_key=''"},
		{table: "supplement_roles", column: "role", anchor: "podcast_id", domain: podcastDomain, words: episodeSupplementRoles, where: "episode_key!=''"},
		{table: "catalogue_backup_policy", column: "result", words: catalogueBackupResults},
		{table: "catalogue_backup_policy", column: "scheduled_result", words: catalogueBackupResults},
		{table: "notification_settings", column: "failure", words: notificationFailures},
		{table: "notification_settings", column: "test_result", words: notificationTestResults},
		{table: "acknowledged_problems", column: "kind", anchor: "podcast_id", domain: podcastDomain, words: problemKinds, since: 39},
		{table: "server_answers", column: "kind", anchor: "podcast_id", domain: podcastDomain, words: answerKinds, since: 39},
		{table: "notification_incidents", column: "rule", words: archiveNotificationRules, where: "podcast_id IS NULL"},
		{table: "notification_incidents", column: "rule", words: podcastNotificationRules, where: "podcast_id IS NOT NULL"},
	}
}

func sqlWords(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = "'" + strings.ReplaceAll(w, "'", "''") + "'"
	}
	return "(" + strings.Join(quoted, ",") + ")"
}

func (v catalogueWords) invariant() catalogueInvariant {
	where := v.column + " NOT IN " + sqlWords(v.words)
	if v.where != "" {
		where += " AND " + v.where
	}
	query := "SELECT EXISTS(SELECT 1 FROM " + v.table + " WHERE /*affected*/ (" + where + "))"
	return catalogueInvariant{query: query, domain: v.domain, anchor: v.anchor, since: v.since}
}

// A transcript representation is a known media type with an optional charset.
func transcriptMIMEInvariant(table, anchor string, domain invariantDomain) catalogueInvariant {
	list := sqlWords(transcriptMIMEs)
	base := "substr(mime,1,instr(mime,'; charset=')-1)"
	charset := "substr(mime,instr(mime,'; charset=')+10)"
	return catalogueInvariant{query: "SELECT EXISTS(SELECT 1 FROM " + table + " WHERE /*affected*/ (mime NOT IN " + list + " AND NOT (instr(mime,'; charset=')>0 AND " + base + " IN " + list + " AND length(" + charset + ")>0 AND " + charset + " NOT GLOB '*[^a-z0-9._-]*')))", domain: domain, anchor: anchor}
}

func vocabularyInvariants() []catalogueInvariant {
	var checks []catalogueInvariant
	for _, v := range catalogueVocabulary() {
		checks = append(checks, v.invariant())
	}
	return append(checks,
		transcriptMIMEInvariant("companion_representation_mimes", "asset_id", assetDomain),
		transcriptMIMEInvariant("companion_intent_mimes", "podcast_id", podcastDomain),
		// What an inline body may be: publisher notes, or the chapters an
		// episode declares inside the feed.
		assetInvariant(`SELECT EXISTS(SELECT 1 FROM companion_assets WHERE /*affected*/ (kind='notes' AND storage_kind='file' OR storage_kind='inline' AND NOT ((kind='notes' AND mime IN `+sqlWords([]string{"text/plain", "text/html", publisherMetadataMIME})+`) OR (kind='chapters' AND mime=`+"'"+simpleChaptersMIME+"'"+` AND episode_id IS NOT NULL))))`, "asset_id"),
	)
}
