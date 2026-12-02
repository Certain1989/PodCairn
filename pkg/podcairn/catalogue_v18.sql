-- Separate URL capabilities from Basic credentials in the same scoped grant.
ALTER TABLE rss_grants ADD COLUMN credential_type TEXT NOT NULL DEFAULT 'basic' CHECK(credential_type IN ('basic','url'));
-- Copied restores preserve the verifier but require individual review before use.
ALTER TABLE rss_grants ADD COLUMN restore_pending INTEGER NOT NULL DEFAULT 0 CHECK(restore_pending IN (0,1));
PRAGMA user_version=18;
