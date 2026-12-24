-- Schema 38 adds tables and changes nothing that exists.

-- Whether a picture is complete and can be read depends on nothing but its
-- bytes, and finding out takes long. Each picture is therefore examined once
-- per podcast and content: whole says that it decodes completely, servable that
-- a copy for podcast apps can be made within the size limits. NULL stands for
-- not examined yet. Whether a picture may be delivered is never kept here,
-- because that also depends on what is private at the moment. rules is the
-- revision of the checks (pictureRules); rows of another one are ignored.
CREATE TABLE picture_checks (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    rules INTEGER NOT NULL CHECK(rules BETWEEN 1 AND 4294967295),
    whole INTEGER CHECK(whole IN (0,1)),
    servable INTEGER CHECK(servable IN (0,1)),
    PRIMARY KEY(podcast_id,sha256),
    CHECK(whole IS NOT NULL OR servable IS NOT NULL)
) STRICT, WITHOUT ROWID;

-- Audio addresses that the feed replaced by others before they were ever used,
-- and since when. Such an address stays private like every other until it is
-- forgotten, see superseded_locators.go. A row goes with its private address,
-- and is removed when the feed names the address again.
CREATE TABLE superseded_locators (
    podcast_id TEXT NOT NULL,
    value TEXT NOT NULL,
    since INTEGER NOT NULL CHECK(since BETWEEN 0 AND 253402300799999),
    PRIMARY KEY(podcast_id,value),
    FOREIGN KEY(podcast_id,value) REFERENCES private_locators(podcast_id,value) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX superseded_locators_since ON superseded_locators(podcast_id,since);

-- How many versions of a changed extra stay beside the first one; 0 stands for
-- all. Without a row the built-in number applies. Audio is not limited by it.
CREATE TABLE companion_version_policy (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    newest INTEGER NOT NULL CHECK(newest BETWEEN 0 AND 1000)
) STRICT;

PRAGMA user_version=38;
