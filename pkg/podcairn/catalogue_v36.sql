-- Canonical fresh catalogue schema (v36).
-- Constraints state structure, identity and integrity. Operator-adjustable
-- acquisition policy (object size limits) is enforced by the application;
-- stored object sizes share one fixed structural ceiling of 1 TiB. Lists that
-- grow with the product (formats, kinds, roles, providers, rules and reason
-- codes) are checked here only as bounded tokens. The application owns the
-- accepted words and checks them in every transaction (see vocabulary.go).
PRAGMA application_id=1346585393; -- 'PCC1'
PRAGMA user_version=36;

CREATE TABLE archive (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    archive_id TEXT NOT NULL UNIQUE CHECK(length(archive_id)=32 AND archive_id NOT GLOB '*[^0-9a-f]*'),
    state TEXT NOT NULL CHECK(state IN ('pending','active')),
    permission_profile TEXT NOT NULL CHECK(permission_profile IN ('private','shared')),
    owner_uid INTEGER NOT NULL CHECK(owner_uid BETWEEN 0 AND 4294967294),
    owner_gid INTEGER NOT NULL CHECK(owner_gid BETWEEN 0 AND 4294967294),
    network_review_required INTEGER NOT NULL DEFAULT 0 CHECK(network_review_required IN (0,1)),
    verification_failed INTEGER NOT NULL DEFAULT 0 CHECK(verification_failed IN (0,1)),
    verification_started INTEGER CHECK(verification_started BETWEEN 0 AND 253402300799999),
    verification_cursor TEXT NOT NULL DEFAULT '' CHECK(verification_cursor='' OR (length(verification_cursor)=32 AND verification_cursor NOT GLOB '*[^0-9a-f]*')),
    verification_pass_complete INTEGER NOT NULL DEFAULT 0 CHECK(verification_pass_complete IN (0,1)),
    verification_bytes INTEGER NOT NULL DEFAULT 0 CHECK(verification_bytes>=0),
    verification_objects INTEGER NOT NULL DEFAULT 0 CHECK(verification_objects>=0),
    verification_class INTEGER NOT NULL DEFAULT 0 CHECK(verification_class BETWEEN 0 AND 2),
    verification_wrapped INTEGER NOT NULL DEFAULT 0 CHECK(verification_wrapped BETWEEN 0 AND 7),
    verification_cover_podcast_cursor TEXT NOT NULL DEFAULT '' CHECK(verification_cover_podcast_cursor='' OR (length(verification_cover_podcast_cursor)=32 AND verification_cover_podcast_cursor NOT GLOB '*[^0-9a-f]*')),
    verification_cover_claim_cursor TEXT NOT NULL DEFAULT '' CHECK(length(CAST(verification_cover_claim_cursor AS BLOB))<=512),
    verification_companion_cursor TEXT NOT NULL DEFAULT '' CHECK(verification_companion_cursor='' OR (length(verification_companion_cursor)=64 AND verification_companion_cursor NOT GLOB '*[^0-9a-f]*'))
) STRICT;

CREATE TRIGGER immutable_archive_permissions BEFORE UPDATE OF permission_profile,owner_uid,owner_gid ON archive
WHEN OLD.permission_profile!=NEW.permission_profile OR OLD.owner_uid!=NEW.owner_uid OR OLD.owner_gid!=NEW.owner_gid
BEGIN SELECT RAISE(ABORT,'immutable archive permissions'); END;

-- Global operator-reviewed private acquisition rules; no per-feed grants.
CREATE TABLE trusted_network_rules (
    rule_id TEXT PRIMARY KEY CHECK(length(rule_id)=32 AND rule_id NOT GLOB '*[^0-9a-f]*'),
    name TEXT NOT NULL CHECK(length(CAST(name AS BLOB))<=128),
    cidr TEXT NOT NULL CHECK(length(CAST(cidr AS BLOB)) BETWEEN 1 AND 64),
    hostname TEXT NOT NULL CHECK(length(CAST(hostname AS BLOB))<=253 AND hostname=lower(hostname)),
    ports TEXT NOT NULL CHECK(length(CAST(ports AS BLOB)) BETWEEN 1 AND 95),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    UNIQUE(cidr,hostname,ports)
) STRICT;

CREATE TABLE podcasts (
    podcast_id TEXT PRIMARY KEY CHECK(length(podcast_id)=32 AND podcast_id NOT GLOB '*[^0-9a-f]*'),
    folder_name TEXT NOT NULL UNIQUE CHECK(length(CAST(folder_name AS BLOB)) BETWEEN 1 AND 255 AND substr(folder_name,1,1)!='.' AND lower(folder_name)!='podcairn-private' AND instr(folder_name,'/')=0 AND instr(folder_name,char(92))=0 AND instr(folder_name,char(0))=0),
    folder_claim_key TEXT NOT NULL UNIQUE CHECK(folder_claim_key!='podcairn-private'),
    source_url TEXT NOT NULL CHECK(length(CAST(source_url AS BLOB)) BETWEEN 1 AND 32768),
    paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),
    retired INTEGER NOT NULL DEFAULT 0 CHECK(retired IN (0,1) AND (retired=0 OR paused=1)),
    strict_metadata INTEGER NOT NULL DEFAULT 0 CHECK(strict_metadata IN (0,1)),
    -- Operator opt-in: a declared http:// locator may be retried in
    -- cleartext after its HTTPS request failed in transport.
    plain_http INTEGER NOT NULL DEFAULT 0 CHECK(plain_http IN (0,1)),
    -- Operator choice among several standard enclosures of one item; NULL
    -- keeps the publisher's first declaration.
    audio_format TEXT CHECK(audio_format IS NULL OR (length(audio_format) BETWEEN 1 AND 64 AND audio_format NOT GLOB '*[^a-z0-9-]*')),
    -- Formats that items with several enclosures declared in the accepted
    -- feed, comma-separated; empty when there is nothing to choose.
    audio_formats_offered TEXT CHECK(length(audio_formats_offered)<=64 AND audio_formats_offered NOT GLOB '*[^a-z0-9,]*'),
    -- Operator choice; NULL follows the general polling interval.
    poll_minutes INTEGER CHECK(poll_minutes BETWEEN 1 AND 525600),
    -- Operator opt-in: also archive the other audio versions (languages,
    -- cuts) that an episode declares next to its own recording.
    extra_audio INTEGER NOT NULL DEFAULT 0 CHECK(extra_audio IN (0,1)),
    download_after INTEGER CHECK(download_after BETWEEN -62167219200000 AND 253402214400000 AND download_after%86400000=0),
    source_generation INTEGER NOT NULL DEFAULT 0 CHECK(source_generation>=0),
    generation INTEGER NOT NULL DEFAULT 0 CHECK(generation>=0),
    accepted_source_generation INTEGER,
    accepted_generation INTEGER,
    snapshot_sha256 TEXT CHECK(length(snapshot_sha256)=64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'),
    validator_requested TEXT,
    validator_effective TEXT,
    validator_representation TEXT,
    validator_auth_generation INTEGER,
    etag TEXT CHECK(length(CAST(etag AS BLOB))<=8192),
    last_modified TEXT CHECK(length(CAST(last_modified AS BLOB))<=8192),
    last_changed_at INTEGER CHECK(last_changed_at BETWEEN 0 AND 253402300799999),
    observed_item_count INTEGER NOT NULL DEFAULT 0 CHECK(observed_item_count>=0),
    feed_pages INTEGER NOT NULL DEFAULT 1 CHECK(feed_pages>=1),
    -- The publisher declared that no further episodes will follow.
    complete INTEGER NOT NULL DEFAULT 0 CHECK(complete IN (0,1)),
    title TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    image_url TEXT NOT NULL DEFAULT '',
    -- Publisher-declared podcast:guid of the accepted snapshot, canonical
    -- lowercase UUID text. Private corroboration only, never an identity.
    show_guid TEXT CHECK(show_guid IS NULL OR (length(show_guid)=36 AND substr(show_guid,9,1)='-' AND substr(show_guid,14,1)='-' AND substr(show_guid,19,1)='-' AND substr(show_guid,24,1)='-' AND length(replace(show_guid,'-',''))=32 AND replace(show_guid,'-','') NOT GLOB '*[^0-9a-f]*')),
    added_at INTEGER CHECK(added_at BETWEEN 0 AND 253402300799999),
    metadata_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(metadata_history_unknown IN (0,1)),
    index_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(index_history_unknown IN (0,1)),
    next_ordinal INTEGER NOT NULL DEFAULT 1 CHECK(next_ordinal BETWEEN 1 AND 4294967296),
    held_reason TEXT CHECK(held_reason IS NULL OR (length(held_reason) BETWEEN 1 AND 64 AND held_reason NOT GLOB '*[^a-z0-9-]*')),
    feed_failed_at INTEGER CHECK(feed_failed_at BETWEEN 0 AND 253402300799999),
    feed_failures INTEGER NOT NULL DEFAULT 0 CHECK(feed_failures BETWEEN 0 AND 2),
    feed_failure_state TEXT NOT NULL DEFAULT 'none' CHECK(feed_failure_state IN ('none','retry','blocked','stale') AND (feed_failure_state='none')=(feed_failures=0)),
    cover_failed_at INTEGER CHECK(cover_failed_at BETWEEN 0 AND 253402300799999),
    cover_failures INTEGER NOT NULL DEFAULT 0 CHECK(cover_failures BETWEEN 0 AND 2),
    cover_failure_state TEXT NOT NULL DEFAULT 'none' CHECK(cover_failure_state IN ('none','retry','blocked','stale') AND (cover_failure_state='none')=(cover_failures=0)),
    CHECK((feed_failed_at IS NULL)=(feed_failures=0)),
    CHECK((cover_failed_at IS NULL)=(cover_failures=0)),
    CHECK((accepted_source_generation IS NULL AND accepted_generation IS NULL AND snapshot_sha256 IS NULL AND validator_requested IS NULL AND validator_effective IS NULL AND validator_representation IS NULL AND validator_auth_generation IS NULL AND etag IS NULL AND last_modified IS NULL) OR
          (accepted_source_generation IS NOT NULL AND accepted_generation IS NOT NULL AND accepted_source_generation=source_generation AND accepted_generation BETWEEN 0 AND generation AND snapshot_sha256 IS NOT NULL AND validator_requested IS NOT NULL AND validator_effective IS NOT NULL AND validator_representation IS NOT NULL AND validator_auth_generation IS NOT NULL AND validator_auth_generation>=0))
) STRICT;

-- Operator-supplied login for the server of source_url; sent only there.
CREATE TABLE feed_credentials (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    username TEXT NOT NULL CHECK(length(CAST(username AS BLOB))<=255 AND instr(username,':')=0 AND instr(CAST(username AS BLOB),x'00')=0 AND username NOT GLOB '*['||char(1)||'-'||char(31)||char(127)||']*'),
    password TEXT NOT NULL CHECK(length(CAST(password AS BLOB))<=1024 AND instr(CAST(password AS BLOB),x'00')=0 AND password NOT GLOB '*['||char(1)||'-'||char(31)||char(127)||']*'),
    CHECK(username!='' OR password!='')
) STRICT;

-- First accepted show metadata is provenance, independent of the current view.
CREATE TABLE publisher_show_origin (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=source_generation),
    title TEXT NOT NULL, author TEXT NOT NULL, description TEXT NOT NULL
) STRICT;
CREATE TRIGGER immutable_show_origin BEFORE UPDATE ON publisher_show_origin
BEGIN SELECT RAISE(ABORT,'immutable first show metadata'); END;

CREATE TABLE publisher_relocation_hints (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=source_generation),
    status TEXT NOT NULL CHECK(status IN ('publisher','permanent','consistent','temporary','temporary-publisher','mixed','invalid','conflicting')),
    target TEXT CHECK(length(CAST(target AS BLOB)) BETWEEN 1 AND 32768),
    CHECK((target IS NOT NULL)=(status IN ('publisher','permanent','consistent','temporary-publisher')))
) STRICT;

