-- Retain normalized HTTP-only encoding evidence separately from feed declarations.
CREATE TABLE companion_representation_mimes (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(
  instr(mime,'; charset=')>0 AND
  substr(mime,1,instr(mime,'; charset=')-1) IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') AND
  substr(mime,instr(mime,'; charset=')+10) IN ('utf-8','utf-16','utf-16le','utf-16be','us-ascii','iso-8859-1','windows-1252')
 )
) STRICT;
CREATE TABLE companion_intent_mimes (
 podcast_id TEXT PRIMARY KEY REFERENCES companion_file_intents(podcast_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(
  instr(mime,'; charset=')>0 AND
  substr(mime,1,instr(mime,'; charset=')-1) IN ('text/plain','text/vtt','text/srt','application/x-subrip','text/html','application/xhtml+xml','application/json','application/json+transcript') AND
  substr(mime,instr(mime,'; charset=')+10) IN ('utf-8','utf-16','utf-16le','utf-16be','us-ascii','iso-8859-1','windows-1252')
 )
) STRICT;
PRAGMA user_version=11;
