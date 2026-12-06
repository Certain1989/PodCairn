package podcairn

// A publisher can contradict the identity of a recording that has already
// been acquired. That is not evidence that the archive's owned bytes have
// changed. Only these specific feed-observation reasons may be disregarded
// when checking independently established local history. Unknown reasons or
// a conflict associated with a different identity still hold the archive.
// This predicate does not qualify bytes, paths, metadata or privacy and must
// not be used to authorize acquisition, upstream repair or requalification.
// The caller supplies the archived episode as e and checks local evidence.
const historicalArchiveHoldSQL = `((e.error_code IS NOT NULL AND e.error_code NOT IN ('identity-conflict','identity-uncertain')) OR EXISTS(SELECT 1 FROM observations o WHERE o.podcast_id=e.podcast_id AND o.episode_id=e.episode_id AND o.kind='conflict' AND (o.reason NOT IN ('identity-conflict','identity-uncertain') OR (o.identity_guid IS NOT e.guid AND NOT EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=e.podcast_id AND l.episode_id=e.episode_id AND ((l.kind='guid' AND l.value=o.identity_guid) OR (l.kind='locator' AND o.identity_guid IS NULL AND l.value=o.identity_locator)))))))`
