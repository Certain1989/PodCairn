-- Only explicit, unambiguous publisher caption declarations qualify. The
-- relation is separate from immutable asset bytes/IDs; older catalogues
-- have no evidence for this attribute and must not infer it from MIME.
CREATE TABLE companion_caption_declarations (
 declaration_id TEXT PRIMARY KEY REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE
) STRICT;
PRAGMA user_version=15;
