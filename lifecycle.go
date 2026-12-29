package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

const (
	// resumeTimeout covers Tau launching a worker for a saved session, or a
	// worker loading one it switches to. The worker loads the whole session
	// before it answers, which a large one on a slow machine makes take
	// minutes; a current Tau gives such a launch the same ten minutes.
	resumeTimeout = 10 * time.Minute
	// restartStopBudget covers the session-preserving stop and the wait for
	// exit before the saved-session launch.
	restartStopBudget = 20 * time.Second
	// stopTimeout bounds a plain stop, whose worker exits within seconds.
	stopTimeout = 50 * time.Second
)

// lifecycle stops, restarts, or resumes one worker. No step is retried: a
// mutation whose outcome is unknown is reported, never resent.
func (a app) lifecycle(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	op, session := r.PostForm.Get("op"), r.PostForm.Get("session")
	if (op != "stop" && op != "restart" && op != "resume") || session == "" {
		result(w, "", errors.New("Choose stop, restart, or resume and the session to act on."))
		return
	}
	id := r.PathValue("id")
	timeout := stopTimeout
	if op != "stop" {
		timeout = restartStopBudget + resumeTimeout
	}
	// Once a stop is sent, finish the sequence even if the browser goes away,
	// so a restart isn't abandoned between stop and resume.
	detached := r.WithContext(context.WithoutCancel(r.Context()))
	var next *coord.Instance
	err := a.rpc(detached, timeout, func(ctx context.Context, c *client.CoordinatedClient) error {
		if op == "stop" {
			return stopWorker(ctx, c, id, session)
		}
		target, err := lifecycleTarget(ctx, c, id)
		if err != nil {
			return err
		}
		target.SessionID = session
		if op == "restart" {
			next, err = restartWorker(ctx, c, target)
			return err
		}
		next, err = resumeWorker(ctx, c, target)
		return err
	})
	if err != nil {
		result(w, "", err)
		return
	}
	p, scoped := a.projects.get(r.PostForm.Get("project"))
	switch {
	case op == "resume":
		// Resuming is about the instance it starts, so open that one, not
		// the conversation the card was clicked from. It keeps the project
		// scope of the card that started it.
		opened := ""
		if next != nil {
			opened = "/worker/" + url.PathEscape(next.ID)
			if scoped {
				opened += "?project=" + url.QueryEscape(p.ID)
			}
		}
		w.Header().Set("HX-Redirect", opened)
	case op == "stop" && r.PostForm.Get("active") == id:
		// The open conversation is gone. A card in a project's list keeps
		// the sidebar on that project.
		location := "/"
		if scoped {
			location = "/projects/" + url.PathEscape(p.ID)
		}
		w.Header().Set("HX-Redirect", location)
	case r.PostForm.Get("active") == id:
		// The page restarted the conversation it shows. Its next poll finds
		// the replacement and the page moves there in place, as other tabs
		// do, so the draft and unsent attachments stay.
		w.Header().Set("HX-Trigger", "instanceListRefresh, conversationRefresh")
	default:
		// Keep the current conversation (and its unsent attachments) in place.
		w.Header().Set("HX-Trigger", "instanceListRefresh")
	}
	w.WriteHeader(http.StatusOK)
}

// lifecycleTarget finds the instance a card acted on, for where it ran. Tau
// checks the rest: whether the worker still runs, and for a restart, whether
// it still runs the session the card showed.
func lifecycleTarget(ctx context.Context, c *client.CoordinatedClient, id string) (coord.Instance, error) {
	items, err := c.ListInstances(ctx)
	if err != nil {
		return coord.Instance{}, err
	}
	i := slices.IndexFunc(items, func(inst coord.Instance) bool { return inst.ID == id })
	if i < 0 {
		return coord.Instance{}, errInstanceGone
	}
	return items[i], nil
}

var errInstanceGone = errors.New("This instance left Tau's list. Nothing was sent.")

// stopWorker stops instance id while it runs session. Tau refuses the stop
// when the worker switched to another session.
func stopWorker(ctx context.Context, c *client.CoordinatedClient, id, session string) error {
	if err := c.StopInstanceInSession(ctx, id, session); err != nil {
		switch {
		case hasTauCode(err, coord.CodeConflict):
			return errors.New(sessionSwitched + " Nothing was stopped.")
		case hasTauCode(err, coord.CodeNotFound):
			return errInstanceGone
		}
		return err
	}
	if err := waitExit(ctx, c, id); err != nil {
		return fmt.Errorf("Tau accepted the stop, but the worker hasn't exited yet (%v). Check the instance list.", err)
	}
	return nil
}

