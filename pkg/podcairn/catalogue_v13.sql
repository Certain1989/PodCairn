-- Preserve immutable HTTP representation evidence, including type-only and registered charsets.
ALTER TABLE companion_representation_mimes RENAME TO companion_representation_mimes_v11;
CREATE TABLE companion_representation_mimes (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(length(mime) BETWEEN 1 AND 128 AND (
  mime IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') OR (
   instr(mime,'; charset=')>0 AND
   substr(mime,1,instr(mime,'; charset=')-1) IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') AND
   length(substr(mime,instr(mime,'; charset=')+10))>0 AND
   substr(mime,instr(mime,'; charset=')+10) NOT GLOB '*[^a-z0-9._-]*'
  )
 ))
) STRICT;
INSERT INTO companion_representation_mimes SELECT * FROM companion_representation_mimes_v11;
DROP TABLE companion_representation_mimes_v11;
ALTER TABLE companion_intent_mimes RENAME TO companion_intent_mimes_v11;
CREATE TABLE companion_intent_mimes (
 podcast_id TEXT PRIMARY KEY REFERENCES companion_file_intents(podcast_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(length(mime) BETWEEN 1 AND 128 AND (
  mime IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') OR (
   instr(mime,'; charset=')>0 AND
   substr(mime,1,instr(mime,'; charset=')-1) IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') AND
   length(substr(mime,instr(mime,'; charset=')+10))>0 AND
   substr(mime,instr(mime,'; charset=')+10) NOT GLOB '*[^a-z0-9._-]*'
  )
 ))
) STRICT;
INSERT INTO companion_intent_mimes SELECT * FROM companion_intent_mimes_v11;
DROP TABLE companion_intent_mimes_v11;
PRAGMA user_version=13;
