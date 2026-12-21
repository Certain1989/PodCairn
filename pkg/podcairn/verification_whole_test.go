package podcairn

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// One press checks a whole podcast, also when it needs several bounded steps,
// and other jobs run in between.
func TestVerifyWholePodcastInSteps(t *testing.T) {
	ctx := t.Context()
	r, _, _, id, _ := deletionFixture(t)
	// More small companions than one step may look at.
	const companions = 2*maxVerificationRows + 5
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		for i := range companions {
			body := []byte("synthetic note " + strings.Repeat("x", i))
			if _, e := tx.Exec(`INSERT INTO companion_assets(asset_id,podcast_id,kind,locator,mime,language,source_generation,generation,state,storage_kind,body,sha256) VALUES(?,?,'notes','inline:notes:description:synthetic-'||?,'text/plain','',0,0,'retained','inline',?,?)`, catalogueDigest(body), id, i, body, catalogueDigest(body)); e != nil {
				return e
			}
		}
		return nil
	}))
	app := &App{Roots: r, DataDir: anchorDir(r.media), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	app.scheduler = s
	jobs, e := s.enqueue([]schedulerJob{{kind: "verify", podcastID: id}})
	catMust(t, e)
	job := jobs[0]
	other, e := s.enqueue([]schedulerJob{{kind: "refresh", podcastID: strings.Repeat("0", 32)}})
	catMust(t, e)
	step := func() {
		t.Helper()
		next, ok := s.pop()
		if !ok {
			t.Fatal("nothing queued while the verification is", s.jobStatus(job))
		}
		s.runJob(next)
	}
	step()
	if state := s.jobStatus(job); state != "running" || !strings.HasPrefix(s.jobInfo(job).verificationSummary, "64 of ") {
		t.Fatal("first step:", state, s.jobInfo(job).verificationSummary)
	}
	step()
	if s.jobStatus(other[0]) == "queued" {
		t.Fatal("verification kept another job waiting")
	}
	for s.jobStatus(job) == "running" {
		step()
	}
	summary := s.jobInfo(job).verificationSummary
	if s.jobStatus(job) != "complete" || !strings.Contains(summary, "coverage: complete; audio checked: 2; companions checked: 134") {
		t.Fatal(s.jobStatus(job), summary)
	}

	// A verification between two steps can still be cancelled.
	ids, e := s.enqueue([]schedulerJob{{kind: "verify", podcastID: id}})
	catMust(t, e)
	step()
	if !s.cancelVerify(ids[0]) || s.jobStatus(ids[0]) != "cancelled" || len(s.queue) != 0 {
		t.Fatal("verification between steps not cancelled")
	}
}

// New files are verified without a request and without spending the budget of
// the regular pass.
func TestVerificationCatchUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _, _, _, _ := deletionFixture(t)
	unchecked := func() (n int) {
		catMust(t, r.catalogue.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
			return q.QueryRowContext(ctx, `SELECT count(*) FROM episodes WHERE phase='archived' AND checked_at IS NULL`).Scan(&n)
		}))
		return n
	}
	if unchecked() != 2 {
		t.Fatal("fixture already verified")
	}
	// The regular pass of this interval is over.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return exactlyOne(tx.Exec(`UPDATE archive SET verification_started=?,verification_pass_complete=1`, time.Now().UnixMilli()))
	}))
	app := &App{Roots: r, DataDir: anchorDir(r.media), Client: fixtureHTTP(nil), Tmpl: loadTemplates(), Heartbeat: NewPollHeartbeat()}
	s := newScheduler(ctx, app)
	s.verifyInterval = time.Hour
	app.scheduler = s
	stopped := make(chan struct{})
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE podcasts SET paused=1`)
		return e
	}))
	go func() { defer close(stopped); s.runNative(time.Hour, time.Hour) }()
	defer func() { cancel(); <-stopped }()
	deadline := time.Now().Add(20 * time.Second)
	for unchecked() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("new files not verified:", unchecked())
		}
		time.Sleep(20 * time.Millisecond)
	}
	var bytes int64
	catMust(t, r.catalogue.read(context.WithValue(ctx, catalogueQueuedContext{}, true), func(q *sql.Conn) error {
		return q.QueryRowContext(ctx, `SELECT verification_bytes FROM archive`).Scan(&bytes)
	}))
	if bytes != 0 {
		t.Fatal("catch-up spent the regular budget")
	}
}
