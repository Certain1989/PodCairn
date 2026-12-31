package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const bulkTTL = 10 * time.Minute
const bulkSessionLimit = 16
const bulkTargetLimit = maxQueuedJobs
const bulkReady = "Ready"

type bulkTarget struct {
	ID                 string
	Generation, Source uint64
}
type bulkResult struct {
	Target       bulkTarget
	Outcome, Job string
}
type bulkState struct {
	Revision, Action string
	Targets          []bulkTarget
	Results          []bulkResult
	Preview, Running bool
	Expires          time.Time
	Credential       bulkCredential // what a bulk publication creates, never a secret
}
type bulkSessions struct {
	mu     sync.Mutex
	states map[string]bulkState
}

func (s *bulkSessions) expire() {
	for k, v := range s.states {
		if !v.Running && !time.Now().Before(v.Expires) {
			delete(s.states, k)
		}
	}
}
func cloneBulk(v bulkState) bulkState {
	v.Targets = slices.Clone(v.Targets)
	v.Results = slices.Clone(v.Results)
	return v
}
func (s *bulkSessions) read(session string) (bulkState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if session == "" {
		return bulkState{}, errSettings
	}
	return cloneBulk(s.states[session]), nil
}
func (s *bulkSessions) replace(session, revision string, v bulkState) (bulkState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if len(v.Targets) > bulkTargetLimit || len(v.Results) > bulkTargetLimit {
		return v, errSettings
	}
	if session == "" || s.states[session].Revision != revision {
		return v, errManagementChanged
	}
	if _, ok := s.states[session]; !ok && len(s.states) >= bulkSessionLimit {
		return v, errQueueBusy
	}
	if s.states == nil {
		s.states = map[string]bulkState{}
	}
	id, e := randomName("")
	if e != nil {
		return v, e
	}
	v.Revision = id
	v.Expires = time.Now().Add(bulkTTL)
	s.states[session] = cloneBulk(v)
	return v, nil
}

// The claim rotates the revision before actions start. Completing a claimed
// batch needs no second entropy allocation and does not permit replay.
func (s *bulkSessions) complete(session string, v bulkState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.states[session]
	if !ok || !old.Running || old.Revision != v.Revision || len(v.Results) > bulkTargetLimit {
		return errManagementChanged
	}
	v.Running = false
	v.Preview = false
	v.Targets = nil
	v.Expires = time.Now().Add(bulkTTL)
	s.states[session] = cloneBulk(v)
	return nil
}
func (t bulkTarget) encoded() string { return fmt.Sprintf("%s:%d:%d", t.ID, t.Generation, t.Source) }
func parseBulkTarget(raw string) (bulkTarget, error) {
	var t bulkTarget
	p := strings.Split(raw, ":")
	if len(p) != 3 || !validRootBinding(p[0]) {
		return t, errSettings
	}
	g, e := strconv.ParseUint(p[1], 10, 63)
	if e != nil {
		return t, errSettings
	}
	sg, e := strconv.ParseUint(p[2], 10, 63)
	if e != nil {
		return t, errSettings
	}
	return bulkTarget{p[0], g, sg}, nil
}
func bulkEligible(m PodcastMeta, t bulkTarget, action string) string {
	if m.Generation != t.Generation || m.SourceGeneration != t.Source {
		return "Skipped: the podcast changed; select it again"
	}
	if m.Deleting {
		return "Skipped: the podcast is being deleted"
	}
	switch action {
	case "verify", bulkPublish, bulkApprove:
		return ""
	case "refresh":
		if m.Paused || m.Retired {
			return "Skipped: paused or unsubscribed"
		}
	case "pause":
		if m.Retired || m.Paused {
			return "Skipped: already paused, or unsubscribed"
		}
	case "resume":
		if m.Retired || !m.Paused {
			return "Skipped: already active, or unsubscribed"
		}
	default:
		return "Skipped: this action doesn’t exist"
	}
	return ""
}
func bulkActionValid(a string) bool {
	return a == "refresh" || a == "verify" || a == "pause" || a == "resume" || a == bulkPublish || a == bulkApprove
}
func bulkObservation(ctx context.Context, c *catalogue, t bulkTarget, action string) (PodcastMeta, string) {
	m, e := loadCatalogueMeta(ctx, c, t.ID)
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return m, "Skipped: the podcast no longer exists"
		}
		return m, "Not started: PodCairn is busy. Try again shortly"
	}
	reason := bulkEligible(m, t, action)
	if reason == "" && (action == bulkPublish || action == bulkApprove) {
		if e = c.read(ctx, func(q *sql.Conn) error {
			reason, e = bulkDistributionReason(ctx, q, t.ID, action)
			return e
		}); e != nil {
			reason = "Not started: PodCairn is busy. Try again shortly"
		}
	}
	return m, reason
}
func (app *App) applyBulk(ctx context.Context, state bulkState) ([]bulkResult, []bulkIssued) {
	var issued []bulkIssued
	out := make([]bulkResult, 0, len(state.Results))
	for _, preview := range state.Results {
		r := preview
		t := r.Target
		if r.Outcome != bulkReady {
			out = append(out, r)
			continue
		}
		if ctx.Err() != nil {
			r.Outcome = "Not started: the page was closed or took too long"
			out = append(out, r)
			continue
		}
		_, reason := bulkObservation(ctx, app.Roots.catalogue, t, state.Action)
		if reason != "" {
			r.Outcome = reason
			out = append(out, r)
			continue
		}
		switch state.Action {
		case "refresh", "verify":
			// Refresh rechecks both generations in the scheduler. Verification deliberately
			// retains the existing identity-scoped, current-evidence semantics (including
			// coalescing with single-target requests); generation is checked at admission.
			ids, e := app.scheduler.enqueue([]schedulerJob{{kind: state.Action, podcastID: t.ID, generation: t.Generation, sourceGeneration: t.Source}})
			if e != nil {
				r.Outcome = "Not started: PodCairn is busy. Try again shortly"
			} else {
				r.Job = ids[0]
				r.Outcome = "Started"
			}
		case "pause", "resume":
			changed, e := setCataloguePause(ctx, app.Roots, t.ID, state.Action == "pause", &t)
			if e == nil {
				if changed {
					app.scheduler.cancelPodcast(t.ID)
					if c, ok := app.Client.(*checkedClient); ok {
						c.http.CloseIdleConnections()
					}
					app.Heartbeat.Forget(t.ID)
				}
				if state.Action == "resume" {
					app.checkResumed(ctx, t.ID)
				}
				r.Outcome = "Saved"
			} else {
				r.Outcome = "Not saved: the podcast is busy or changed in the meantime"
			}
		case bulkPublish:
			var v bulkIssued
			if v, r.Outcome = app.bulkPublish(ctx, t, state.Credential); v.podcast != "" {
				issued = append(issued, v)
			}
		case bulkApprove:
			r.Outcome = app.bulkApprove(ctx, t)
		default:
			r.Outcome = "Not started: this action doesn’t exist"
		}
		out = append(out, r)
	}
	return out, issued
}

