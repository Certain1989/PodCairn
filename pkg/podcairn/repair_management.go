package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// These are bounded process-local job views, not approval authority. The
// durable intent and its exact one-use fingerprint remain authoritative.
type repairJobSpec struct {
	authority, source, mode, prior, transaction, token string
}
type repairJobView struct {
	spec                        repairJobSpec
	podcast, episode, operation string
	report                      repairReport
}

func (j schedulerJob) isRepair() bool { return j.repair.authority != "" }
func (j schedulerJob) repairKey() string {
	return "repair:" + j.kind + ":" + j.podcastID + ":" + j.episode + ":" + j.repair.authority + ":" + j.repair.source + ":" + j.repair.mode + ":" + j.repair.prior
}
func (s *archiveScheduler) repairView(id string) (repairJobView, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.repairViews[id]
	return v, s.status[id], ok
}
func (s *archiveScheduler) runRepairJob(job schedulerJob) {
	ctx := job.verifyCtx
	if ctx == nil {
		ctx = s.turnContext()
	}
	limit := verificationTimeout
	if job.kind == "repair-preview" {
		limit = mediaCheckMaximum // includes a download and both checks
	}
	if job.kind == "repair-confirm" && job.repair.mode == repairDefective {
		limit += promotionLimit // the new file is examined once more
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var report repairReport
	var e error
	if job.kind == "repair-preview" && job.repair.source == "upstream" && s.app.Roots != nil {
		if s.retryBlocked(job.podcastID, "media", s.retryNow()) {
			e = errUpstreamDeferred
		}
	}
	if e == nil {
		report, e = executeRepairJob(ctx, s.app, job)
	}
	if errors.Is(e, errUpstreamDeferred) {
		report.Status = jobDeferred
	}
	state := "complete"
	if e != nil {
		state = "failed"
		if errors.Is(ctx.Err(), context.Canceled) {
			state = "cancelled"
		}
	}
	// Never retain a raw locator, private backup path or arbitrary error in a job.
	// Paths were generated at acquisition, but a later source may change the
	// privacy context. Reclassify even these names before displaying them.
	if s.app.Roots != nil {
		report.Path = repairDisplayPath(ctx, s.app.Roots.catalogue, job.podcastID, report.Path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.repairViews[job.id]
	if state != "complete" {
		report.Token = ""
	}
	view.report = report
	view.spec.token = ""
	s.repairViews[job.id] = view
	if state == "complete" && (job.kind == "repair-confirm" || job.kind == "repair-cancel") {
		if prior, ok := s.repairViews[job.repair.prior]; ok {
			prior.report.Token = ""
			prior.report.Status = report.Status
			s.repairViews[job.repair.prior] = prior
		}
	}
	s.finishLocked(job, state)
}
func executeRepairJob(ctx context.Context, app *App, job schedulerJob) (repairReport, error) {
	r := app.Roots
	if r == nil || !validRepairAuthority(job.repair.authority) {
		return repairReport{}, errRepairHeld
	}
	spec := job.repair
	root := r.configuration.RepairBackupDir // operator only, never request input
	switch job.kind {
	case "repair-plan":
		unlock, ok := claimPodcast(ctx, job.podcastID)
		if !ok {
			return repairReport{}, errWriterBusy
		}
		defer unlock()
		report, e := planRepair(ctx, r, job.podcastID, job.episode, root, spec.mode, spec.source, qualifiedRepairExchange)
		e = explainReplacement(r.catalogue, &report, e)
		return report, e
	case "repair-preview":
		report, e := prepareRepairPreview(ctx, r, repairPreviewRequest{
			podcast: job.podcastID, episode: job.episode, backupRoot: root,
			mode: spec.mode, sourceKind: spec.source, authority: spec.authority,
		}, podcastClient(ctx, r.catalogue, app.Client, newRepairBudget(), job.podcastID), qualifiedRepairExchange, nil)
		e = explainReplacement(r.catalogue, &report, e)
		return report, e
	case "repair-confirm":
		aside := approvedAside(ctx, r.catalogue, spec.transaction)
		e := confirmRepair(ctx, r, job.podcastID, job.episode, spec.transaction, spec.token, spec.mode, spec.authority, qualifiedRepairExchange, nil)
		if e != nil {
			return repairReport{}, e
		}
		finishReplacement(ctx, r, job.episode, spec.mode)
		status := "restored"
		if repairReplacement(spec.mode) {
			status = "replaced"
		}
		return repairReport{Episode: job.episode, Status: status, Transaction: spec.transaction, Mode: spec.mode, Source: spec.source, Note: aside.note(r, spec.transaction)}, nil
	case "repair-cancel":
		unlock, ok := claimPodcast(ctx, job.podcastID)
		if !ok {
			return repairReport{}, errWriterBusy
		}
		defer unlock()
		v, e := loadRepair(ctx, r.catalogue, spec.transaction)
		if e != nil || v.podcast != job.podcastID || v.episode != job.episode || v.authority != spec.authority {
			return repairReport{}, errRepairHeld
		}
		if e = cancelRepairPreview(ctx, r, v); e != nil {
			return repairReport{}, e
		}
		return repairReport{Episode: job.episode, Status: "cancelled", Transaction: spec.transaction}, nil
	}
	return repairReport{}, errSettings
}

// No heavy file reads are performed in HTTP handlers. The existing coordinator
// executes all plan, preview, confirmation and cancellation jobs. GET renders
// only the bounded report from that authenticated browser session.
type repairPageData struct {
	CSRF, Podcast, Episode, Job, Operation, State           string
	Report                                                  repairReport
	CanPreview, CanConfirm, CanCancel, CanStop, Replacement bool
	Defective                                               bool // the original is kept privately
}

func (app *App) repairScope(w http.ResponseWriter, r *http.Request) (string, string, string, bool) {
	authority := browserRepairAuthority(csrfToken(r))
	if app.Roots == nil || app.scheduler == nil || authority == "" {
		http.NotFound(w, r)
		return "", "", "", false
	}
	podcast, ok := app.resolve(w, r)
	if !ok {
		return "", "", "", false
	}
	episode := r.PathValue("episode")
	if !validRootBinding(episode) {
		http.NotFound(w, r)
		return "", "", "", false
	}
	if _, e := loadVerificationTarget(r.Context(), app.Roots.catalogue, podcast, episode); e != nil {
		http.NotFound(w, r)
		return "", "", "", false
	}
	return podcast, episode, authority, true
}
func (app *App) handleRepairPage(w http.ResponseWriter, r *http.Request) {
	podcast, episode, _, ok := app.repairScope(w, r)
	if !ok {
		return
	}
	v, e := loadVerificationTarget(r.Context(), app.Roots.catalogue, podcast, episode)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	app.render(w, r, "repair.html", repairPageData{CSRF: csrfToken(r), Podcast: publicID(podcast), Episode: episode, Defective: v.protected})
}
func (app *App) handleRepairAction(w http.ResponseWriter, r *http.Request) {
	podcast, episode, authority, ok := app.repairScope(w, r)
	if !ok {
		return
	}
	action := r.PathValue("action")
	if action != "plan" && action != "preview" && action != "confirm" && action != "cancel" {
		http.NotFound(w, r)
		return
	}
	spec := repairJobSpec{authority: authority}
	if action == "plan" {
		spec.mode, spec.source = field(r, "mode"), field(r, "source")
		if spec.mode != "missing-exact" && spec.mode != "damaged-exact" && (spec.mode != repairDefective || spec.source != "upstream") || spec.source != "backup" && spec.source != "upstream" {
			app.managementRefusal(w, r, badRequestText, 400, "/problems")
			return
		}
	} else {
		spec.prior = field(r, "job")
		if !validRootBinding(spec.prior) {
			app.managementRefusal(w, r, "Check the file first, then start the repair from its result.", 400, "/problems")
			return
		}
		view, state, found := app.scheduler.repairView(spec.prior)
		if !found || state != "complete" || view.spec.authority != authority || view.podcast != podcast || view.episode != episode {
			app.managementRefusal(w, r, "The result of this check is no longer available. Check the file again.", 409, "/problems")
			return
		}
		view.report.Path = repairDisplayPath(r.Context(), app.Roots.catalogue, podcast, view.report.Path)
		spec.mode, spec.source = view.report.Mode, view.report.Source
		if action == "preview" {
			if view.operation != "repair-plan" || (view.report.Status != "exact-backup-available" && view.report.Status != "upstream-candidate-eligible") || view.report.Path == "" {
				app.managementRefusal(w, r, "Check the file first. A repair can only start when the check found a usable copy.", 409, "/problems")
				return
			}
		} else {
			if view.operation != "repair-preview" || view.report.Status != "awaiting-confirmation" || view.report.Token == "" {
				app.managementRefusal(w, r, "This preview is no longer available. Check the file again.", 409, "/problems")
				return
			}
			spec.transaction, spec.token = view.report.Transaction, view.report.Token
			if action == "confirm" {
				expires, e := time.Parse(time.RFC3339Nano, view.report.Expires)
				if e != nil || !time.Now().Before(expires) || view.report.Path == "" || field(r, "mode") != spec.mode || field(r, "confirm") != "yes" {
					app.managementRefusal(w, r, "Look at the current preview and approve that one.", 409, "/problems")
					return
				}
			}
		}
	}
	// Reject unknown/duplicated fields. No path, URL, digest or candidate bytes
	// are accepted from a browser form.
	allowed := map[string]bool{"csrf": true}
	if action == "plan" {
		allowed["mode"] = true
		allowed["source"] = true
	} else {
		allowed["job"] = true
		if action == "confirm" {
			allowed["mode"] = true
			allowed["confirm"] = true
		}
	}
	for k, v := range r.PostForm {
		if !allowed[k] || len(v) != 1 {
			app.managementRefusal(w, r, badRequestText, 400, "/problems")
			return
		}
	}
	ids, e := app.scheduler.enqueue([]schedulerJob{{kind: "repair-" + action, podcastID: podcast, episode: episode, repair: spec}})
	if e != nil {
		app.managementRefusal(w, r, "PodCairn is busy, so the repair was not started. Try again shortly.", 503, "/problems")
		return
	}
	http.Redirect(w, r, "/jobs/"+ids[0], http.StatusSeeOther)
}
func (app *App) handleRepairJobView(w http.ResponseWriter, r *http.Request, id string, view repairJobView, state string) {
	if view.spec.authority != browserRepairAuthority(csrfToken(r)) {
		http.NotFound(w, r)
		return
	}
	view.report.Path = repairDisplayPath(r.Context(), app.Roots.catalogue, view.podcast, view.report.Path)
	data := repairPageData{CSRF: csrfToken(r), Podcast: publicID(view.podcast), Episode: view.episode, Job: id, Operation: view.operation, State: state, Report: view.report}
	if state == "complete" {
		data.CanPreview = view.operation == "repair-plan" && (view.report.Status == "exact-backup-available" || view.report.Status == "upstream-candidate-eligible") && view.report.Path != ""
		if view.operation == "repair-preview" && view.report.Status == "awaiting-confirmation" && view.report.Token != "" {
			expires, e := time.Parse(time.RFC3339Nano, view.report.Expires)
			data.CanCancel = true
			data.CanConfirm = e == nil && time.Now().Before(expires) && view.report.Path != ""
			data.Replacement = repairReplacement(view.report.Mode)
		}
	}
	data.Defective = view.report.Mode == repairDefective
	data.CanStop = (state == "queued" || state == "running") && (view.operation == "repair-plan" || view.operation == "repair-preview")
	// The raw one-use token stays in the bounded server-side view.
	data.Report.Token = ""
	app.render(w, r, "repair.html", data)
}

func repairDisplayPath(ctx context.Context, c *catalogue, podcast, path string) string {
	ctx, closeMetadata := withMetadataScope(ctx)
	defer closeMetadata()
	if path == "" {
		return ""
	}
	var safe string
	if e := c.read(ctx, func(conn *sql.Conn) error {
		meta, e := catalogueMeta(ctx, conn, podcast)
		if e != nil {
			return e
		}
		if e = c.classify(ctx, conn, podcast, &meta); e != nil {
			return e
		}
		safe = publicText(&meta, path, "")
		return nil
	}); e != nil {
		return ""
	}
	return safe
}