CREATE TABLE acquisition_rules (
    rule_id TEXT PRIMARY KEY CHECK(length(rule_id)=32 AND rule_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK(position BETWEEN 0 AND 31),
    pattern TEXT NOT NULL CHECK(length(CAST(pattern AS BLOB)) BETWEEN 1 AND 1024),
    UNIQUE(podcast_id,position)
) STRICT;

CREATE TABLE folder_claims (
    claim_key TEXT PRIMARY KEY,
    exact_name TEXT NOT NULL,
    podcast_id TEXT UNIQUE REFERENCES podcasts(podcast_id),
    reason TEXT NOT NULL CHECK(reason IN ('owned','unknown','ambiguous','private')),
    CHECK((reason='owned')=(podcast_id IS NOT NULL)),
    CHECK(reason!='owned' OR (substr(exact_name,1,1)!='.' AND lower(exact_name)!='podcairn-private' AND claim_key!='podcairn-private'))
) STRICT;

CREATE TABLE folder_aliases (
 claim_key TEXT NOT NULL REFERENCES folder_claims(claim_key),
 exact_name TEXT NOT NULL,
 PRIMARY KEY(claim_key,exact_name)
) STRICT;

CREATE TABLE path_aliases (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
 exact_name TEXT NOT NULL,
 claim_key TEXT NOT NULL,
 stem_key TEXT NOT NULL,
 reason TEXT NOT NULL CHECK(reason IN ('nonportable-name','portable-alias')),
 PRIMARY KEY(podcast_id,exact_name)
) STRICT;

-- Every address a feed has used or published. 'locator' is an address the
-- archive fetched or could fetch (feed, media, artwork, companion, redirect,
-- or a credential-like link); 'link' is an ordinary publisher web link whose
-- query or fragment made it noteworthy. A value with both roles is a locator.
CREATE TABLE private_locators (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    value TEXT NOT NULL CHECK(length(CAST(value AS BLOB)) BETWEEN 1 AND 32768),
    role TEXT NOT NULL CHECK(role IN ('feed','locator','link')),
    PRIMARY KEY(podcast_id,value)
) STRICT;

CREATE TRIGGER immutable_podcast BEFORE UPDATE ON podcasts WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.folder_name!=OLD.folder_name OR NEW.folder_claim_key!=OLD.folder_claim_key OR
    NEW.source_generation<OLD.source_generation OR NEW.generation<OLD.generation OR NEW.next_ordinal<OLD.next_ordinal OR
    NEW.metadata_history_unknown<OLD.metadata_history_unknown OR NEW.index_history_unknown<OLD.index_history_unknown
BEGIN SELECT RAISE(ABORT,'immutable podcast or sticky history'); END;

CREATE TABLE staging_holds (
    basename TEXT PRIMARY KEY CHECK(length(CAST(basename AS BLOB)) BETWEEN 1 AND 255),
    reason TEXT NOT NULL CHECK(reason='unknown-scratch')
) STRICT;

CREATE TABLE deletion_intents (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    generation INTEGER NOT NULL CHECK(generation>=0),
    folder_mount TEXT NOT NULL CHECK(length(folder_mount)>0),
    folder_device TEXT NOT NULL CHECK(length(folder_device)>0),
    folder_inode TEXT NOT NULL CHECK(length(folder_inode)>0),
    phase TEXT NOT NULL CHECK(phase IN ('files','catalogue')),
    held_reason TEXT CHECK(held_reason IS NULL OR (length(held_reason) BETWEEN 1 AND 64 AND held_reason NOT GLOB '*[^a-z0-9-]*')),
    approved_at INTEGER NOT NULL CHECK(approved_at BETWEEN 0 AND 253402300799999)
) STRICT;

CREATE TABLE deletion_files (
    podcast_id TEXT NOT NULL REFERENCES deletion_intents(podcast_id),
    claim_key TEXT NOT NULL,
    exact_name TEXT NOT NULL CHECK(length(CAST(exact_name AS BLOB)) BETWEEN 1 AND 255 AND substr(exact_name,1,1)!='.' AND instr(exact_name,'/')=0 AND instr(exact_name,char(92))=0 AND instr(exact_name,char(0))=0),
    episode_id TEXT,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0 AND size<=1099511627776),
    file_mount TEXT NOT NULL CHECK(length(file_mount)>0),
    file_device TEXT NOT NULL CHECK(length(file_device)>0),
    file_inode TEXT NOT NULL CHECK(length(file_inode)>0),
    phase TEXT NOT NULL CHECK(phase IN ('pending','unlinking','removed')),
    PRIMARY KEY(podcast_id,claim_key),
    UNIQUE(podcast_id,exact_name),
    UNIQUE(podcast_id,episode_id),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) DEFERRABLE INITIALLY DEFERRED
) STRICT;

CREATE INDEX deletion_work ON deletion_files(podcast_id,phase,claim_key);

CREATE TRIGGER immutable_deletion_file BEFORE UPDATE ON deletion_files WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.claim_key!=OLD.claim_key OR NEW.exact_name!=OLD.exact_name OR NEW.episode_id IS NOT OLD.episode_id OR
    NEW.sha256!=OLD.sha256 OR NEW.size!=OLD.size OR NEW.file_mount!=OLD.file_mount OR NEW.file_device!=OLD.file_device OR NEW.file_inode!=OLD.file_inode OR
    (OLD.phase='pending' AND NEW.phase='removed') OR (OLD.phase='removed' AND NEW.phase!='removed') OR (OLD.phase='unlinking' AND NEW.phase='pending')
BEGIN SELECT RAISE(ABORT,'immutable deletion evidence'); END;

CREATE TRIGGER preserve_deletion_files BEFORE DELETE ON deletion_files WHEN OLD.phase!='removed' OR NOT EXISTS(SELECT 1 FROM deletion_intents d WHERE d.podcast_id=OLD.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL)
BEGIN SELECT RAISE(ABORT,'preserve deletion evidence'); END;

CREATE TRIGGER preserve_deletion_intent BEFORE DELETE ON deletion_intents WHEN OLD.phase!='catalogue' OR OLD.held_reason IS NOT NULL OR EXISTS(SELECT 1 FROM deletion_files f WHERE f.podcast_id=OLD.podcast_id)
BEGIN SELECT RAISE(ABORT,'preserve deletion authorization'); END;

CREATE TABLE episodes (
    episode_id TEXT PRIMARY KEY CHECK(length(episode_id)=32 AND episode_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    first_seen INTEGER NOT NULL CHECK(first_seen BETWEEN 0 AND 253402300799999),
    identity_kind TEXT NOT NULL CHECK(identity_kind IN ('guid','guidless')),
    guid TEXT CHECK(length(CAST(guid AS BLOB)) BETWEEN 1 AND 32768),
    exact_locator TEXT,
    first_title TEXT NOT NULL,
    first_published INTEGER CHECK(first_published BETWEEN -62167219200000 AND 253402300799999),
    first_published_subms INTEGER NOT NULL DEFAULT 0 CHECK(first_published_subms BETWEEN 0 AND 999999 AND (first_published IS NOT NULL OR first_published_subms=0)),
    advisory_length INTEGER CHECK(advisory_length>0),
    current_locator TEXT,
    locator_source_generation INTEGER CHECK(locator_source_generation>=0),
    locator_history_unknown INTEGER NOT NULL DEFAULT 0 CHECK(locator_history_unknown IN (0,1)),
    title TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    publisher TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    published INTEGER CHECK(published BETWEEN -62167219200000 AND 253402300799999),
    published_subms INTEGER NOT NULL DEFAULT 0 CHECK(published_subms BETWEEN 0 AND 999999 AND (published IS NOT NULL OR published_subms=0)),
    availability TEXT NOT NULL DEFAULT 'unknown' CHECK(availability IN ('present','absent','unknown')),
    phase TEXT NOT NULL CHECK(phase IN ('pending','skipped','acquiring','prepared','archived','held')),
    ordinal INTEGER CHECK(ordinal BETWEEN 1 AND 4294967295),
    backfill INTEGER NOT NULL DEFAULT 0 CHECK(backfill IN (0,1)),
    format TEXT CHECK(length(format) BETWEEN 1 AND 12 AND format NOT GLOB '*[^a-z0-9]*'),
    final_size INTEGER CHECK(final_size BETWEEN 0 AND 1099511627776),
    final_sha256 TEXT CHECK(length(final_sha256)=64 AND final_sha256 NOT GLOB '*[^0-9a-f]*'),
    hash_origin TEXT CHECK(hash_origin IN ('acquired_final','approved_replacement')),
    verification_status TEXT NOT NULL DEFAULT 'unknown' CHECK(verification_status IN ('unknown','unbaselined','observed_baseline','verified','missing','mismatch','unreadable','unstable','ambiguous','unsupported')),
    checked_at INTEGER CHECK(checked_at BETWEEN 0 AND 253402300799999),
    error_code TEXT CHECK(error_code IS NULL OR (length(error_code) BETWEEN 1 AND 64 AND error_code NOT GLOB '*[^a-z0-9-]*')),
    acquisition_failed_at INTEGER CHECK(acquisition_failed_at BETWEEN 0 AND 253402300799999),
    acquisition_failures INTEGER NOT NULL DEFAULT 0 CHECK(acquisition_failures BETWEEN 0 AND 2),
    acquisition_failure_state TEXT NOT NULL DEFAULT 'none' CHECK(acquisition_failure_state IN ('none','retry','blocked','stale') AND (acquisition_failure_state='none')=(acquisition_failures=0)),
    -- File state observed when the bytes last matched final_sha256. It lets a
    -- feed list an unchanged file without reading it; it never admits media.
    final_stamp TEXT CHECK(final_stamp IS NULL OR (phase='archived' AND length(final_stamp) BETWEEN 1 AND 128 AND final_stamp NOT GLOB '*[^0-9.:]*')),
    -- Extent and length of the audio frames in the bytes named by final_sha256,
    -- from their complete inspection. It never replaces a tag or picture check.
    final_scan TEXT CHECK(final_scan IS NULL OR (phase='archived' AND length(final_scan) BETWEEN 1 AND 128 AND final_scan NOT GLOB '*[^0-9:]*')),
    -- When the original audio was first archived; a repair does not change it.
    archived_at INTEGER CHECK(archived_at IS NULL OR (phase='archived' AND archived_at BETWEEN 0 AND 253402300799999)),
    -- Playing time in milliseconds measured from the bytes named by
    -- final_sha256; NULL when the inspection of that format does not yield it.
    final_duration INTEGER CHECK(final_duration IS NULL OR (phase='archived' AND final_duration BETWEEN 1 AND 315360000000)),
    CHECK((acquisition_failed_at IS NULL)=(acquisition_failures=0)),
    UNIQUE(podcast_id,episode_id),
    UNIQUE(podcast_id,guid),
    UNIQUE(podcast_id,ordinal),
    CHECK((identity_kind='guid')=(guid IS NOT NULL)),
    CHECK((current_locator IS NULL)=(locator_source_generation IS NULL)),
    CHECK((final_sha256 IS NULL)=(hash_origin IS NULL)),
    CHECK(final_sha256 IS NULL OR (final_size IS NOT NULL AND final_size>0)),
    CHECK(verification_status NOT IN ('verified','observed_baseline') OR final_sha256 IS NOT NULL),
    CHECK(phase!='archived' OR (final_size IS NOT NULL AND final_sha256 IS NOT NULL AND format IS NOT NULL AND ordinal IS NOT NULL))
) STRICT;

CREATE INDEX episode_detail ON episodes(podcast_id,coalesce(published,-62167219200001) DESC,episode_id);

CREATE INDEX episode_first_date ON episodes(podcast_id,first_published DESC,first_published_subms DESC) WHERE ordinal IS NOT NULL AND first_published IS NOT NULL;

CREATE INDEX episode_work ON episodes(podcast_id,phase,ordinal,episode_id);

-- Serves exact-locator lookups with or without the identity kind.
CREATE INDEX episode_locator ON episodes(podcast_id,exact_locator,identity_kind);

CREATE TRIGGER immutable_episode BEFORE UPDATE ON episodes WHEN
    NEW.episode_id!=OLD.episode_id OR NEW.podcast_id!=OLD.podcast_id OR
    (OLD.ordinal IS NOT NULL AND NEW.ordinal IS NOT OLD.ordinal) OR
    NEW.first_seen!=OLD.first_seen OR NEW.backfill!=OLD.backfill OR
    (OLD.archived_at IS NOT NULL AND NEW.archived_at IS NOT OLD.archived_at)
BEGIN SELECT RAISE(ABORT,'immutable episode'); END;

CREATE TRIGGER preserve_archived BEFORE UPDATE ON episodes WHEN OLD.phase='archived' AND NEW.phase!='archived'
BEGIN SELECT RAISE(ABORT,'preserve archived ownership'); END;

CREATE TRIGGER preserve_locator_history BEFORE UPDATE ON episodes WHEN NEW.locator_history_unknown<OLD.locator_history_unknown
BEGIN SELECT RAISE(ABORT,'sticky locator history'); END;

-- Latest corroborated descriptive observation of an archived recording. The
-- episode row retains acquired metadata and chronology; neither is rewritten.
CREATE TABLE publisher_episode_projection (
    podcast_id TEXT NOT NULL,
    episode_id TEXT PRIMARY KEY,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=source_generation),
    title TEXT NOT NULL, description TEXT NOT NULL,
    observed_published INTEGER CHECK(observed_published BETWEEN -62167219200000 AND 253402300799999),
    observed_subms INTEGER NOT NULL CHECK(observed_subms BETWEEN 0 AND 999999 AND (observed_published IS NOT NULL OR observed_subms=0)),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX publisher_projection_podcast ON publisher_episode_projection(podcast_id,episode_id);

-- First publisher evidence belongs to episodes. Additional publisher identities
-- are explicit, immutable confirmations, never aliases to other aliases.
CREATE TABLE publisher_identity_links (
    podcast_id TEXT NOT NULL,
    episode_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('guid','locator')),
    value TEXT NOT NULL CHECK(length(CAST(value AS BLOB)) BETWEEN 1 AND 32768),
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=source_generation),
    snapshot_sha256 TEXT NOT NULL CHECK(length(snapshot_sha256)=64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'),
    locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768),
    evidence TEXT NOT NULL CHECK(evidence IN ('exact-locator','migration-metadata')),
    item_sha256 TEXT NOT NULL CHECK(length(item_sha256)=64 AND item_sha256 NOT GLOB '*[^0-9a-f]*'),
    advisory_length INTEGER CHECK(advisory_length>0),
    confirmed_at INTEGER NOT NULL CHECK(confirmed_at BETWEEN 1 AND 253402300799999),
    PRIMARY KEY(podcast_id,kind,value),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE,
    CHECK(kind!='locator' OR value=locator)
) STRICT;
CREATE INDEX publisher_identity_episode ON publisher_identity_links(podcast_id,episode_id,locator);
CREATE INDEX publisher_identity_locator ON publisher_identity_links(podcast_id,locator,episode_id);
CREATE INDEX episode_reconciliation_date ON episodes(podcast_id,first_published,first_published_subms,first_title) WHERE first_published IS NOT NULL;
CREATE INDEX episode_reconciliation_current_locator ON episodes(podcast_id,current_locator);