type bulkRow struct {
	ID, Title, State, Value, Outcome, Job string
	Selected                              bool
}
type bulkView struct {
	liveView
	CSRF, Revision, Action, Label, After, Next, First string
	Rows, Selected, Results                           []bulkRow
	Labels                                            []labelOption
	Preview, Running                                  bool
	Count, Limit                                      int
	Issued                                            []bulkIssued
	Credential                                        bulkCredential
	Distribution                                      bool
}

func bulkURL(label, after string) string {
	q := url.Values{}
	if label != "" {
		q.Set("label", label)
	}
	if after != "" {
		q.Set("after", after)
	}
	if len(q) == 0 {
		return "/bulk"
	}
	return "/bulk?" + q.Encode()
}
func bulkPageQuery(r *http.Request) (label, after string, e error) {
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil {
		return "", "", errSettings
	}
	for k, v := range q {
		if (k != "label" && k != "after") || len(v) != 1 {
			return "", "", errSettings
		}
	}
	label, after = q.Get("label"), q.Get("after")
	if !validLabelFilter(label) || (after != "" && !validRootBinding(after)) {
		return "", "", errSettings
	}
	return
}
func readBulkPage(ctx context.Context, c *catalogue, state bulkState, label, after string) (bulkView, error) {
	return captureStable(ctx, c, func(ctx context.Context, s *managementCapture) (bulkView, error) {
		return captureBulkPage(ctx, s, state, label, after)
	})
}