func restartWorker(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) (*coord.Instance, error) {
	// Stopping a worker Tau can't bring back would leave nothing running.
	if err := c.CheckResume(target); err != nil {
		return nil, fmt.Errorf("Tau can't restart this instance: %v. Nothing was stopped.", err)
	}
	stopCtx, cancel := context.WithTimeout(ctx, restartStopBudget)
	defer cancel()
	if err := c.StopInstanceForRestart(stopCtx, target.ID, target.SessionID); err != nil {
		if errors.Is(err, client.ErrOutcomeUnknown) {
			return nil, err // result explains; nothing is resumed or resent
		}
		if hasTauCode(err, coord.CodeConflict) {
			// Tau refused: the worker no longer runs the session the card showed.
			return nil, errors.New(sessionSwitched + " Nothing was stopped.")
		}
		return nil, fmt.Errorf("Tau didn't stop the worker: %v", err)
	}
	if err := waitExit(stopCtx, c, target.ID); err != nil {
		return nil, fmt.Errorf("Tau accepted the restart, but the worker hasn't exited yet (%v). Session %s was not resumed; check the instance list before opening it.", err, target.SessionID)
	}
	inst, err := c.ResumeInstance(ctx, target)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		// Don't wrap: result would replace this with the generic notice.
		return nil, fmt.Errorf("The worker stopped, but Tau may or may not have resumed session %s. Check the instance list before trying again. Nothing was resent.", target.SessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("The worker stopped, but Tau couldn't resume session %s: %v. Its work is saved; resume it from the Tau TUI.", target.SessionID, err)
	}
	return inst, nil
}

// resumeWorker starts a worker for the saved session a Done card showed, in
// the directory and on the node the instance ran. The Done card stays
// listed, the way a restart leaves its instance behind. A worker already
// running the session is opened instead.
func resumeWorker(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) (*coord.Instance, error) {
	if err := c.CheckResume(target); err != nil {
		return nil, fmt.Errorf("Tau can't resume this instance: %v. Nothing was started.", err)
	}
	inst, err := c.ResumeInstance(ctx, target)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		// Don't wrap: result would replace this with the generic notice.
		return nil, fmt.Errorf("Tau may or may not have resumed session %s. Check the instance list before trying again.", target.SessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("Tau couldn't resume session %s: %v. Its work is saved; resume it from the Tau TUI.", target.SessionID, err)
	}
	return inst, nil
}

// resumeSession opens the saved session ref and returns the worker that
// shows it. A worker already running it is opened as it is. Otherwise
// current switches to it, unless Tau says the session belongs to another
// project; then it starts a worker of its own, on the Tau host in the
// session's project. A worker on another node resumes from that machine's
// saved sessions, which the Tau host can't locate, so ref is a canonical
// ID from the History list and its refusal is final.
func resumeSession(ctx context.Context, c *client.CoordinatedClient, current, ref, expected string) (string, error) {
	items, err := c.ListInstances(ctx)
	if err != nil {
		return "", err
	}
	id, project := ref, ""
	at := slices.IndexFunc(items, func(inst coord.Instance) bool { return inst.ID == current })
	if (at < 0 || items[at].Node == "") && c.CanLocateSession() {
		if id, project, err = c.LocateSession(ctx, ref, ""); err != nil {
			return "", err
		}
	}
	if i := slices.IndexFunc(items, func(inst coord.Instance) bool { return inst.SessionID == id && inst.LinkState != coord.LinkExited }); i >= 0 {
		return items[i].ID, nil
	}
	args := map[string]string{"id": id, "expected_session_id": expected}
	if err := call(ctx, c, current, "resume_session", args, nil); !hasTauCode(err, "other_project") || project == "" {
		return current, err
	}
	inst, err := c.StartSavedSession(ctx, project, id)
	if err != nil {
		return "", err
	}
	return inst.ID, nil
}

// waitExit polls until id is gone or marked exited, like the coordinated TUI.
func waitExit(ctx context.Context, c *client.CoordinatedClient, id string) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		items, err := c.ListInstances(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(items, func(inst coord.Instance) bool { return inst.ID == id && inst.LinkState != coord.LinkExited }) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