CREATE TRIGGER publisher_identity_distinct BEFORE INSERT ON publisher_identity_links WHEN
    EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=NEW.podcast_id AND e.guid=NEW.value AND NEW.kind='guid') OR
    EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=NEW.podcast_id AND e.identity_kind='guidless' AND e.exact_locator=NEW.value AND NEW.kind='locator')
BEGIN SELECT RAISE(ABORT,'publisher identity already allocated'); END;
CREATE TRIGGER publisher_identity_reserved BEFORE INSERT ON episodes WHEN
    EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=NEW.podcast_id AND l.kind='guid' AND l.value=NEW.guid) OR
    (NEW.identity_kind='guidless' AND EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=NEW.podcast_id AND l.kind='locator' AND l.value=NEW.exact_locator))
BEGIN SELECT RAISE(ABORT,'publisher identity already confirmed'); END;
CREATE TRIGGER publisher_identity_immutable BEFORE UPDATE ON publisher_identity_links
BEGIN SELECT RAISE(ABORT,'immutable publisher confirmation'); END;
CREATE TRIGGER immutable_first_publisher_evidence BEFORE UPDATE OF identity_kind,guid,exact_locator,first_title,first_published,first_published_subms ON episodes WHEN
    NEW.identity_kind IS NOT OLD.identity_kind OR NEW.guid IS NOT OLD.guid OR NEW.exact_locator IS NOT OLD.exact_locator OR
    NEW.first_title IS NOT OLD.first_title OR NEW.first_published IS NOT OLD.first_published OR NEW.first_published_subms IS NOT OLD.first_published_subms
BEGIN SELECT RAISE(ABORT,'immutable first publisher evidence'); END;

-- An unconfirmed publisher identity never allocates an episode or a path.
-- Deferrals survive withdrawal; their bounded distinct witnesses also protect
-- absent earlier work that could otherwise be selected from a stale locator.
CREATE TABLE publisher_deferrals (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK(kind IN ('guid','locator')),
    value TEXT NOT NULL CHECK(length(CAST(value AS BLOB)) BETWEEN 1 AND 32768),
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=source_generation),
    reason TEXT NOT NULL CHECK(reason IN ('candidate','ambiguous','bulk-history')),
    PRIMARY KEY(podcast_id,kind,value)
) STRICT;
CREATE TABLE publisher_deferral_witnesses (
    podcast_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    value TEXT NOT NULL,
    digest TEXT NOT NULL CHECK(length(digest)=64 AND digest NOT GLOB '*[^0-9a-f]*'),
    locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768),
    title TEXT NOT NULL,
    published INTEGER CHECK(published BETWEEN -62167219200000 AND 253402300799999),
    published_subms INTEGER NOT NULL CHECK(published_subms BETWEEN 0 AND 999999 AND (published IS NOT NULL OR published_subms=0)),
    advisory_length INTEGER CHECK(advisory_length>0),
    PRIMARY KEY(podcast_id,kind,value,digest),
    FOREIGN KEY(podcast_id,kind,value) REFERENCES publisher_deferrals(podcast_id,kind,value) ON DELETE CASCADE
) STRICT;
CREATE INDEX publisher_deferral_reason ON publisher_deferrals(podcast_id,reason);
CREATE INDEX publisher_deferral_locator ON publisher_deferral_witnesses(podcast_id,locator);
CREATE INDEX publisher_deferral_date ON publisher_deferral_witnesses(podcast_id,published,published_subms,title) WHERE published IS NOT NULL;
CREATE TRIGGER publisher_witness_limit BEFORE INSERT ON publisher_deferral_witnesses WHEN
    NOT EXISTS(SELECT 1 FROM publisher_deferral_witnesses w WHERE w.podcast_id=NEW.podcast_id AND w.kind=NEW.kind AND w.value=NEW.value AND w.digest=NEW.digest)
    AND (SELECT count(*) FROM publisher_deferral_witnesses w WHERE w.podcast_id=NEW.podcast_id AND w.kind=NEW.kind AND w.value=NEW.value)>=8
BEGIN SELECT RAISE(ABORT,'publisher reconciliation witness capacity'); END;

CREATE TRIGGER publisher_deferral_unallocated BEFORE INSERT ON publisher_deferrals WHEN
    EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=NEW.podcast_id AND e.guid=NEW.value AND NEW.kind='guid') OR
    EXISTS(SELECT 1 FROM episodes e WHERE e.podcast_id=NEW.podcast_id AND e.identity_kind='guidless' AND e.exact_locator=NEW.value AND NEW.kind='locator') OR
    EXISTS(SELECT 1 FROM publisher_identity_links l WHERE l.podcast_id=NEW.podcast_id AND l.kind=NEW.kind AND l.value=NEW.value)
BEGIN SELECT RAISE(ABORT,'publisher identity already allocated'); END;
CREATE TRIGGER publisher_deferral_link_reserved BEFORE INSERT ON publisher_identity_links WHEN
    EXISTS(SELECT 1 FROM publisher_deferrals d WHERE d.podcast_id=NEW.podcast_id AND d.kind=NEW.kind AND d.value=NEW.value)
BEGIN SELECT RAISE(ABORT,'publisher identity still deferred'); END;
CREATE TRIGGER publisher_deferral_episode_reserved BEFORE INSERT ON episodes WHEN
    EXISTS(SELECT 1 FROM publisher_deferrals d WHERE d.podcast_id=NEW.podcast_id AND d.kind='guid' AND d.value=NEW.guid) OR
    (NEW.identity_kind='guidless' AND EXISTS(SELECT 1 FROM publisher_deferrals d WHERE d.podcast_id=NEW.podcast_id AND d.kind='locator' AND d.value=NEW.exact_locator))
BEGIN SELECT RAISE(ABORT,'publisher identity still deferred'); END;
CREATE TRIGGER publisher_deferral_immutable BEFORE UPDATE ON publisher_deferrals
BEGIN SELECT RAISE(ABORT,'immutable first deferral'); END;
CREATE TRIGGER publisher_witness_immutable BEFORE UPDATE ON publisher_deferral_witnesses
BEGIN SELECT RAISE(ABORT,'immutable deferral witness'); END;

CREATE TABLE path_claims (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    exact_name TEXT NOT NULL CHECK(length(CAST(exact_name AS BLOB)) BETWEEN 1 AND 255 AND exact_name NOT IN ('.','..') AND instr(exact_name,'/')=0 AND instr(exact_name,char(92))=0 AND instr(exact_name,char(0))=0),
    claim_key TEXT NOT NULL,
    stem_key TEXT NOT NULL,
    episode_id TEXT,
    reason TEXT NOT NULL CHECK(reason IN ('owned','unknown','ambiguous','sidecar')),
    PRIMARY KEY(podcast_id,claim_key),
    UNIQUE(podcast_id,episode_id),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id),
    CHECK((reason='owned')=(episode_id IS NOT NULL)),
    CHECK(reason NOT IN ('owned','sidecar') OR substr(exact_name,1,1)!='.')
) STRICT;

CREATE UNIQUE INDEX new_owned_stem ON path_claims(podcast_id,stem_key) WHERE reason='owned';

CREATE INDEX claim_stem ON path_claims(podcast_id,stem_key);

CREATE INDEX claim_episode ON path_claims(episode_id) WHERE episode_id IS NOT NULL;

CREATE TRIGGER immutable_owned_claim BEFORE UPDATE ON path_claims WHEN OLD.reason='owned' AND
    (NEW.podcast_id!=OLD.podcast_id OR NEW.exact_name!=OLD.exact_name OR NEW.claim_key!=OLD.claim_key OR NEW.stem_key!=OLD.stem_key OR NEW.episode_id IS NOT OLD.episode_id OR NEW.reason!=OLD.reason)
BEGIN SELECT RAISE(ABORT,'immutable claim'); END;

CREATE TRIGGER preserve_owned_claim BEFORE DELETE ON path_claims WHEN OLD.reason='owned' AND NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.podcast_id=OLD.podcast_id AND d.phase='catalogue' AND d.held_reason IS NULL
      AND f.claim_key=OLD.claim_key AND f.exact_name=OLD.exact_name AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve owned claim'); END;

CREATE TABLE observations (
    observation_id TEXT PRIMARY KEY CHECK(length(observation_id)=32 AND observation_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    episode_id TEXT,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    kind TEXT NOT NULL CHECK(kind IN ('conflict','unresolved','unknown_path')),
    fingerprint TEXT NOT NULL CHECK(length(fingerprint)=64 AND fingerprint NOT GLOB '*[^0-9a-f]*'),
    reason TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 64 AND reason NOT GLOB '*[^a-z0-9-]*'),
    identity_guid TEXT,
    identity_locator TEXT,
    private_data BLOB NOT NULL CHECK(length(private_data)<=1099511627776),
    UNIQUE(podcast_id,source_generation,fingerprint),
    FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id)
) STRICT;

CREATE INDEX observation_guid ON observations(podcast_id,identity_guid);

CREATE INDEX observation_locator ON observations(podcast_id,identity_locator);

CREATE TABLE repair_history (
    repair_id TEXT PRIMARY KEY CHECK(length(repair_id)=32 AND repair_id NOT GLOB '*[^0-9a-f]*'),
    txn_id TEXT NOT NULL UNIQUE CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL REFERENCES episodes(episode_id),
    mode TEXT NOT NULL CHECK(mode IN ('exact','replacement')),
    previous_sha256 TEXT NOT NULL CHECK(length(previous_sha256)=64 AND previous_sha256 NOT GLOB '*[^0-9a-f]*'),
    previous_origin TEXT NOT NULL CHECK(previous_origin IN ('acquired_final','approved_replacement')),
    previous_size INTEGER NOT NULL CHECK(previous_size BETWEEN 1 AND 1099511627776),
    candidate_sha256 TEXT NOT NULL CHECK(length(candidate_sha256)=64 AND candidate_sha256 NOT GLOB '*[^0-9a-f]*'),
    candidate_size INTEGER NOT NULL CHECK(candidate_size BETWEEN 1 AND 1099511627776),
    source_kind TEXT NOT NULL CHECK(source_kind IN ('backup','upstream')),
    private_source_ref TEXT NOT NULL CHECK(length(private_source_ref)=64 AND private_source_ref NOT GLOB '*[^0-9a-f]*'),
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size BETWEEN 0 AND 1099511627776),
    outcome TEXT NOT NULL,
    completed_at INTEGER NOT NULL CHECK(completed_at BETWEEN 0 AND 253402300799999),
    CHECK((damaged_sha256 IS NULL)=(damaged_size IS NULL)),
    CHECK((mode='exact' AND outcome='restored' AND previous_sha256=candidate_sha256 AND previous_size=candidate_size) OR (mode='replacement' AND outcome='replaced' AND source_kind='upstream' AND (previous_sha256!=candidate_sha256 OR previous_size!=candidate_size)))
) STRICT;

CREATE INDEX repair_history_episode ON repair_history(episode_id);

CREATE TRIGGER immutable_repair_update BEFORE UPDATE ON repair_history
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;

