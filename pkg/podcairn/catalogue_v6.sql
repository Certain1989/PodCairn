-- A declaration is a transport association, not the identity of its retained
-- bytes. Preserve existing asset IDs and bodies; version links retain the
-- observed locator/effective scope even when identical bytes are reused.
CREATE TABLE companion_declarations (
 declaration_id TEXT PRIMARY KEY CHECK(length(declaration_id)=64 AND declaration_id NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT REFERENCES episodes(episode_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('artwork','chapters','transcript','chapter-art')),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL,
 parent_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 hint TEXT NOT NULL DEFAULT '', current_id TEXT REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 next_at INTEGER NOT NULL DEFAULT 0 CHECK(next_at>=0), retry_at INTEGER NOT NULL DEFAULT 0 CHECK(retry_at>=0),
 etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '',
 CHECK((kind='chapter-art')=(parent_id IS NOT NULL))
) STRICT;
CREATE INDEX companion_declaration_due ON companion_declarations(podcast_id,source_generation,next_at,retry_at,declaration_id);
CREATE INDEX companion_declaration_current ON companion_declarations(current_id);
CREATE INDEX companion_declaration_parent ON companion_declarations(parent_id);
CREATE TABLE companion_versions (
 declaration_id TEXT NOT NULL REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE,
 asset_id TEXT NOT NULL REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 effective TEXT NOT NULL, first_generation INTEGER NOT NULL CHECK(first_generation>=0), last_generation INTEGER NOT NULL CHECK(last_generation>=first_generation),
 PRIMARY KEY(declaration_id,asset_id,source_generation,effective)
) STRICT;
CREATE INDEX companion_version_asset ON companion_versions(asset_id,declaration_id);
CREATE INDEX companion_version_order ON companion_versions(declaration_id,last_generation DESC,asset_id);
CREATE INDEX companion_content_match ON companion_assets(podcast_id,episode_id,kind,mime,language,parent_id,sha256,state);
INSERT INTO companion_declarations(declaration_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,current_id)
 SELECT asset_id,podcast_id,episode_id,kind,locator,mime,language,parent_id,source_generation,generation,CASE WHEN state='retained' THEN asset_id END
 FROM companion_assets WHERE kind!='notes' AND locator NOT LIKE 'inline:%' AND state!='unavailable';
INSERT INTO companion_versions SELECT d.declaration_id,d.current_id,d.source_generation,coalesce(a.effective,a.locator),d.generation,d.generation FROM companion_declarations d JOIN companion_assets a ON a.asset_id=d.current_id;
PRAGMA user_version=6;
