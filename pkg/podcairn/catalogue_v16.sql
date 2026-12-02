-- Explicit publisher show-artwork roles, independent of content identity.
-- NULL is an observed absence, not an inferred historical association.
CREATE TABLE show_artwork_roles (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 role TEXT NOT NULL CHECK(role IN ('rss','itunes')),
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 role_key TEXT NOT NULL,
 declaration_id TEXT REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE,
 first_generation INTEGER NOT NULL CHECK(first_generation>=0),
 last_generation INTEGER NOT NULL CHECK(last_generation>=first_generation),
 CHECK(role_key=coalesce(declaration_id,'')),
 PRIMARY KEY(podcast_id,role,source_generation,role_key)
) STRICT;
CREATE UNIQUE INDEX show_artwork_role_current ON show_artwork_roles(podcast_id,role,last_generation DESC);
PRAGMA user_version=16;