CREATE TRIGGER immutable_repair_delete BEFORE DELETE ON repair_history WHEN NOT EXISTS(
    SELECT 1 FROM deletion_intents d JOIN deletion_files f ON f.podcast_id=d.podcast_id
    WHERE d.phase='catalogue' AND d.held_reason IS NULL AND f.episode_id=OLD.episode_id AND f.phase='removed')
BEGIN SELECT RAISE(ABORT,'immutable repair history'); END;

CREATE TABLE artwork_evidence (
    podcast_id TEXT NOT NULL,
    claim_key TEXT NOT NULL,
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size>0 AND size<=1099511627776),
    verification_status TEXT NOT NULL DEFAULT 'verified' CHECK(verification_status IN ('verified','missing','mismatch','unreadable','ambiguous','unstable','unsupported','held')),
    checked_at INTEGER CHECK(checked_at BETWEEN 0 AND 253402300799999),
    PRIMARY KEY(podcast_id,claim_key),
    FOREIGN KEY(podcast_id,claim_key) REFERENCES path_claims(podcast_id,claim_key)
) STRICT;

CREATE TABLE "intents" (
    txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
    episode_id TEXT NOT NULL UNIQUE REFERENCES episodes(episode_id),
    kind TEXT NOT NULL CHECK(kind IN ('acquire','repair')),
    phase TEXT NOT NULL CHECK(phase IN ('acquiring','prepared','repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup')),
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=0),
    staged_basename TEXT NOT NULL UNIQUE CHECK(length(staged_basename) BETWEEN 1 AND 255 AND substr(staged_basename,1,1)!='.' AND instr(staged_basename,'/')=0 AND instr(staged_basename,char(92))=0 AND instr(staged_basename,char(0))=0),
    stage_mount TEXT,
    stage_device TEXT,
    stage_inode TEXT,
    raw_mount TEXT,
    raw_device TEXT,
    raw_inode TEXT,
    final_name TEXT CHECK(final_name IS NULL OR (length(CAST(final_name AS BLOB)) BETWEEN 1 AND 255 AND substr(final_name,1,1)!='.' AND instr(final_name,'/')=0 AND instr(final_name,char(92))=0 AND instr(final_name,char(0))=0)),
    prepared_size INTEGER CHECK(prepared_size BETWEEN 0 AND 1099511627776),
    prepared_sha256 TEXT CHECK(length(prepared_sha256)=64 AND prepared_sha256 NOT GLOB '*[^0-9a-f]*'),
    prepared_format TEXT CHECK(length(prepared_format) BETWEEN 1 AND 12 AND prepared_format NOT GLOB '*[^a-z0-9]*'),
    final_mount TEXT,
    final_device TEXT,
    final_inode TEXT,
    expected_old_sha256 TEXT CHECK(length(expected_old_sha256)=64 AND expected_old_sha256 NOT GLOB '*[^0-9a-f]*'),
    expected_old_size INTEGER CHECK(expected_old_size BETWEEN 0 AND 1099511627776),
    expected_old_origin TEXT CHECK(expected_old_origin IN ('acquired_final','approved_replacement')),
    damaged_sha256 TEXT CHECK(length(damaged_sha256)=64 AND damaged_sha256 NOT GLOB '*[^0-9a-f]*'),
    damaged_size INTEGER CHECK(damaged_size BETWEEN 0 AND 1099511627776),
    old_mount TEXT,
    old_device TEXT,
    old_inode TEXT,
    preview_expires_at INTEGER CHECK(preview_expires_at BETWEEN 0 AND 253402300799999),
    repair_mode TEXT CHECK(repair_mode IN ('missing-exact','damaged-exact','missing-replacement','damaged-replacement')),
    repair_source_kind TEXT CHECK(repair_source_kind IN ('backup','upstream')),
    repair_source_ref TEXT CHECK(length(repair_source_ref)=64 AND repair_source_ref NOT GLOB '*[^0-9a-f]*'),
    repair_authority TEXT,
    preview_token_sha256 TEXT CHECK(length(preview_token_sha256)=64 AND preview_token_sha256 NOT GLOB '*[^0-9a-f]*'),
    target_dir_mount TEXT,
    target_dir_device TEXT,
    target_dir_inode TEXT,
    reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reserved_bytes BETWEEN 0 AND 1099511627776),
    approved_sha256 TEXT CHECK(length(approved_sha256)=64 AND approved_sha256 NOT GLOB '*[^0-9a-f]*'),
    confirmation_fingerprint TEXT UNIQUE CHECK(length(confirmation_fingerprint)=64 AND confirmation_fingerprint NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_sha256 TEXT CHECK(length(cancel_stage_sha256)=64 AND cancel_stage_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_stage_size INTEGER CHECK(cancel_stage_size BETWEEN 0 AND reserved_bytes),
    cancel_stage_mode INTEGER CHECK(cancel_stage_mode IN (384,416)),
    cancel_stage_stamp TEXT CHECK(length(cancel_stage_stamp) BETWEEN 7 AND 100),
    cancel_raw_sha256 TEXT CHECK(length(cancel_raw_sha256)=64 AND cancel_raw_sha256 NOT GLOB '*[^0-9a-f]*'),
    cancel_raw_size INTEGER CHECK(cancel_raw_size BETWEEN 0 AND 1099511627776),
    cancel_raw_stamp TEXT CHECK(length(cancel_raw_stamp) BETWEEN 7 AND 100),
    held_reason TEXT CHECK(held_reason IS NULL OR (length(held_reason) BETWEEN 1 AND 64 AND held_reason NOT GLOB '*[^a-z0-9-]*')),
    CHECK((cancel_stage_sha256 IS NULL)=(cancel_stage_size IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_mode IS NULL) AND (cancel_stage_sha256 IS NULL)=(cancel_stage_stamp IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_size IS NULL) AND (cancel_raw_sha256 IS NULL)=(cancel_raw_stamp IS NULL)),
    -- An unfinished upstream preview may record both exact scratch proofs
    -- before raw removal. They authorize only private scratch cancellation;
    -- the ready-preview transaction clears them with the raw identity.
    CHECK(phase='repair_cancel_cleanup' OR (cancel_stage_sha256 IS NULL AND cancel_raw_sha256 IS NULL) OR (kind='repair' AND phase='repair_preview' AND repair_source_kind IS 'upstream' AND stage_inode IS NOT NULL AND raw_inode IS NOT NULL AND cancel_stage_sha256 IS NOT NULL AND cancel_stage_size>0 AND cancel_stage_mode IN (384,416) AND cancel_raw_sha256 IS NOT NULL AND cancel_raw_size BETWEEN 1 AND 1099511627776 AND prepared_sha256 IS NULL AND preview_token_sha256 IS NULL AND preview_expires_at IS NULL AND approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(phase!='repair_cancel_cleanup' OR ((stage_inode IS NULL)=(cancel_stage_sha256 IS NULL) AND (raw_inode IS NULL)=(cancel_raw_sha256 IS NULL) AND (prepared_sha256 IS NULL OR (cancel_stage_sha256 IS prepared_sha256 AND cancel_stage_size IS prepared_size AND cancel_stage_mode IN (384,416))))),
    CHECK((stage_mount IS NULL AND stage_device IS NULL AND stage_inode IS NULL) OR (stage_mount IS NOT NULL AND stage_device IS NOT NULL AND stage_inode IS NOT NULL)),
    CHECK((raw_mount IS NULL AND raw_device IS NULL AND raw_inode IS NULL) OR (raw_mount IS NOT NULL AND raw_device IS NOT NULL AND raw_inode IS NOT NULL)),
    CHECK(kind!='acquire' OR phase='acquiring' OR raw_inode IS NULL),
    CHECK((final_mount IS NULL AND final_device IS NULL AND final_inode IS NULL) OR (final_mount IS NOT NULL AND final_device IS NOT NULL AND final_inode IS NOT NULL)),
    CHECK((old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL) OR (old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL)),
    CHECK((kind='acquire' AND phase IN ('acquiring','prepared','published_cleanup')) OR (kind='repair' AND phase IN ('repair_preview','repair_cancel_cleanup','repair_approved','repair_exchanged','repair_abandon_cleanup','published_cleanup'))),
    CHECK(kind!='acquire' OR phase='acquiring' OR (stage_inode IS NOT NULL AND final_name IS NOT NULL AND prepared_size IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_format IS NOT NULL)),
    CHECK(kind!='repair' OR (repair_mode IS NOT NULL AND repair_source_kind IS NOT NULL AND repair_source_ref IS NOT NULL AND repair_authority IS NOT NULL AND target_dir_mount IS NOT NULL AND target_dir_device IS NOT NULL AND target_dir_inode IS NOT NULL AND expected_old_sha256 IS NOT NULL AND expected_old_size IS NOT NULL AND expected_old_size>0 AND expected_old_origin IS NOT NULL AND final_name IS NOT NULL AND reserved_bytes BETWEEN 1 AND 1099511627776 AND (repair_source_kind!='backup' OR reserved_bytes=expected_old_size))),
    CHECK(kind!='repair' OR phase NOT IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NULL AND confirmation_fingerprint IS NULL)),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR (approved_sha256 IS NOT NULL AND confirmation_fingerprint IS NOT NULL AND stage_inode IS NOT NULL AND prepared_sha256 IS NOT NULL AND prepared_size IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL)),
    CHECK(kind!='repair' OR (prepared_sha256 IS NULL OR (prepared_size BETWEEN 1 AND reserved_bytes AND ((repair_mode IN ('missing-exact','damaged-exact') AND prepared_sha256=expected_old_sha256 AND prepared_size=expected_old_size) OR (repair_mode IN ('missing-replacement','damaged-replacement') AND repair_source_kind='upstream' AND (prepared_sha256!=expected_old_sha256 OR prepared_size!=expected_old_size))))) AND (approved_sha256 IS NULL OR approved_sha256=prepared_sha256)),
    CHECK((prepared_sha256 IS NULL)=(prepared_size IS NULL)),
    CHECK(prepared_size IS NULL OR prepared_size>0),
    CHECK(kind!='repair' OR prepared_sha256 IS NULL OR (stage_inode IS NOT NULL AND preview_token_sha256 IS NOT NULL AND preview_expires_at IS NOT NULL AND prepared_format IS NOT NULL)),
    CHECK(kind!='repair' OR phase IN ('repair_preview','repair_cancel_cleanup') OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='upstream' OR prepared_sha256 IS NULL OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR raw_inode IS NULL),
    CHECK(kind!='repair' OR repair_source_kind!='backup' OR repair_mode IN ('missing-exact','damaged-exact')),
    CHECK(kind!='repair' OR repair_mode NOT IN ('missing-exact','missing-replacement') OR (phase!='repair_exchanged' AND old_inode IS NULL AND damaged_sha256 IS NULL AND damaged_size IS NULL)),
    CHECK(kind!='repair' OR repair_mode NOT IN ('damaged-exact','damaged-replacement') OR (old_inode IS NOT NULL AND damaged_sha256 IS NOT NULL AND damaged_size IS NOT NULL AND (damaged_sha256!=expected_old_sha256 OR damaged_size!=expected_old_size)))
) STRICT;

CREATE INDEX repair_preview_expiry ON intents(preview_expires_at) WHERE kind='repair' AND phase='repair_preview' AND held_reason IS NULL;

CREATE TABLE rss_global (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    activation_id TEXT NOT NULL CHECK(length(activation_id)=32 AND activation_id NOT GLOB '*[^0-9a-f]*')
) STRICT;

CREATE TABLE rss_podcasts (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    activation_id TEXT NOT NULL CHECK(length(activation_id)=32 AND activation_id NOT GLOB '*[^0-9a-f]*')
) STRICT;

CREATE TABLE rss_grants (
    grant_id TEXT PRIMARY KEY CHECK(length(grant_id)=32 AND grant_id NOT GLOB '*[^0-9a-f]*'),
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    salt TEXT NOT NULL CHECK(length(salt)=64 AND salt NOT GLOB '*[^0-9a-f]*'),
    verifier TEXT NOT NULL CHECK(length(verifier)=64 AND verifier NOT GLOB '*[^0-9a-f]*'),
    created_at INTEGER NOT NULL CHECK(created_at BETWEEN 0 AND 253402300799999),
    client_label TEXT NOT NULL DEFAULT '' CHECK(length(client_label)<=40 AND length(CAST(client_label AS BLOB))<=160),
    credential_type TEXT NOT NULL DEFAULT 'basic' CHECK(credential_type IN ('basic','url')),
    restore_pending INTEGER NOT NULL DEFAULT 0 CHECK(restore_pending IN (0,1)),
    -- Operator-chosen Basic user name; the stable grant identity stays internal.
    login_name TEXT COLLATE NOCASE CHECK((credential_type='basic')=(login_name IS NOT NULL) AND (login_name IS NULL OR (length(login_name) BETWEEN 1 AND 32 AND login_name NOT GLOB '*[^A-Za-z0-9._-]*'))),
    UNIQUE(podcast_id,login_name)
) STRICT;

CREATE TRIGGER immutable_deletion_intent BEFORE UPDATE ON deletion_intents WHEN
    NEW.podcast_id!=OLD.podcast_id OR NEW.generation!=OLD.generation OR NEW.folder_mount!=OLD.folder_mount OR NEW.folder_device!=OLD.folder_device OR NEW.folder_inode!=OLD.folder_inode OR NEW.approved_at!=OLD.approved_at OR
    (OLD.phase='catalogue' AND NEW.phase!='catalogue') OR
    (OLD.held_reason IS NOT NULL AND NEW.held_reason IS NOT OLD.held_reason AND NOT (OLD.held_reason='identity-or-namespace-unverified' AND NEW.held_reason IS NULL) AND NEW.held_reason IS NOT 'restored-identity-unverified')
BEGIN SELECT RAISE(ABORT,'immutable deletion authorization'); END;

CREATE TABLE media_context_restrictions (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    reason TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 64 AND reason NOT GLOB '*[^a-z0-9-]*')
) STRICT;

