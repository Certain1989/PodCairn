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

PRAGMA user_version=37;
