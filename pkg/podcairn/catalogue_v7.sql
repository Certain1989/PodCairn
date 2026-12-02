-- Bounded, exact evidence of declarations omitted by the per-item limit.
-- Legacy unscoped evidence remains in companion_limits: it cannot be
-- retroactively assigned to an episode or a previously unknown locator.
CREATE TABLE companion_overflow (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT NOT NULL REFERENCES episodes(episode_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 fingerprint TEXT NOT NULL CHECK(length(fingerprint)=64 AND fingerprint NOT GLOB '*[^0-9a-f]*'),
 base_key TEXT NOT NULL CHECK(base_key='' OR (length(base_key)=64 AND base_key NOT GLOB '*[^0-9a-f]*')),
 PRIMARY KEY(podcast_id,episode_id,source_generation,fingerprint,base_key)
) STRICT;
PRAGMA user_version=7;
