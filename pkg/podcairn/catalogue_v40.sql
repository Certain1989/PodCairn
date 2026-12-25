-- Schema 40 adds one table and changes nothing that exists.

-- What was found out about a file before it was listed in the private feed, so
-- that the feed does not wait for all files to be read again after a start.
-- object_id is an episode or an extra, sha256 the checked original. A row
-- stands only for "nothing private found"; every other result is worked out
-- again. rules is the revision of the check, facts a digest of everything
-- else that it depended on, and stamp the state of an extra's file whose bytes
-- had that digest (the one of an episode is in episodes.final_stamp).
-- compared holds the texts and addresses that were compared with the podcast's
-- private values, so that later values can be compared without the file; NULL
-- if there is nothing to compare. All of this can be worked out again.
-- The rows go when private RSS of the podcast is turned off.
CREATE TABLE delivery_checks (
    podcast_id TEXT NOT NULL REFERENCES rss_podcasts(podcast_id) ON DELETE CASCADE,
    object_id TEXT NOT NULL CHECK(length(object_id) IN (32,64) AND object_id NOT GLOB '*[^0-9a-f]*'),
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    rules INTEGER NOT NULL CHECK(rules>=1),
    facts TEXT NOT NULL CHECK(length(facts)=64 AND facts NOT GLOB '*[^0-9a-f]*'),
    stamp TEXT NOT NULL CHECK(length(stamp)<=128 AND stamp NOT GLOB '*[^0-9:.]*'),
    compared BLOB CHECK(length(compared)<=2097152),
    PRIMARY KEY(podcast_id,object_id)
) STRICT;

PRAGMA user_version=40;
