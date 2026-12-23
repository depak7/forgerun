package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/depak7/forgerun/internal/store"
	"github.com/depak7/forgerun/internal/task"
)

const (
	// summaryTimeout bounds waiting for the agent's summary: a push goes
	// ahead without one.
	summaryTimeout = time.Minute
	// pushTimeout bounds pushing a thread, once the summary is in.
	pushTimeout = 4 * time.Minute
)

// sessionJSON is a thread's session: whether its VM is open.
type sessionJSON struct {
	Open      bool       `json:"open"`
	Busy      bool       `json:"busy"`       // a turn or a summary is running in it
	IdleUntil *time.Time `json:"idle_until"` // when it closes if left idle; null if busy or never
}

func (s *Server) sessionOf(thread string) sessionJSON {
	if s.sessions == nil {
		return sessionJSON{}
	}
	info := s.sessions.Session(thread)
	out := sessionJSON{Open: info.Open, Busy: info.Busy}
	if !info.IdleUntil.IsZero() {
		t := info.IdleUntil.UTC()
		out.IdleUntil = &t
	}
	return out
}

// threadTasks loads a thread by its ID (its first task's), writing a 404
// if there's no such thread.
func (s *Server) threadTasks(w http.ResponseWriter, r *http.Request) ([]store.Record, bool) {
	id := r.PathValue("id")
	thread, err := s.store.ThreadTasks(r.Context(), id)
	if err != nil {
		s.internalError(w, r, err)
		return nil, false
	}
	if len(thread) == 0 || thread[0].ID != id {
		writeError(w, http.StatusNotFound, "no thread "+id)
		return nil, false
	}
	return thread, true
}

// getSession serves GET /api/threads/{id}/session.
func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.threadTasks(w, r); !ok {
		return
	}
	writeData(w, http.StatusOK, s.sessionOf(r.PathValue("id")))
}

// endSession serves POST /api/threads/{id}/end: close the thread's session
// now. The work in progress is kept; the next message reopens it.
func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.threadTasks(w, r); !ok {
		return
	}
	if s.sessions == nil {
		writeError(w, http.StatusConflict, "this thread has no open session")
		return
	}
	switch err := s.sessions.CloseSession(r.PathValue("id")); {
	case errors.Is(err, task.ErrNoSession):
		writeError(w, http.StatusConflict, "this thread has no open session")
	case errors.Is(err, task.ErrSessionBusy):
		writeError(w, http.StatusConflict, "the session is busy; end it when the current step finishes")
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeData(w, http.StatusOK, s.sessionOf(r.PathValue("id")))
	}
}

// pushThread serves POST /api/threads/{id}/push {"pr": bool}: push every
// unpushed change in the thread to its branch as one commit, and open its
// pull request if asked (or refresh the one it has). It answers with the
// thread's tasks.
func (s *Server) pushThread(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PR bool `json:"pr"` // open a pull request if the thread has none
	}
	if !decodeBody(w, r, &req) {
		return
	}
	thread, ok := s.threadTasks(w, r)
	if !ok {
		return
	}
	id := thread[0].ID
	if s.prs == nil {
		writeError(w, http.StatusBadRequest, "this server can't push (it has no GITHUB_TOKEN)")
		return
	}
	latest := thread[len(thread)-1]
	if !latest.State.Terminal() {
		writeError(w, http.StatusConflict, "push when the current step finishes")
		return
	}
	if _, busy := s.pushing.LoadOrStore(id, struct{}{}); busy {
		writeError(w, http.StatusConflict, "this thread is already being pushed")
		return
	}
	defer s.pushing.Delete(id)

	var ids, patches, requests []string
	for _, t := range thread {
		requests = append(requests, t.Prompt)
		if t.State != task.Succeeded || !t.HasDiff || t.Pushed {
			continue
		}
		diff, err := s.store.Diff(r.Context(), t.ID)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		ids, patches = append(ids, t.ID), append(patches, diff)
	}
	pr := latest.PR
	base, prBase := thread[0].BaseCommit, thread[0].BaseBranch
	if f := thread[0].FolderID; f != "" {
		var handoff string
		var ok bool
		if base, prBase, handoff, ok = s.folderPush(w, r, thread[0]); !ok {
			return
		}
		if handoff != "" && pr.Branch == "" { // the work at handoff goes first, once
			patches = append([]string{handoff}, patches...)
		}
	}
	openOnly := req.PR && pr.Number == 0 && pr.Branch != "" // the branch is pushed; only the pull request is new
	if len(patches) == 0 && !openOnly {
		writeError(w, http.StatusConflict, "nothing to push: every change in this thread is already on its branch")
		return
	}

	// The push goes on even if the client goes away: it's the user's work.
	ctx := context.WithoutCancel(r.Context())
	wantPR := req.PR || pr.Number > 0
	var summary string
	if wantPR && s.sessions != nil {
		// The agent's own summary of the conversation becomes the description.
		sctx, cancel := context.WithTimeout(ctx, summaryTimeout)
		var err error
		summary, err = s.sessions.Summarize(sctx, id)
		cancel()
		if err != nil && !errors.Is(err, task.ErrNoSession) {
			s.log.Warn("no summary for the pull request", "thread", id, "err", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	pub, err := s.prs.Publish(ctx, task.PublishRequest{
		ThreadID: id, Repo: thread[0].Repo, BaseCommit: base, Patches: patches, PRBase: prBase,
		Summary: summary, Requests: requests, OpenPR: req.PR, Branch: pr.Branch, PRNumber: pr.Number,
	})
	push := store.Push{LatestID: latest.ID, Summary: summary, PR: store.PullRequest{
		Requested: wantPR || pr.Requested,
		URL:       cmp.Or(pub.PRURL, pr.URL), Number: cmp.Or(pub.PRNumber, pr.Number), Branch: cmp.Or(pub.Branch, pr.Branch),
	}}
	if pub.Branch != "" { // the commit reached the branch, even if the pull request then failed
		push.Pushed = ids
	}
	if err != nil {
		push.PR.Error = err.Error()
	}
	if rerr := s.store.RecordPush(ctx, id, push); rerr != nil {
		s.internalError(w, r, rerr)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	updated, err := s.store.ThreadTasks(ctx, id)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]taskJSON, len(updated))
	for i, t := range updated {
		out[i] = toJSON(t)
	}
	writeData(w, http.StatusOK, out)
}

// folderPush is what pushing a folder's thread needs: the commit the
// folder was on (which must be on GitHub), the branch it was on, for the
// pull request, and its uncommitted work at handoff, which goes on that
// commit before the turns' changes. It writes the error response itself if
// the folder can't be pushed.
func (s *Server) folderPush(w http.ResponseWriter, r *http.Request, first store.Record) (base, branch, handoff string, ok bool) {
	f, err := s.store.GetFolder(r.Context(), first.FolderID)
	if err != nil {
		s.internalError(w, r, err)
		return "", "", "", false
	}
	if f.Repo == "" {
		writeError(w, http.StatusBadRequest, "this folder isn't from a GitHub repo, so there's nowhere to push: take its changes from the diff")
		return "", "", "", false
	}
	if first.BaseCommit != f.Base { // the folder had uncommitted work
		if handoff, err = s.store.FolderDiff(r.Context(), f.ID); err != nil {
			s.internalError(w, r, err)
			return "", "", "", false
		}
		if handoff == "" {
			writeError(w, http.StatusConflict, "the folder's uncommitted work at handoff isn't known yet; push after its first turn has run")
			return "", "", "", false
		}
	}
	return f.Base, f.Branch, handoff, true
}
