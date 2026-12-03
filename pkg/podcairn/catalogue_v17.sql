-- Local administrative grouping; independent of publisher and RSS evidence.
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
PRAGMA user_version=17;
