-- Additions of schema 37 to the frozen schema 36. A new catalogue applies both
-- files; an existing one only applies this file, so both end up identical.

-- The last completed examination of an episode's audio. rules is the revision
-- of PodCairn's checks (see mediaRules): audio examined by an earlier revision,
-- or without a row, is examined once more. An examination that could not be
-- completed, for example because the decoder did not run, leaves no row.
CREATE TABLE media_assessments (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    rules INTEGER NOT NULL CHECK(rules BETWEEN 1 AND 4294967295),
    assessed_at INTEGER NOT NULL CHECK(assessed_at BETWEEN 0 AND 253402300799999)
) STRICT;

-- What that examination noticed about the publisher's file. A finding does not
-- decide about delivery; that remains with protected_originals and phase.
CREATE TABLE media_findings (
    episode_id TEXT NOT NULL REFERENCES media_assessments(episode_id) ON DELETE CASCADE,
    finding TEXT NOT NULL CHECK(length(finding) BETWEEN 1 AND 64 AND finding NOT GLOB '*[^a-z0-9-]*'),
    PRIMARY KEY(episode_id,finding)
) STRICT;

-- How the stored original was received: facts that only the publisher's server
-- could tell, and only then. final_address is where the redirects ended; like
-- every media address it can hold personal tokens and is never published. A
-- header the server did not send, or that is not usable text, is NULL. Audio
-- stored before schema 37 has no row, and none is ever made up for it.
-- completeness says what proves that nothing is missing: the framing of the
-- transfer, only a size that equals the one in the feed, or nothing.
CREATE TABLE media_receipts (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    received_at INTEGER NOT NULL CHECK(received_at BETWEEN 0 AND 253402300799999),
    final_address TEXT NOT NULL CHECK(length(CAST(final_address AS BLOB)) BETWEEN 1 AND 32768),
    content_type TEXT CHECK(length(CAST(content_type AS BLOB)) BETWEEN 1 AND 1024),
    last_modified TEXT CHECK(length(CAST(last_modified AS BLOB)) BETWEEN 1 AND 1024),
    etag TEXT CHECK(length(CAST(etag AS BLOB)) BETWEEN 1 AND 1024),
    announced_size INTEGER CHECK(announced_size BETWEEN 1 AND 1099511627776),
    completeness TEXT NOT NULL CHECK(completeness IN ('framed','feed-size','unproven'))
) STRICT;

-- The attempt to make a repaired copy of a damaged private original for podcast
-- apps. The copy is never stored: recipe lists the ranges of the original it
-- consists of and the bytes in between, see delivery_recipe.go. size, sha256,
-- scan and duration describe the assembled copy, left_out the bytes of the
-- original that are not in it. The row belongs to exactly one original and goes
-- with it. rules is as in media_assessments.
CREATE TABLE delivery_copies (
    episode_id TEXT PRIMARY KEY REFERENCES protected_originals(episode_id) ON DELETE CASCADE,
    original TEXT NOT NULL CHECK(length(original)=64 AND original NOT GLOB '*[^0-9a-f]*'),
    rules INTEGER NOT NULL CHECK(rules BETWEEN 1 AND 4294967295),
    made_at INTEGER NOT NULL CHECK(made_at BETWEEN 0 AND 253402300799999),
    outcome TEXT NOT NULL CHECK(length(outcome) BETWEEN 1 AND 64 AND outcome NOT GLOB '*[^a-z0-9-]*'),
    size INTEGER CHECK(size BETWEEN 1 AND 1099511627776),
    sha256 TEXT CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    scan TEXT CHECK(length(scan) BETWEEN 1 AND 256),
    duration INTEGER CHECK(duration BETWEEN 1 AND 315360000000),
    left_out INTEGER CHECK(left_out BETWEEN 0 AND 1099511627776),
    recipe BLOB CHECK(length(recipe) BETWEEN 1 AND 1048576),
    CHECK((outcome='ready')=(recipe IS NOT NULL) AND (outcome='ready')=(size IS NOT NULL) AND (outcome='ready')=(sha256 IS NOT NULL) AND (outcome='ready')=(left_out IS NOT NULL) AND (outcome='ready' OR scan IS NULL AND duration IS NULL))
) STRICT;

-- When a complete reading of the feed first no longer showed an episode. An
-- episode that was already gone before schema 37 has no row.
CREATE TABLE feed_absences (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    noticed_at INTEGER NOT NULL CHECK(noticed_at BETWEEN 0 AND 253402300799999)
) STRICT;

-- A mount or device number only holds for one run (see journal_mount.go), so
-- an approved deletion may be carried over to new ones. Everything else that
-- identifies its files stays immutable.
DROP TRIGGER immutable_deletion_file;
CREATE TRIGGER immutable_deletion_file BEFORE UPDATE ON deletion_files WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.claim_key!=OLD.claim_key OR NEW.exact_name!=OLD.exact_name OR NEW.episode_id IS NOT OLD.episode_id OR
    NEW.sha256!=OLD.sha256 OR NEW.size!=OLD.size OR NEW.file_inode!=OLD.file_inode OR
    (OLD.phase='pending' AND NEW.phase='removed') OR (OLD.phase='removed' AND NEW.phase!='removed') OR (OLD.phase='unlinking' AND NEW.phase='pending')
BEGIN SELECT RAISE(ABORT,'immutable deletion evidence'); END;

DROP TRIGGER immutable_deletion_intent;
CREATE TRIGGER immutable_deletion_intent BEFORE UPDATE ON deletion_intents WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.generation!=OLD.generation OR NEW.folder_inode!=OLD.folder_inode OR NEW.approved_at!=OLD.approved_at OR
    (OLD.phase='catalogue' AND NEW.phase!='catalogue') OR
    (OLD.held_reason IS NOT NULL AND NEW.held_reason IS NOT OLD.held_reason AND NOT (OLD.held_reason='identity-or-namespace-unverified' AND NEW.held_reason IS NULL) AND NEW.held_reason IS NOT 'restored-identity-unverified')
BEGIN SELECT RAISE(ABORT,'immutable deletion authorization'); END;

PRAGMA user_version=37;