CREATE TABLE requalification_retry (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 retry_at INTEGER NOT NULL CHECK(retry_at BETWEEN 0 AND 253402300799999),
 last_ordinal INTEGER NOT NULL CHECK(last_ordinal BETWEEN 1 AND 4294967295)
) STRICT;

CREATE TABLE upstream_retry (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 operation TEXT NOT NULL CHECK(length(operation) BETWEEN 1 AND 64 AND operation NOT GLOB '*[^a-z0-9-]*'),
 failures INTEGER NOT NULL CHECK(failures BETWEEN 1 AND 7),
 retry_at INTEGER NOT NULL CHECK(retry_at BETWEEN 0 AND 253402300799999),
 PRIMARY KEY(podcast_id,operation)
) STRICT;

CREATE TABLE identity_overflow (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 identity_sha256 TEXT NOT NULL CHECK(length(identity_sha256)=64 AND identity_sha256 NOT GLOB '*[^0-9a-f]*'),
 title_sha256 TEXT NOT NULL CHECK(length(title_sha256) IN (0,64) AND title_sha256 NOT GLOB '*[^0-9a-f]*'),
 published_sha256 TEXT NOT NULL CHECK(length(published_sha256) IN (0,64) AND published_sha256 NOT GLOB '*[^0-9a-f]*'),
 partial_locator_sha256 TEXT NOT NULL CHECK(length(partial_locator_sha256) IN (0,64) AND partial_locator_sha256 NOT GLOB '*[^0-9a-f]*'),
 advisory_length INTEGER NOT NULL CHECK(advisory_length>=0),
 -- NULL until an actual complete witness (not merely combined fields).
 source_generation INTEGER CHECK(source_generation>=0),
 partial_source_generation INTEGER NOT NULL CHECK(partial_source_generation>=0),
 ambiguous INTEGER NOT NULL CHECK(ambiguous IN (0,1)),
 PRIMARY KEY(podcast_id,identity_sha256)
) STRICT, WITHOUT ROWID;

CREATE TABLE locator_revalidations (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768)
) STRICT;

CREATE INDEX observation_episode_kind ON observations(podcast_id,episode_id,kind);

CREATE TABLE feed_capacity_limits (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE
) STRICT;

CREATE TABLE capacity_revalidations (
 episode_id TEXT PRIMARY KEY,
 podcast_id TEXT NOT NULL REFERENCES feed_capacity_limits(podcast_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE
) STRICT;

CREATE INDEX capacity_revalidations_scope ON capacity_revalidations(podcast_id);

CREATE TABLE artwork_intents (
    podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id),
    claim_key TEXT NOT NULL CHECK(claim_key='cover.jpg'),
    staged_basename TEXT NOT NULL UNIQUE CHECK(length(staged_basename)=38 AND substr(staged_basename,1,6)='cover-' AND substr(staged_basename,7) NOT GLOB '*[^0-9a-f]*'),
    folder_mount TEXT NOT NULL, folder_device TEXT NOT NULL, folder_inode TEXT NOT NULL,
    stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
    source_generation INTEGER NOT NULL CHECK(source_generation>=0),
    generation INTEGER NOT NULL CHECK(generation>=0),
    snapshot_sha256 TEXT NOT NULL CHECK(length(snapshot_sha256)=64 AND snapshot_sha256 NOT GLOB '*[^0-9a-f]*'),
    sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size INTEGER NOT NULL CHECK(size BETWEEN 1 AND 1099511627776),
    phase TEXT NOT NULL CHECK(phase IN ('staging','prepared','cancel_cleanup','published_cleanup')),
    restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)),
    FOREIGN KEY(podcast_id,claim_key) REFERENCES path_claims(podcast_id,claim_key),
    CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL AND phase='staging') OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL))
) STRICT;

CREATE TABLE protected_originals (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 reason TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 64 AND reason NOT GLOB '*[^a-z0-9-]*')
) STRICT;

CREATE TABLE protected_deletion_dirs (
 podcast_id TEXT PRIMARY KEY REFERENCES deletion_intents(podcast_id) ON DELETE CASCADE,
 folder_mount TEXT NOT NULL, folder_device TEXT NOT NULL, folder_inode TEXT NOT NULL
) STRICT;

CREATE TABLE companion_limits (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE) STRICT;

CREATE TABLE companion_scans (podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE) STRICT;

CREATE TABLE accepted_items (
    podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id),
    item_ordinal INTEGER NOT NULL CHECK(item_ordinal>=0 AND item_ordinal<200000),
    raw_item BLOB NOT NULL CHECK(length(raw_item)<=1099511627776),
    PRIMARY KEY(podcast_id,item_ordinal)
) STRICT;

CREATE TABLE protected_promotions (
 episode_id TEXT PRIMARY KEY REFERENCES protected_originals(episode_id),
 private_mount TEXT NOT NULL, private_device TEXT NOT NULL, private_inode TEXT NOT NULL,
 public_mount TEXT NOT NULL, public_device TEXT NOT NULL, public_inode TEXT NOT NULL,
 file_mount TEXT NOT NULL, file_device TEXT NOT NULL, file_inode TEXT NOT NULL,
 size INTEGER NOT NULL CHECK(size BETWEEN 1 AND 1099511627776),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1))
) STRICT;

CREATE TABLE audio_alternates (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 generation INTEGER NOT NULL CHECK(generation>=0),
 locator TEXT NOT NULL, advisory_length INTEGER NOT NULL CHECK(advisory_length>=0)
) STRICT;

CREATE TABLE archived_alternate_sources (
 episode_id TEXT PRIMARY KEY REFERENCES episodes(episode_id) ON DELETE CASCADE,
 locator TEXT NOT NULL, source_generation INTEGER NOT NULL CHECK(source_generation>=0)
) STRICT;

CREATE TABLE repair_alternate_sources (
 txn_id TEXT PRIMARY KEY REFERENCES intents(txn_id) ON DELETE CASCADE,
 locator TEXT NOT NULL, source_generation INTEGER NOT NULL CHECK(source_generation>=0)
) STRICT;

CREATE TABLE companion_overflow (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT NOT NULL,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 fingerprint TEXT NOT NULL CHECK(length(fingerprint)=64 AND fingerprint NOT GLOB '*[^0-9a-f]*'),
 base_key TEXT NOT NULL CHECK(base_key='' OR (length(base_key)=64 AND base_key NOT GLOB '*[^0-9a-f]*')),
 PRIMARY KEY(podcast_id,episode_id,source_generation,fingerprint,base_key),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE
) STRICT;

CREATE TABLE companion_assets (
 asset_id TEXT PRIMARY KEY CHECK(length(asset_id)=64 AND asset_id NOT GLOB '*[^0-9a-f]*'),
 recognition_key TEXT UNIQUE CHECK(recognition_key IS NULL OR (recognition_key<>asset_id AND length(recognition_key)=64 AND recognition_key NOT GLOB '*[^0-9a-f]*')),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT,
 kind TEXT NOT NULL CHECK(length(kind) BETWEEN 1 AND 64 AND kind NOT GLOB '*[^a-z0-9-]*'),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL, parent_id TEXT,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 retry_at INTEGER NOT NULL DEFAULT 0 CHECK(retry_at BETWEEN 0 AND 253402300799999),
 failed_at INTEGER CHECK(failed_at BETWEEN 0 AND 253402300799999),
 failures INTEGER NOT NULL DEFAULT 0 CHECK(failures BETWEEN 0 AND 2),
    failure_state TEXT NOT NULL DEFAULT 'none' CHECK(failure_state IN ('none','retry','blocked','stale') AND (failure_state='none')=(failures=0)),
 state TEXT NOT NULL CHECK(state IN ('pending','retained','unavailable')),
 sha256 TEXT, effective TEXT,
 storage_kind TEXT NOT NULL DEFAULT 'none' CHECK(storage_kind IN ('none','inline','file')),
 -- Large inline payload last: metadata reads need not cross overflow pages.
 body BLOB,
 file_asset_id TEXT GENERATED ALWAYS AS (CASE WHEN storage_kind='file' THEN asset_id END) VIRTUAL,
 -- Normalize nullable show scope and parent scope for foreign keys. A
 -- chapter image must reference a retained chapter in the same episode.
 role_scope TEXT GENERATED ALWAYS AS (coalesce(episode_id,'')||':'||kind||':'||coalesce(parent_id,'')) VIRTUAL,
 parent_scope TEXT GENERATED ALWAYS AS (coalesce(episode_id,'')||':chapters:') VIRTUAL,
 retained_state TEXT GENERATED ALWAYS AS ('retained') VIRTUAL,
 UNIQUE(asset_id,storage_kind),
 UNIQUE(podcast_id,asset_id),
 UNIQUE(podcast_id,asset_id,role_scope,state),
 UNIQUE(podcast_id,asset_id,role_scope,mime,language,state),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,parent_id,parent_scope,retained_state) REFERENCES companion_assets(podcast_id,asset_id,role_scope,state) ON DELETE CASCADE,
 CHECK((kind='chapter-art')=(parent_id IS NOT NULL)),
 CHECK((failed_at IS NULL)=(failures=0)),
 FOREIGN KEY(file_asset_id) REFERENCES companion_files(asset_id) DEFERRABLE INITIALLY DEFERRED,
 CHECK((state='retained' AND sha256 IS NOT NULL AND length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*' AND ((storage_kind='inline' AND body IS NOT NULL AND length(body) BETWEEN 1 AND 1099511627776 AND substr(locator,1,7)='inline:') OR (storage_kind='file' AND body IS NULL AND kind!='notes' AND substr(locator,1,7)!='inline:'))) OR (state!='retained' AND storage_kind='none' AND body IS NULL AND sha256 IS NULL))
) STRICT;

CREATE TABLE companion_verifications (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 baseline_sha256 TEXT NOT NULL CHECK(length(baseline_sha256)=64 AND baseline_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*'),
 status TEXT NOT NULL CHECK(status IN ('verified','mismatch')),
 checked_at INTEGER NOT NULL CHECK(checked_at BETWEEN 0 AND 253402300799999),
 CHECK((status='verified')=(baseline_sha256=observed_sha256))
) STRICT;

CREATE TABLE companion_declarations (
 declaration_id TEXT PRIMARY KEY CHECK(length(declaration_id)=64 AND declaration_id NOT GLOB '*[^0-9a-f]*'),
 recognition_key TEXT NOT NULL UNIQUE CHECK(recognition_key<>declaration_id AND length(recognition_key)=64 AND recognition_key NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_id TEXT,
 kind TEXT NOT NULL CHECK(length(kind) BETWEEN 1 AND 64 AND kind NOT GLOB '*[^a-z0-9-]*'),
 locator TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL,
 parent_id TEXT,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 hint TEXT NOT NULL DEFAULT '', current_id TEXT CHECK(current_id IS NULL OR current_id<>declaration_id),
 migration_deferred INTEGER NOT NULL DEFAULT 0 CHECK(migration_deferred IN (0,1) AND (migration_deferred=0 OR current_id IS NULL)),
 next_at INTEGER NOT NULL DEFAULT 0 CHECK(next_at BETWEEN 0 AND 253402300799999), retry_at INTEGER NOT NULL DEFAULT 0 CHECK(retry_at BETWEEN 0 AND 253402300799999),
 failed_at INTEGER CHECK(failed_at BETWEEN 0 AND 253402300799999),
 failures INTEGER NOT NULL DEFAULT 0 CHECK(failures BETWEEN 0 AND 2),
    failure_state TEXT NOT NULL DEFAULT 'none' CHECK(failure_state IN ('none','retry','blocked','stale') AND (failure_state='none')=(failures=0)),
 etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '',
 role_scope TEXT GENERATED ALWAYS AS (coalesce(episode_id,'')||':'||kind||':'||coalesce(parent_id,'')) VIRTUAL,
 parent_scope TEXT GENERATED ALWAYS AS (coalesce(episode_id,'')||':chapters:') VIRTUAL,
 retained_state TEXT GENERATED ALWAYS AS ('retained') VIRTUAL,
 UNIQUE(podcast_id,declaration_id),
 UNIQUE(podcast_id,declaration_id,role_scope,mime,language),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,parent_id,parent_scope,retained_state) REFERENCES companion_assets(podcast_id,asset_id,role_scope,state) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,current_id,role_scope,retained_state) REFERENCES companion_assets(podcast_id,asset_id,role_scope,state) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,declaration_id,current_id) REFERENCES companion_version_links(podcast_id,declaration_id,asset_id) DEFERRABLE INITIALLY DEFERRED,
 CHECK((kind='chapter-art')=(parent_id IS NOT NULL)),
 CHECK((failed_at IS NULL)=(failures=0))
) STRICT;