func captureBulkPage(ctx context.Context, s *managementCapture, state bulkState, label, after string) (bulkView, error) {
	v := bulkView{liveView: newLiveView(state.Running), Revision: state.Revision, Action: state.Action, Label: label, After: after, First: bulkURL(label, ""), Preview: state.Preview, Running: state.Running, Count: len(state.Targets), Limit: bulkTargetLimit, Credential: state.Credential}
	var e error
	v.Labels, e = labelOptions(ctx, s, label)
	if e != nil {
		return v, e
	}
	chosen := map[string]bool{}
	for _, t := range state.Targets {
		chosen[t.ID] = true
	}
	var ids []string
	e = s.read(ctx, func(q *sql.Conn) error {
		var e error
		ids, e = labelIDPage(ctx, q, after, label, subscriptionPageSize+1)
		return e
	})
	if e != nil {
		return v, e
	}
	if len(ids) > subscriptionPageSize {
		ids = ids[:subscriptionPageSize]
		v.Next = bulkURL(label, ids[len(ids)-1])
	}
	// One connection begins every capture this page shows.
	wanted := append([]string(nil), ids...)
	for _, t := range state.Targets {
		wanted = append(wanted, t.ID)
	}
	for _, res := range state.Results {
		wanted = append(wanted, res.Target.ID)
	}
	starts, failed, e := s.beginMetadata(ctx, wanted)
	if e != nil {
		return v, e
	}
	cache := map[string]bulkRow{}
	row := func(id string) (bulkRow, error) {
		if r, ok := cache[id]; ok {
			return r, nil
		}
		if e := failed[id]; e != nil {
			return bulkRow{}, e
		}
		ctx, closeMetadata := withMetadataScope(ctx)
		defer closeMetadata()
		m, e := s.finishMetadata(ctx, id, starts[id])
		if e != nil {
			return bulkRow{}, e
		}
		r := bulkRow{ID: id, Title: publicMeta(m).Title, State: subscriptionState(m), Value: (bulkTarget{id, m.Generation, m.SourceGeneration}).encoded(), Selected: chosen[id]}
		cache[id] = r
		return r, nil
	}
	// Results and selected targets remain visible independently of the current filter.
	for _, t := range state.Targets {
		r, e := row(t.ID)
		if errors.Is(e, sql.ErrNoRows) {
			r = bulkRow{ID: t.ID, Title: "Podcast no longer exists"}
		} else if e != nil {
			return v, e
		}
		r.Value = t.encoded()
		v.Selected = append(v.Selected, r)
	}
	for _, res := range state.Results {
		r, e := row(res.Target.ID)
		if errors.Is(e, sql.ErrNoRows) {
			r = bulkRow{ID: res.Target.ID, Title: "Podcast no longer exists"}
		} else if e != nil {
			return v, e
		}
		r.Outcome = res.Outcome
		r.Job = res.Job
		v.Results = append(v.Results, r)
	}
	for _, id := range ids {
		r, e := row(id)
		if e != nil {
			return v, e
		}
		v.Rows = append(v.Rows, r)
	}
	return v, s.check(ctx)
}
func (app *App) handleBulk(w http.ResponseWriter, r *http.Request) {
	if app.Roots == nil || app.scheduler == nil {
		http.NotFound(w, r)
		return
	}
	ctx, c := r.Context(), app.Roots.catalogue
	session := csrfToken(r)
	state, e := app.bulk.read(session)
	if e != nil {
		http.Error(w, "Your session has ended. Reload the page.", 403)
		return
	}
	label, after, e := bulkPageQuery(r)
	if e != nil {
		http.Error(w, "This page of the list doesn’t exist.", 400)
		return
	}
	if r.Method == http.MethodPost {
		for k, v := range r.PostForm {
			switch k {
			case "csrf", "operation", "revision", "label", "after", "action", "credential_type", "client", "username":
				if len(v) != 1 {
					http.Error(w, badRequestText, 400)
					return
				}
			case "target", "remove":
			default:
				http.Error(w, badRequestText, 400)
				return
			}
		}
		label, after = field(r, "label"), field(r, "after")
		if !validLabelFilter(label) || (after != "" && !validRootBinding(after)) {
			http.Error(w, "This page of the list doesn’t exist.", 400)
			return
		}
		if state.Running || len(r.PostForm["revision"]) != 1 || field(r, "revision") != state.Revision {
			http.Error(w, "The selection changed in the meantime. Reload the page.", 409)
			return
		}
		operation := field(r, "operation")
		switch operation {
		case "add":
			if len(r.PostForm["target"]) > subscriptionPageSize {
				http.Error(w, "Too many podcasts were selected at once.", 400)
				return
			}
			seen := map[string]bool{}
			for _, t := range state.Targets {
				seen[t.ID] = true
			}
			for _, raw := range r.PostForm["target"] {
				t, e := parseBulkTarget(raw)
				if e != nil {
					http.Error(w, badRequestText, 400)
					return
				}
				if seen[t.ID] {
					continue
				}
				seen[t.ID] = true
				state.Targets = append(state.Targets, t)
			}
			if len(state.Targets) > bulkTargetLimit {
				http.Error(w, "At most 200 podcasts can be selected. The selection was not changed.", 409)
				return
			}
			state.Results = nil
			state.Preview = false
		case "add-all":
			if e = addMatchingTargets(ctx, c, &state, label); errors.Is(e, errBudget) {
				app.managementRefusal(w, r, "More than 200 podcasts match. Choose a label, or add them page by page.", 409, bulkURL(label, after))
				return
			} else if e != nil {
				app.unavailablePage(w, r, "The podcasts could not be read.")
				return
			}
			state.Results = nil
			state.Preview = false
		case "remove":
			if len(r.PostForm["remove"]) > bulkTargetLimit {
				http.Error(w, badRequestText, 400)
				return
			}
			remove := map[string]bool{}
			for _, id := range r.PostForm["remove"] {
				if !validRootBinding(id) {
					http.Error(w, badRequestText, 400)
					return
				}
				remove[id] = true
			}
			state.Targets = slices.DeleteFunc(state.Targets, func(t bulkTarget) bool { return remove[t.ID] })
			state.Results = nil
			state.Preview = false
		case "clear":
			state = bulkState{Revision: state.Revision}
		case "preview":
			action := field(r, "action")
			if !bulkActionValid(action) || len(state.Targets) == 0 {
				app.managementRefusal(w, r, "Select at least one podcast and what to do with it.", 400, "/bulk")
				return
			}
			state.Credential = bulkCredential{}
			if action == bulkPublish {
				credential, ok := bulkCredentialForm(r)
				if !ok {
					app.managementRefusal(w, r, "Choose a kind of login. The client name must not look like a password or address, and a username has 1 to 32 letters, digits, dots, hyphens or underscores.", 400, "/bulk")
					return
				}
				state.Credential = credential
			}
			if (action == bulkPublish || action == bulkApprove) && app.rss == nil {
				app.managementRefusal(w, r, "Private RSS is not available in this installation.", 409, "/bulk")
				return
			}
			state.Action = action
			state.Preview = true
			state.Results = nil
			for _, t := range state.Targets {
				_, reason := bulkObservation(ctx, c, t, action)
				if reason == "" {
					reason = bulkReady
				}
				state.Results = append(state.Results, bulkResult{Target: t, Outcome: reason})
			}
		case "apply":
			if !state.Preview || !bulkActionValid(state.Action) || len(state.Results) != len(state.Targets) {
				app.managementRefusal(w, r, "Look at the preview of this selection first.", 409, "/bulk")
				return
			}
			state.Preview = false
			state.Running = true
			state, e = app.bulk.replace(session, state.Revision, state)
			if e != nil {
				app.managementRefusal(w, r, "The selection changed in the meantime, so nothing was started.", 409, "/bulk")
				return
			}
			ended := false
			defer func() {
				if !ended {
					// A fault. The page must not show it as running for good.
					for i := range state.Results {
						state.Results[i].Outcome = "Not known; look at Activity"
					}
					_ = app.bulk.complete(session, state)
				}
			}()
			checking("bulk")
			var issued []bulkIssued
			state.Results, issued = app.applyBulk(ctx, state)
			ended = true
			e = app.bulk.complete(session, state)
			if len(issued) != 0 {
				// The only time these secrets are shown, whatever else failed.
				app.showIssued(w, r, session, label, after, issued)
				return
			}
			if e != nil {
				app.managementRefusal(w, r, "Some of it may have been started. Look at Activity.", 409, "/bulk")
				return
			}
			http.Redirect(w, r, bulkURL(label, after), 303)
			return
		default:
			http.Error(w, badRequestText, 400)
			return
		}
		_, e = app.bulk.replace(session, state.Revision, state)
		if e != nil {
			http.Error(w, "The selection was not saved. Reload the page, then try again.", 409)
			return
		}
		http.Redirect(w, r, bulkURL(label, after), 303)
		return
	}
	v, e := readBulkPage(ctx, c, state, label, after)
	if e != nil {
		app.unavailablePage(w, r, "The selection could not be read.")
		return
	}
	v.CSRF, v.Distribution = session, app.rss != nil
	for i := range v.Results {
		if id := v.Results[i].Job; id != "" {
			state := app.scheduler.jobStatus(id)
			if state == "queued" || state == "running" {
				v.liveView = newLiveView(true)
			}
			status := jobWords(state)
			if status == "" {
				status = "Started; the result is no longer known"
				v.Results[i].Job = ""
			}
			v.Results[i].Outcome = status
		}
	}
	app.render(w, r, "bulk.html", v)
}
