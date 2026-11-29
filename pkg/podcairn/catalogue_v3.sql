-- Explicit extension for owner-authorized deletion. The v2 archive and its
-- identity/claim constraints remain authoritative. An owned claim can be
-- removed only in the final transaction of a completed deletion journal.
CREATE TABLE artwork_evidence (
    podcast_id TEXT NOT NULL,
    claim_key TEXT NOT NULL,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0 AND size<=5242880),
    PRIMARY KEY(podcast_id,claim_key),
    FOREIGN KEY(podcast_id,claim_key) REFERENCES path_claims(podcast_id,claim_key)
) STRICT;
CREATE TABLE deletion_intents (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    generation INTEGER NOT NULL CHECK(generation>=0),
    folder_mount TEXT NOT NULL CHECK(length(folder_mount)>0),
    folder_device TEXT NOT NULL CHECK(length(folder_device)>0),
    folder_inode TEXT NOT NULL CHECK(length(folder_inode)>0),
    phase TEXT NOT NULL CHECK(phase IN ('files','catalogue')),
    held_reason TEXT,
    approved_at TEXT NOT NULL
) STRICT;
CREATE TABLE deletion_files (
    podcast_id TEXT NOT NULL REFERENCES deletion_intents(podcast_id),
    claim_key TEXT NOT NULL,
    exact_name TEXT NOT NULL CHECK(length(CAST(exact_name AS BLOB)) BETWEEN 1 AND 255 AND exact_name NOT IN ('.','..') AND instr(exact_name,'/')=0 AND instr(exact_name,char(92))=0 AND instr(exact_name,char(0))=0),
    episode_id TEXT,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0 AND size<=2147483648),
    file_mount TEXT NOT NULL CHECK(length(file_mount)>0),
    file_device TEXT NOT NULL CHECK(length(file_device)>0),
    file_inode TEXT NOT NULL CHECK(length(file_inode)>0),
    phase TEXT NOT NULL CHECK(phase IN ('pending','unlinking','removed')),
    PRIMARY KEY(podcast_id,claim_key),
    UNIQUE(podcast_id,exact_name),
    UNIQUE(podcast_id,episode_id)
) STRICT;
CREATE INDEX deletion_work ON deletion_files(podcast_id,phase,claim_key);
DROP TRIGGER preserve_owned_claim;
CREATE TRIGGER preserve_owned_claim BEFORE DELETE ON path_claims WHEN OLD.reason='owned' AND NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.podcast_id=OLD.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL
      AND f.claim_key=OLD.claim_key AND f.exact_name=OLD.exact_name AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve owned claim'); END;
DROP TRIGGER immutable_repair_delete;
CREATE TRIGGER immutable_repair_delete BEFORE DELETE ON repair_history WHEN NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.phase='catalogue' AND d.held_reason IS NULL AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;
CREATE TRIGGER immutable_deletion_file BEFORE UPDATE ON deletion_files WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.claim_key!=OLD.claim_key OR NEW.exact_name!=OLD.exact_name OR NEW.episode_id IS NOT OLD.episode_id OR
    NEW.sha256!=OLD.sha256 OR NEW.size!=OLD.size OR NEW.file_mount!=OLD.file_mount OR NEW.file_device!=OLD.file_device OR NEW.file_inode!=OLD.file_inode OR
    (OLD.phase='pending' AND NEW.phase='removed') OR (OLD.phase='removed' AND NEW.phase!='removed') OR (OLD.phase='unlinking' AND NEW.phase='pending')
BEGIN SELECT RAISE(ABORT,'immutable deletion evidence'); END;
CREATE TRIGGER immutable_deletion_intent BEFORE UPDATE ON deletion_intents WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.generation!=OLD.generation OR NEW.folder_mount!=OLD.folder_mount OR NEW.folder_device!=OLD.folder_device OR NEW.folder_inode!=OLD.folder_inode OR NEW.approved_at!=OLD.approved_at OR
    (OLD.phase='catalogue' AND NEW.phase!='catalogue') OR (OLD.held_reason IS NOT NULL AND NEW.held_reason IS NOT OLD.held_reason)
BEGIN SELECT RAISE(ABORT,'immutable deletion authorization'); END;
CREATE TRIGGER preserve_deletion_files BEFORE DELETE ON deletion_files WHEN OLD.phase!='removed' OR NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=OLD.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL)
BEGIN SELECT RAISE(ABORT,'preserve deletion evidence'); END;
CREATE TRIGGER preserve_deletion_intent BEFORE DELETE ON deletion_intents WHEN OLD.phase!='catalogue' OR OLD.held_reason IS NOT NULL OR EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=OLD.podcast_id)
BEGIN SELECT RAISE(ABORT,'preserve deletion authorization'); END;
PRAGMA user_version=3;