-- A retained association is distinct from its potentially many source
-- observations. Match the exact representation and normalized nullable scope.
CREATE TABLE companion_version_links (
 declaration_id TEXT NOT NULL,
 asset_id TEXT NOT NULL,
 podcast_id TEXT NOT NULL,
 role_scope TEXT NOT NULL, mime TEXT NOT NULL, language TEXT NOT NULL,
 retained_state TEXT GENERATED ALWAYS AS ('retained') VIRTUAL,
 PRIMARY KEY(declaration_id,asset_id),
 UNIQUE(podcast_id,declaration_id,asset_id),
 FOREIGN KEY(podcast_id,declaration_id,role_scope,mime,language) REFERENCES companion_declarations(podcast_id,declaration_id,role_scope,mime,language) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,asset_id,role_scope,mime,language,retained_state) REFERENCES companion_assets(podcast_id,asset_id,role_scope,mime,language,state) ON DELETE CASCADE
) STRICT;

CREATE TABLE companion_versions (
 declaration_id TEXT NOT NULL,
 asset_id TEXT NOT NULL,
 podcast_id TEXT NOT NULL,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 effective TEXT NOT NULL CHECK(length(effective)>0), first_generation INTEGER NOT NULL CHECK(first_generation>=0), last_generation INTEGER NOT NULL CHECK(last_generation>=first_generation),
 PRIMARY KEY(declaration_id,asset_id,source_generation,effective),
 FOREIGN KEY(podcast_id,declaration_id,asset_id) REFERENCES companion_version_links(podcast_id,declaration_id,asset_id) ON DELETE CASCADE
) STRICT;

CREATE TABLE companion_files (
 asset_id TEXT PRIMARY KEY,
 size INTEGER NOT NULL CHECK(size>0 AND size<=1099511627776),
 storage_kind TEXT GENERATED ALWAYS AS ('file') VIRTUAL,
 FOREIGN KEY(asset_id,storage_kind) REFERENCES companion_assets(asset_id,storage_kind) ON DELETE CASCADE
) STRICT;

CREATE TABLE companion_file_intents (
 podcast_id TEXT PRIMARY KEY REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 declaration_id TEXT NOT NULL,
 stage TEXT NOT NULL UNIQUE CHECK(length(stage) BETWEEN 1 AND 100 AND instr(stage,'/')=0 AND instr(stage,char(92))=0 AND stage NOT IN ('.','..')),
 stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
 dir_mount TEXT NOT NULL, dir_device TEXT NOT NULL, dir_inode TEXT NOT NULL,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0), generation INTEGER NOT NULL CHECK(generation>=0),
 effective TEXT NOT NULL, asset_id TEXT, sha256 TEXT,
 size INTEGER CHECK(size BETWEEN 1 AND 1099511627776),
 etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '',
 phase TEXT NOT NULL CHECK(phase IN ('receiving','prepared','duplicate_cleanup')),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)),
 CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL) OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL)),
 FOREIGN KEY(podcast_id,declaration_id) REFERENCES companion_declarations(podcast_id,declaration_id),
 CHECK((phase='receiving' AND asset_id IS NULL AND sha256 IS NULL AND size IS NULL) OR (phase!='receiving' AND stage_inode IS NOT NULL AND asset_id IS NOT NULL AND sha256 IS NOT NULL AND size IS NOT NULL AND length(asset_id)=64 AND asset_id NOT GLOB '*[^0-9a-f]*' AND length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*' AND size>0 AND size<=1099511627776))
) STRICT;

CREATE UNIQUE INDEX companion_file_intent_asset ON companion_file_intents(asset_id) WHERE asset_id IS NOT NULL;

CREATE TABLE companion_file_observations (
 asset_id TEXT PRIMARY KEY REFERENCES companion_files(asset_id) ON DELETE CASCADE,
 observed_sha256 TEXT CHECK(observed_sha256 IS NULL OR (length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*')),
 status TEXT NOT NULL CHECK(status IN ('verified','mismatch','missing','unreadable')),
 checked_at INTEGER NOT NULL CHECK(checked_at BETWEEN 0 AND 253402300799999),
 CHECK((status IN ('verified','mismatch'))=(observed_sha256 IS NOT NULL))
) STRICT;

CREATE TABLE companion_blob_repair_previews (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL UNIQUE,
 podcast_id TEXT NOT NULL UNIQUE REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 generation INTEGER NOT NULL CHECK(generation>=0), source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_sha256!=expected_sha256),
 observed_size INTEGER NOT NULL CHECK(observed_size BETWEEN 0 AND 1099511627776),
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, token_sha256 TEXT NOT NULL CHECK(length(token_sha256)=64 AND token_sha256 NOT GLOB '*[^0-9a-f]*'),
 expires_at INTEGER NOT NULL CHECK(expires_at BETWEEN 0 AND 253402300799999),
 candidate BLOB NOT NULL CHECK(length(candidate)<=1099511627776),
 FOREIGN KEY(podcast_id,asset_id) REFERENCES companion_assets(podcast_id,asset_id) ON DELETE CASCADE
) STRICT;

CREATE TABLE companion_blob_repair_history (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 observed_sha256 TEXT NOT NULL CHECK(length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_sha256!=expected_sha256),
 observed_size INTEGER NOT NULL CHECK(observed_size BETWEEN 0 AND 1099511627776),
 restored_size INTEGER NOT NULL CHECK(restored_size BETWEEN 0 AND 1099511627776),
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, repaired_at INTEGER NOT NULL CHECK(repaired_at BETWEEN 0 AND 253402300799999)
) STRICT;

CREATE TABLE companion_file_repairs (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL UNIQUE REFERENCES companion_files(asset_id),
 podcast_id TEXT NOT NULL UNIQUE REFERENCES podcasts(podcast_id),
 generation INTEGER NOT NULL CHECK(generation>=0), source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 size INTEGER NOT NULL CHECK(size>0 AND size<=1099511627776),
 mode TEXT NOT NULL CHECK(mode IN ('missing-exact','damaged-exact')),
 dir_mount TEXT NOT NULL, dir_device TEXT NOT NULL, dir_inode TEXT NOT NULL,
 old_mount TEXT, old_device TEXT, old_inode TEXT, old_sha256 TEXT,
 old_size INTEGER CHECK(old_size BETWEEN 0 AND 1099511627776),
 stage_mount TEXT, stage_device TEXT, stage_inode TEXT,
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, token_sha256 TEXT, expires_at INTEGER CHECK(expires_at BETWEEN 0 AND 253402300799999),
 phase TEXT NOT NULL CHECK(phase IN ('receiving','preview','approved','cleanup','cancel_cleanup')),
 restored INTEGER NOT NULL DEFAULT 0 CHECK(restored IN (0,1)), held INTEGER NOT NULL DEFAULT 0 CHECK(held IN (0,1)),
 FOREIGN KEY(podcast_id,asset_id) REFERENCES companion_assets(podcast_id,asset_id),
 CHECK((mode='missing-exact' AND old_mount IS NULL AND old_device IS NULL AND old_inode IS NULL AND old_sha256 IS NULL AND old_size IS NULL) OR (mode='damaged-exact' AND old_mount IS NOT NULL AND old_device IS NOT NULL AND old_inode IS NOT NULL AND old_sha256 IS NOT NULL AND old_size IS NOT NULL AND length(old_sha256)=64 AND old_sha256 NOT GLOB '*[^0-9a-f]*' AND old_size BETWEEN 0 AND 1099511627776 AND (old_sha256!=expected_sha256 OR old_size!=size))),
 CHECK((stage_inode IS NULL AND stage_mount IS NULL AND stage_device IS NULL) OR (stage_inode IS NOT NULL AND stage_mount IS NOT NULL AND stage_device IS NOT NULL)),
 CHECK(phase='receiving' OR (stage_inode IS NOT NULL AND token_sha256 IS NOT NULL AND length(token_sha256)=64 AND token_sha256 NOT GLOB '*[^0-9a-f]*' AND expires_at IS NOT NULL))
) STRICT;

CREATE TABLE companion_file_repair_history (
 txn_id TEXT PRIMARY KEY CHECK(length(txn_id)=32 AND txn_id NOT GLOB '*[^0-9a-f]*'),
 asset_id TEXT NOT NULL REFERENCES companion_files(asset_id) ON DELETE CASCADE,
 expected_sha256 TEXT NOT NULL CHECK(length(expected_sha256)=64 AND expected_sha256 NOT GLOB '*[^0-9a-f]*'),
 size INTEGER NOT NULL CHECK(size>0 AND size<=1099511627776),
 mode TEXT NOT NULL CHECK(mode IN ('missing-exact','damaged-exact')),
 observed_sha256 TEXT,
 observed_size INTEGER CHECK(observed_size BETWEEN 0 AND 1099511627776),
 backup_manifest_sha256 TEXT NOT NULL CHECK(length(backup_manifest_sha256)=64 AND backup_manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 authority TEXT NOT NULL, repaired_at INTEGER NOT NULL CHECK(repaired_at BETWEEN 0 AND 253402300799999),
 CHECK((mode='missing-exact' AND observed_sha256 IS NULL AND observed_size IS NULL) OR (mode='damaged-exact' AND observed_sha256 IS NOT NULL AND observed_size IS NOT NULL AND length(observed_sha256)=64 AND observed_sha256 NOT GLOB '*[^0-9a-f]*' AND observed_size BETWEEN 0 AND 1099511627776 AND (observed_sha256!=expected_sha256 OR observed_size!=size)))
) STRICT;

CREATE INDEX companion_asset_parent ON companion_assets(podcast_id,parent_id);

CREATE INDEX companion_ready ON companion_assets(podcast_id,state,retry_at,generation,asset_id);
-- Sparse index for bounded correction of pending retry deadlines.
CREATE INDEX companion_pending_retry ON companion_assets(retry_at,asset_id) WHERE state='pending' AND retry_at>0;

CREATE INDEX companion_rss ON companion_assets(podcast_id,episode_id,state,generation,asset_id);

CREATE INDEX companion_current_order ON companion_assets(podcast_id,episode_id,kind,state,generation DESC,(CASE WHEN mime='text/html' THEN 0 ELSE 1 END),asset_id);

CREATE INDEX companion_content_match ON companion_assets(podcast_id,episode_id,kind,mime,language,parent_id,sha256,state);

CREATE INDEX companion_verification_age ON companion_verifications(checked_at,asset_id);

CREATE INDEX companion_declaration_due ON companion_declarations(podcast_id,source_generation,next_at,retry_at,declaration_id);

CREATE INDEX companion_declaration_current ON companion_declarations(current_id);

CREATE INDEX companion_declaration_parent ON companion_declarations(parent_id);

CREATE INDEX companion_declaration_episode ON companion_declarations(podcast_id,episode_id);

CREATE INDEX companion_blob_repair_history_asset ON companion_blob_repair_history(asset_id);

CREATE INDEX companion_file_repair_history_asset ON companion_file_repair_history(asset_id);

CREATE INDEX companion_version_link_asset ON companion_version_links(asset_id,declaration_id);

CREATE INDEX companion_version_asset ON companion_versions(asset_id,declaration_id);

CREATE INDEX companion_version_podcast ON companion_versions(podcast_id,declaration_id,asset_id);

CREATE INDEX companion_version_order ON companion_versions(declaration_id,last_generation DESC,asset_id);

CREATE VIEW companion_all_verifications AS SELECT asset_id,status,checked_at FROM companion_verifications UNION ALL SELECT asset_id,status,checked_at FROM companion_file_observations;

CREATE TRIGGER preserve_companion_file BEFORE DELETE ON companion_files WHEN NOT EXISTS(
 SELECT 1 FROM companion_assets a JOIN deletion_intents d ON d.podcast_id=a.podcast_id JOIN deletion_files f ON f.podcast_id=d.podcast_id
 WHERE a.asset_id=OLD.asset_id AND d.phase='catalogue' AND d.held_reason IS NULL AND f.exact_name='companion-'||OLD.asset_id||'.asset' AND f.phase='removed') AND NOT EXISTS(
 SELECT 1 FROM companion_removals r WHERE r.asset_id=OLD.asset_id AND r.phase='removed')
BEGIN SELECT RAISE(ABORT,'preserve companion original'); END;

CREATE TABLE wavpack_correction_bindings (
 declaration_id TEXT NOT NULL REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE,
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 base_locator TEXT NOT NULL CHECK(length(CAST(base_locator AS BLOB)) BETWEEN 1 AND 32768),
 PRIMARY KEY(declaration_id,source_generation)
) STRICT;

CREATE TABLE wavpack_base_proofs (
 episode_id TEXT NOT NULL REFERENCES episodes(episode_id) ON DELETE CASCADE,
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768),
 envelope TEXT NOT NULL CHECK(length(envelope)=64 AND envelope NOT GLOB '*[^0-9a-f]*'),
 PRIMARY KEY(episode_id,sha256,source_generation,locator)
) STRICT;

CREATE TABLE wavpack_correction_proofs (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 envelope TEXT NOT NULL CHECK(length(envelope)=64 AND envelope NOT GLOB '*[^0-9a-f]*')
) STRICT;

CREATE INDEX wavpack_correction_assets ON companion_assets(asset_id) WHERE kind='wavpack-correction' AND state='retained';

CREATE INDEX wavpack_correction_declarations ON companion_declarations(podcast_id,declaration_id) WHERE kind='wavpack-correction';

CREATE TABLE companion_clone_rebindings (
 confirmation_sha256 TEXT PRIMARY KEY CHECK(length(confirmation_sha256)=64 AND confirmation_sha256 NOT GLOB '*[^0-9a-f]*'),
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('acquisition','repair')),
 subject TEXT NOT NULL CHECK(length(subject) BETWEEN 1 AND 128),
 manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
 evidence TEXT NOT NULL CHECK(length(evidence) BETWEEN 1 AND 16384),
 confirmed_at INTEGER NOT NULL CHECK(confirmed_at BETWEEN 0 AND 253402300799999)
) STRICT;

CREATE INDEX companion_clone_rebinding_podcast ON companion_clone_rebindings(podcast_id);

CREATE TABLE companion_representation_mimes (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(length(mime) BETWEEN 3 AND 128 AND instr(mime,'/')>1 AND mime NOT GLOB '*[^ -~]*' AND mime=lower(mime))
) STRICT;

CREATE TABLE companion_intent_mimes (
 podcast_id TEXT PRIMARY KEY REFERENCES companion_file_intents(podcast_id) ON DELETE CASCADE,
 mime TEXT NOT NULL CHECK(length(mime) BETWEEN 3 AND 128 AND instr(mime,'/')>1 AND mime NOT GLOB '*[^ -~]*' AND mime=lower(mime))
) STRICT;

CREATE INDEX companion_file_asset_ref ON companion_assets(file_asset_id);
CREATE INDEX companion_role_order ON companion_assets(podcast_id,episode_id,kind,(CASE WHEN kind='chapters' AND storage_kind='inline' AND mime='application/vnd.podlove.simple-chapters+json' THEN 'inline' WHEN kind='chapters' THEN 'external' WHEN kind='notes' AND substr(locator,1,25)='inline:notes:description:' THEN 'description' WHEN kind='notes' AND substr(locator,1,21)='inline:notes:summary:' THEN 'summary' WHEN kind='notes' AND substr(locator,1,21)='inline:notes:encoded:' THEN 'encoded' WHEN kind='notes' AND substr(locator,1,22)='inline:notes:metadata:' THEN 'metadata' ELSE 'legacy' END),state,generation DESC,(CASE WHEN mime='text/html' THEN 0 ELSE 1 END),asset_id) WHERE kind IN ('notes','chapters');

-- What inspecting a retained companion recording established about its bytes.
-- The columns mean the same as final_* of an episode.
CREATE TABLE companion_audio (
 asset_id TEXT PRIMARY KEY REFERENCES companion_assets(asset_id) ON DELETE CASCADE,
 format TEXT NOT NULL CHECK(length(format) BETWEEN 1 AND 64 AND format NOT GLOB '*[^a-z0-9-]*'),
 archived_at INTEGER NOT NULL CHECK(archived_at BETWEEN 0 AND 253402300799999),
 stamp TEXT CHECK(length(stamp) BETWEEN 1 AND 128 AND stamp NOT GLOB '*[^0-9.:]*'),
 scan TEXT CHECK(length(scan) BETWEEN 1 AND 128 AND scan NOT GLOB '*[^0-9:]*'),
 duration INTEGER CHECK(duration BETWEEN 1 AND 315360000000)
) STRICT;

CREATE TABLE companion_intent_audio (
 podcast_id TEXT PRIMARY KEY REFERENCES companion_file_intents(podcast_id) ON DELETE CASCADE,
 format TEXT NOT NULL CHECK(length(format) BETWEEN 1 AND 64 AND format NOT GLOB '*[^a-z0-9-]*'),
 scan TEXT CHECK(length(scan) BETWEEN 1 AND 128 AND scan NOT GLOB '*[^0-9:]*'),
 duration INTEGER CHECK(duration BETWEEN 1 AND 315360000000)
) STRICT;

CREATE TRIGGER preserve_companion_audio_time BEFORE UPDATE OF archived_at ON companion_audio WHEN NEW.archived_at IS NOT OLD.archived_at
BEGIN SELECT RAISE(ABORT,'preserve companion archive time'); END;

-- Where the publisher places further material: images besides the cover,
-- photos of people, trailers, other versions of an episode. Rows follow the
-- feed's order and are replaced with each accepted feed. An empty episode_key
-- denotes the show. declaration_id is NULL while the material is only known,
-- because the operator did not choose to archive it.
CREATE TABLE supplement_roles (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_key TEXT NOT NULL,
 role TEXT NOT NULL CHECK(length(role) BETWEEN 1 AND 64 AND role NOT GLOB '*[^a-z0-9-]*'),
 position INTEGER NOT NULL CHECK(position BETWEEN 0 AND 65535),
 locator TEXT NOT NULL CHECK(length(locator) BETWEEN 1 AND 65536),
 attributes TEXT NOT NULL CHECK(json_valid(attributes) AND length(attributes)<=65536),
 declaration_id TEXT,
 episode_id TEXT GENERATED ALWAYS AS (nullif(episode_key,'')) VIRTUAL,
 PRIMARY KEY(podcast_id,episode_key,role,position),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,declaration_id) REFERENCES companion_declarations(podcast_id,declaration_id) ON DELETE CASCADE
) STRICT;

