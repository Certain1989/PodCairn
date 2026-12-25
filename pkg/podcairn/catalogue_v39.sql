-- Schema 39 adds tables and changes nothing that exists.

-- Problems that the operator knows about and wants no further reminder of. A
-- row covers exactly one item (subject: an episode, extra or record, or '' for
-- the podcast itself) with exactly one cause. It goes as soon as the problem is
-- solved or its cause becomes another one, see problem_items.go.
CREATE TABLE acknowledged_problems (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(length(kind) BETWEEN 1 AND 64 AND kind NOT GLOB '*[^a-z0-9-]*'),
    subject TEXT NOT NULL CHECK(length(subject)<=64 AND subject NOT GLOB '*[^0-9a-f]*'),
    cause TEXT NOT NULL CHECK(length(cause) BETWEEN 1 AND 64 AND cause NOT GLOB '*[^a-z0-9-]*'),
    acknowledged_at INTEGER NOT NULL CHECK(acknowledged_at BETWEEN 0 AND 253402300799999),
    PRIMARY KEY(podcast_id,kind,subject)
) STRICT, WITHOUT ROWID;

-- What the publisher's server answered last where a feed, an episode, a cover
-- or an extra can't be fetched, and since when it has been answering like that.
-- A failure without an answer, such as a lost connection, changes nothing here.
CREATE TABLE server_answers (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(length(kind) BETWEEN 1 AND 64 AND kind NOT GLOB '*[^a-z0-9-]*'),
    subject TEXT NOT NULL CHECK(length(subject)<=64 AND subject NOT GLOB '*[^0-9a-f]*'),
    status INTEGER NOT NULL CHECK(status BETWEEN 100 AND 599),
    first_at INTEGER NOT NULL CHECK(first_at BETWEEN 0 AND 253402300799999),
    last_at INTEGER NOT NULL CHECK(last_at BETWEEN first_at AND 253402300799999),
    PRIMARY KEY(podcast_id,kind,subject)
) STRICT, WITHOUT ROWID;

-- What the feed said about an episode besides its descriptive texts, kept when
-- the episode has left the feed. enclosure_type is the declared type of the
-- audio; NULL if there is none or it is unusable. guid_permalink is the
-- isPermaLink attribute; NULL if the feed was last read before schema 39.
CREATE TABLE publisher_item_facts (
    episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
    enclosure_type TEXT CHECK(length(CAST(enclosure_type AS BLOB)) BETWEEN 1 AND 255),
    guid_permalink TEXT CHECK(guid_permalink IN ('true','false','absent'))
) STRICT, WITHOUT ROWID;

PRAGMA user_version=39;
