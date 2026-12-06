package podcairn

import (
	"context"
	"database/sql"
)

func recordPublisherProjection(ctx context.Context, tx *sql.Tx, podcast, episode string, source, generation int64, ep EpisodeEntry) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO publisher_episode_projection(podcast_id,episode_id,source_generation,generation,title,description,observed_published,observed_subms) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(episode_id) DO UPDATE SET source_generation=excluded.source_generation,generation=excluded.generation,title=excluded.title,description=excluded.description,observed_published=excluded.observed_published,observed_subms=excluded.observed_subms WHERE publisher_episode_projection.podcast_id=excluded.podcast_id`, podcast, episode, source, generation, ep.Title, ep.Description, dbTime(ep.PubDate), dbSubms(ep.PubDate))
	return err
}

// Only descriptive display uses the latest corroborated observation. Acquisition
// filters, media names, original provenance and archive ordering use the
// original episode fields. Existing disclosure classification remains required.
const publisherDisplayTitleSQL = `coalesce((SELECT nullif(d.title,'') FROM publisher_episode_projection d WHERE d.episode_id=e.episode_id AND d.podcast_id=e.podcast_id),e.title)`
const publisherDisplayDescriptionSQL = `coalesce((SELECT d.description FROM publisher_episode_projection d WHERE d.episode_id=e.episode_id AND d.podcast_id=e.podcast_id),e.description)`