CREATE INDEX supplement_role_episode ON supplement_roles(podcast_id,episode_id);
CREATE INDEX supplement_role_declaration ON supplement_roles(podcast_id,declaration_id);

-- Removal of one further recording, requested by the operator. The row is the
-- only authority for deleting that single file; 'removed' follows its synced
-- absence. An episode's own recording cannot be named here.
CREATE TABLE companion_removals (
 asset_id TEXT PRIMARY KEY REFERENCES companion_files(asset_id) ON DELETE CASCADE,
 podcast_id TEXT NOT NULL,
 phase TEXT NOT NULL CHECK(phase IN ('unlinking','removed')),
 requested_at INTEGER NOT NULL CHECK(requested_at BETWEEN 0 AND 253402300799999),
 FOREIGN KEY(podcast_id,asset_id) REFERENCES companion_assets(podcast_id,asset_id)
) STRICT;

-- The publisher's current audio address of an archived episode, once it is no
-- longer the archived one. One row per episode: nothing is downloaded or kept
-- because of it. An address counts as a change when a later check, a day or
-- more after it was first seen, still finds it.
CREATE TABLE audio_changes (
 episode_id TEXT PRIMARY KEY,
 podcast_id TEXT NOT NULL,
 locator TEXT NOT NULL CHECK(length(CAST(locator AS BLOB)) BETWEEN 1 AND 32768),
 state TEXT NOT NULL CHECK(state IN ('observed','open','kept','dismissed','settled')),
 seen_at INTEGER NOT NULL CHECK(seen_at BETWEEN 0 AND 253402300799999),
 first_at INTEGER CHECK(first_at BETWEEN 0 AND 253402300799999),
 confirmed_at INTEGER CHECK(confirmed_at BETWEEN 0 AND 253402300799999),
 changes INTEGER NOT NULL DEFAULT 0 CHECK(changes BETWEEN 0 AND 1000000000),
 previous_length INTEGER CHECK(previous_length>0),
 length INTEGER CHECK(length>0),
 described INTEGER NOT NULL DEFAULT 0 CHECK(described IN (0,1)),
 CHECK((first_at IS NULL)=(changes=0) AND (confirmed_at IS NULL)=(changes=0)),
 CHECK(state NOT IN ('open','kept','dismissed') OR changes>0),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE
) STRICT;

CREATE INDEX audio_change_state ON audio_changes(podcast_id,state,seen_at);
CREATE INDEX audio_change_open ON audio_changes(podcast_id,confirmed_at) WHERE state='open';

CREATE TABLE companion_caption_declarations (
 declaration_id TEXT PRIMARY KEY REFERENCES companion_declarations(declaration_id) ON DELETE CASCADE
) STRICT;

-- A publisher role is an association, not a second copy of an image.
-- Empty episode_key denotes the show. Null declaration_id records explicit
-- absence at that scope and generation. Foreign keys prohibit reassociation
-- to a different episode, parent, kind or representation.
CREATE TABLE artwork_roles (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 episode_key TEXT NOT NULL,
 role TEXT NOT NULL CHECK(length(role) BETWEEN 1 AND 64 AND role NOT GLOB '*[^a-z0-9-]*'),
 source_generation INTEGER NOT NULL CHECK(source_generation>=0),
 role_key TEXT NOT NULL,
 declaration_id TEXT,
 fallback_asset_id TEXT,
 fallback_generation INTEGER CHECK(fallback_generation>=0),
 fallback_state TEXT GENERATED ALWAYS AS ('retained') VIRTUAL,
 first_generation INTEGER NOT NULL CHECK(first_generation>=0),
 last_generation INTEGER NOT NULL CHECK(last_generation>=first_generation),
 episode_id TEXT GENERATED ALWAYS AS (nullif(episode_key,'')) VIRTUAL,
 declaration_scope TEXT GENERATED ALWAYS AS (episode_key||':artwork:') VIRTUAL,
 declared_mime TEXT GENERATED ALWAYS AS ('') VIRTUAL,
 declared_language TEXT GENERATED ALWAYS AS ('') VIRTUAL,
 CHECK(role_key=coalesce(declaration_id,'')),
 CHECK((fallback_asset_id IS NULL)=(fallback_generation IS NULL) AND (fallback_asset_id IS NULL OR (declaration_id IS NOT NULL AND fallback_generation<last_generation))),
 FOREIGN KEY(podcast_id,fallback_asset_id,declaration_scope,fallback_state) REFERENCES companion_assets(podcast_id,asset_id,role_scope,state) ON DELETE CASCADE,
 PRIMARY KEY(podcast_id,episode_key,role,source_generation,role_key),
 FOREIGN KEY(podcast_id,episode_id) REFERENCES episodes(podcast_id,episode_id) ON DELETE CASCADE,
 FOREIGN KEY(podcast_id,declaration_id,declaration_scope,declared_mime,declared_language) REFERENCES companion_declarations(podcast_id,declaration_id,role_scope,mime,language) ON DELETE CASCADE
) STRICT;

CREATE UNIQUE INDEX artwork_role_current ON artwork_roles(podcast_id,episode_key,role,last_generation DESC);
CREATE INDEX artwork_role_episode ON artwork_roles(podcast_id,episode_id);
CREATE INDEX artwork_role_declaration ON artwork_roles(podcast_id,declaration_id);
CREATE INDEX artwork_role_fallback ON artwork_roles(podcast_id,fallback_asset_id);

CREATE TABLE admin_labels (
 label_id TEXT PRIMARY KEY CHECK(length(label_id)=32 AND label_id NOT GLOB '*[^0-9a-f]*'),
 name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 64 AND length(CAST(name AS BLOB))<=256),
 name_key TEXT NOT NULL UNIQUE CHECK(length(name_key) BETWEEN 1 AND 64 AND length(CAST(name_key AS BLOB))<=256)
) STRICT;

CREATE TABLE admin_label_assignments (
 podcast_id TEXT NOT NULL REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
 label_id TEXT NOT NULL REFERENCES admin_labels(label_id) ON DELETE CASCADE,
 PRIMARY KEY(podcast_id,label_id)
) STRICT;

CREATE INDEX admin_label_members ON admin_label_assignments(label_id,podcast_id);

CREATE TRIGGER admin_label_limit BEFORE INSERT ON admin_labels WHEN (SELECT count(*) FROM admin_labels)>=128 BEGIN SELECT RAISE(ABORT,'label limit'); END;

CREATE TRIGGER admin_label_assignment_limit BEFORE INSERT ON admin_label_assignments WHEN (SELECT count(*) FROM admin_label_assignments WHERE podcast_id=NEW.podcast_id)>=32 BEGIN SELECT RAISE(ABORT,'assignment limit'); END;

-- Existence probes for operational status never enumerate a complete archive.
CREATE INDEX podcast_operational_active ON podcasts(podcast_id) WHERE paused=0 AND retired=0;
CREATE INDEX podcast_operational_paused ON podcasts(podcast_id) WHERE paused=1 AND retired=0;
CREATE INDEX episode_operational_pending ON episodes(episode_id) WHERE phase IN ('pending','acquiring','prepared');
CREATE INDEX episode_operational_fault ON episodes(episode_id) WHERE phase='held' OR error_code IS NOT NULL OR verification_status IN ('missing','mismatch','unreadable','unstable','ambiguous','unsupported','unbaselined','observed_baseline');
CREATE INDEX companion_operational_unretained ON companion_assets(asset_id) WHERE state!='retained';
CREATE INDEX companion_operational_fault ON companion_verifications(asset_id) WHERE status!='verified';
CREATE INDEX companion_file_operational_fault ON companion_file_observations(asset_id) WHERE status!='verified';
CREATE INDEX episode_operational_unchecked ON episodes(episode_id) WHERE phase='archived' AND (verification_status!='verified' OR checked_at IS NULL);
CREATE INDEX rss_grants_restore_review ON rss_grants(grant_id) WHERE restore_pending=1;
CREATE INDEX intents_restore_review ON intents(txn_id) WHERE held_reason='restored-identity-unverified';
CREATE INDEX deletion_intents_restore_review ON deletion_intents(podcast_id) WHERE held_reason='restored-identity-unverified';
CREATE INDEX artwork_intents_restore_review ON artwork_intents(podcast_id) WHERE restored=1;
CREATE INDEX protected_promotions_restore_review ON protected_promotions(episode_id) WHERE restored=1;
CREATE INDEX companion_file_intents_restore_review ON companion_file_intents(podcast_id) WHERE restored=1;
CREATE INDEX companion_file_repairs_restore_review ON companion_file_repairs(txn_id) WHERE restored=1;
CREATE INDEX episode_observation_age ON episodes(checked_at) WHERE phase='archived' AND checked_at IS NOT NULL;
CREATE INDEX artwork_observation_age ON artwork_evidence(checked_at) WHERE checked_at IS NOT NULL;
CREATE INDEX companion_file_observation_age ON companion_file_observations(checked_at);
CREATE INDEX episode_operational_checked ON episodes(checked_at) WHERE phase='archived' AND verification_status='verified';
CREATE INDEX podcast_operational_restricted ON podcasts(podcast_id) WHERE held_reason IS NOT NULL OR metadata_history_unknown=1 OR index_history_unknown=1;

-- Optional catalogue-only snapshot policy and bounded current result.
-- Absence means not configured; no external mount is required at startup.
CREATE TABLE catalogue_backup_policy (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    weekdays INTEGER NOT NULL CHECK(weekdays BETWEEN 1 AND 127),
    minute_of_day INTEGER NOT NULL CHECK(minute_of_day BETWEEN 0 AND 1439),
    timezone TEXT NOT NULL CHECK(length(CAST(timezone AS BLOB)) BETWEEN 1 AND 128),
    retain_count INTEGER NOT NULL CHECK(retain_count BETWEEN 0 AND 3650),
    next_due INTEGER CHECK(next_due BETWEEN 1 AND 253402300799999),
    last_attempt INTEGER CHECK(last_attempt BETWEEN 1 AND 253402300799999),
    last_success INTEGER CHECK(last_success BETWEEN 1 AND 253402300799999),
    result TEXT NOT NULL CHECK(length(result) BETWEEN 1 AND 64 AND result NOT GLOB '*[^a-z0-9-]*'),
    scheduled_result TEXT NOT NULL DEFAULT 'never' CHECK(length(scheduled_result) BETWEEN 1 AND 64 AND scheduled_result NOT GLOB '*[^a-z0-9-]*'),
    CHECK((enabled=1 AND retain_count>0 AND next_due IS NOT NULL) OR (enabled=0 AND next_due IS NULL)),
    CHECK((result='never')=(last_attempt IS NULL)),
    CHECK(last_success IS NULL OR last_attempt IS NOT NULL)
) STRICT;


-- Private administrator destination and current bounded delivery results.
-- Absence is disabled/unconfigured. No token belongs in URLs or OPML.
CREATE TABLE notification_settings (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    revision TEXT NOT NULL CHECK(length(revision)=32 AND revision NOT GLOB '*[^0-9a-f]*'),
    provider TEXT NOT NULL CHECK(length(provider) BETWEEN 1 AND 64 AND provider NOT GLOB '*[^a-z0-9-]*'),
    endpoint TEXT NOT NULL CHECK(length(CAST(endpoint AS BLOB)) BETWEEN 1 AND 2048 AND substr(endpoint,1,8)='https://' AND instr(endpoint,'?')=0 AND instr(endpoint,'#')=0 AND instr(endpoint,'%')=0),
    token TEXT NOT NULL CHECK(length(CAST(token AS BLOB))<=1024 AND token NOT GLOB '*[^!-~]*' AND instr(token,char(0))=0),
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    recovery INTEGER NOT NULL CHECK(recovery IN (0,1)),
    include_title INTEGER NOT NULL CHECK(include_title IN (0,1)),
    review_required INTEGER NOT NULL CHECK(review_required IN (0,1)),
    -- Waiting choices and quiet podcasts: not sent, sent as they arise, or
    -- summarised once a day at a local time.
    notices TEXT NOT NULL DEFAULT 'off' CHECK(notices IN ('off','each','daily')),
    notices_minute INTEGER NOT NULL DEFAULT 480 CHECK(notices_minute BETWEEN 0 AND 1439),
    notices_zone TEXT NOT NULL DEFAULT 'UTC' CHECK(length(notices_zone) BETWEEN 1 AND 128),
    last_success INTEGER CHECK(last_success BETWEEN 0 AND 253402300799999),
    last_failure INTEGER CHECK(last_failure BETWEEN 0 AND 253402300799999),
    failure TEXT CHECK(length(failure) BETWEEN 1 AND 64 AND failure NOT GLOB '*[^a-z0-9-]*'),
    blocked_until INTEGER CHECK(blocked_until BETWEEN 0 AND 253402300799999),
    test_attempt INTEGER CHECK(test_attempt BETWEEN 0 AND 253402300799999),
    test_not_before INTEGER CHECK(test_not_before BETWEEN 0 AND 253402300799999),
    test_result TEXT CHECK(length(test_result) BETWEEN 1 AND 64 AND test_result NOT GLOB '*[^a-z0-9-]*'),
    CHECK(enabled=0 OR review_required=0),
    CHECK((last_failure IS NULL)=(failure IS NULL)),
    -- A corrected wall clock can put a scheduling deadline before an
    -- earlier observed failure time. Keep those responsibilities separate.
    CHECK(blocked_until IS NULL OR last_failure IS NOT NULL),
    CHECK((test_attempt IS NULL)=(test_result IS NULL)),
    CHECK((test_attempt IS NULL)=(test_not_before IS NULL))
) STRICT;

-- A bounded projection of unresolved actionable evidence, not an event log.
-- Each scope/rule owns one occurrence and at most one pending transition.
CREATE TABLE notification_incidents (
    scope TEXT NOT NULL,
    podcast_id TEXT REFERENCES podcasts(podcast_id) ON DELETE CASCADE,
    rule TEXT NOT NULL CHECK(length(rule) BETWEEN 1 AND 64 AND rule NOT GLOB '*[^a-z0-9-]*'),
    occurrence TEXT NOT NULL UNIQUE CHECK(length(occurrence)=32 AND occurrence NOT GLOB '*[^0-9a-f]*'),
    first_at INTEGER NOT NULL CHECK(first_at BETWEEN 0 AND 253402300799999),
    state TEXT NOT NULL CHECK(state IN ('active','uncertain','resolved')),
    severity INTEGER NOT NULL CHECK(severity IN (1,2)),
    affected_count INTEGER NOT NULL CHECK(affected_count BETWEEN 1 AND 1000000000),
    delivery_revision TEXT NOT NULL CHECK(delivery_revision='' OR (length(delivery_revision)=32 AND delivery_revision NOT GLOB '*[^0-9a-f]*')),
    delivered_severity INTEGER NOT NULL CHECK(delivered_severity BETWEEN 0 AND severity),
    pending TEXT NOT NULL CHECK(pending IN ('','opening','escalation','recovery')),
    due_at INTEGER CHECK(due_at BETWEEN 0 AND 253402300799999),
    event_at INTEGER CHECK(event_at BETWEEN 0 AND 253402300799999),
    attempts INTEGER NOT NULL CHECK(attempts BETWEEN 0 AND 7),
    storage_config_need INTEGER NOT NULL DEFAULT 0 CHECK(storage_config_need>=0),
    storage_media_need INTEGER NOT NULL DEFAULT 0 CHECK(storage_media_need>=0),
    -- What a notice already covers; later evidence is a new occasion.
    evidence_at INTEGER NOT NULL DEFAULT 0 CHECK(evidence_at BETWEEN 0 AND 253402300799999),
    PRIMARY KEY(scope,rule),
    CHECK(rule='storage' OR (storage_config_need=0 AND storage_media_need=0)),
    CHECK(scope=coalesce(podcast_id,'')),
    CHECK((pending='')=(due_at IS NULL) AND (pending='')=(event_at IS NULL)),
    CHECK(pending!='' OR attempts=0),
    CHECK(delivery_revision!='' OR (pending='' AND delivered_severity=0)),
    CHECK((state='resolved')=(pending='recovery')),
    CHECK(pending!='opening' OR delivered_severity=0),
    CHECK(pending!='escalation' OR (severity=2 AND delivered_severity=1)),
    CHECK(pending!='recovery' OR delivered_severity>0)
) STRICT, WITHOUT ROWID;
CREATE INDEX notification_due ON notification_incidents(delivery_revision,due_at,occurrence) WHERE pending!='' AND state!='uncertain';
CREATE INDEX notification_podcast ON notification_incidents(podcast_id) WHERE podcast_id IS NOT NULL;

-- Notification probes walk only sparse fault evidence, not the episode history.
CREATE INDEX notification_media_failure ON episodes(podcast_id,acquisition_failed_at) WHERE acquisition_failures>0;
CREATE INDEX notification_identity_conflict ON observations(podcast_id) WHERE kind='conflict';
CREATE INDEX notification_held_episode ON episodes(podcast_id,error_code) WHERE phase='held';
CREATE INDEX notification_audio_damage ON episodes(podcast_id,verification_status) WHERE phase='archived' AND verification_status IN ('missing','mismatch','unreadable');
CREATE INDEX notification_audio_unknown ON episodes(podcast_id) WHERE phase='archived' AND verification_status NOT IN ('verified','missing','mismatch','unreadable');
CREATE INDEX notification_companion_failure ON companion_assets(podcast_id,failed_at) WHERE failures>0 AND state='pending';
CREATE INDEX notification_companion_refresh ON companion_declarations(podcast_id,failed_at) WHERE failures>0;
CREATE INDEX notification_companion_deferred ON companion_declarations(podcast_id) WHERE migration_deferred=1;

-- A changed locator or source is not proof of recovery, nor may old failed
-- attempts count as attempts of the new source. Only actual success clears it.
CREATE TRIGGER notification_episode_source_changed AFTER UPDATE OF current_locator,locator_source_generation ON episodes
WHEN NEW.acquisition_failures>0 AND (NEW.current_locator IS NOT OLD.current_locator OR NEW.locator_source_generation IS NOT OLD.locator_source_generation)
BEGIN UPDATE episodes SET acquisition_failure_state='stale' WHERE episode_id=NEW.episode_id; END;
CREATE TRIGGER notification_asset_source_changed AFTER UPDATE OF source_generation ON companion_assets
WHEN NEW.failures>0 AND NEW.source_generation!=OLD.source_generation
BEGIN UPDATE companion_assets SET failure_state='stale' WHERE asset_id=NEW.asset_id; END;
CREATE TRIGGER notification_declaration_source_changed AFTER UPDATE OF source_generation ON companion_declarations
WHEN NEW.failures>0 AND NEW.source_generation!=OLD.source_generation
BEGIN UPDATE companion_declarations SET failure_state='stale' WHERE declaration_id=NEW.declaration_id; END;
