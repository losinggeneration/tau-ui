package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

const (
	// lifecycleTimeout bounds the whole request and must stay below the HTTP
	// server's WriteTimeout so the reply can still be written.
	lifecycleTimeout = 50 * time.Second
	// restartStopBudget covers the session-preserving stop and the wait for
	// exit; the saved-session launch gets whatever remains.
	restartStopBudget = 20 * time.Second
)

// restartSupported reports whether c's coordinator can stop a worker while
// keeping its session and then launch that saved session again.
func restartSupported(c *client.CoordinatedClient) bool {
	return slices.Contains(c.Welcome().Operations, coord.OperationSavedSessionLaunch)
}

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
	// Once a stop is sent, finish the sequence even if the browser goes away,
	// so a restart isn't abandoned between stop and resume.
	detached := r.WithContext(context.WithoutCancel(r.Context()))
	var next *coord.Instance
	err := a.rpc(detached, lifecycleTimeout, func(ctx context.Context, c *client.CoordinatedClient) error {
		target, err := lifecycleTarget(ctx, c, id, session)
		if op == "resume" {
			// Resume targets a Done instance, the opposite of stop and restart.
			target, err = resumableTarget(ctx, c, id, session)
		}
		if err != nil {
			return err
		}
		if op == "stop" {
			return stopWorker(ctx, c, target)
		}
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

func lifecycleTarget(ctx context.Context, c *client.CoordinatedClient, id, session string) (coord.Instance, error) {
	items, err := c.ListInstances(ctx)
	if err != nil {
		return coord.Instance{}, err
	}
	i := slices.IndexFunc(items, func(inst coord.Instance) bool { return inst.ID == id })
	if i < 0 || items[i].LinkState == coord.LinkExited {
		return coord.Instance{}, errors.New("This instance is no longer running. Nothing was sent.")
	}
	if items[i].SessionID != session {
		return coord.Instance{}, errors.New("This instance switched sessions. Open the active session first.")
	}
	return items[i], nil
}

func stopWorker(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) error {
	if err := c.StopInstance(ctx, target.ID); err != nil {
		return err
	}
	if err := waitExit(ctx, c, target.ID); err != nil {
		return fmt.Errorf("Tau accepted the stop, but the worker hasn't exited yet (%v). Check the instance list.", err)
	}
	return nil
}

func savedSessionStartOptions(c *client.CoordinatedClient, target coord.Instance) ([]client.StartOption, error) {
	if !target.Unsafe {
		return nil, nil
	}
	if !slices.Contains(c.Welcome().Operations, coord.TypeStartUnsafeInstance) {
		return nil, errors.New("This Tau daemon can't launch saved sessions without the sandbox.")
	}
	return []client.StartOption{client.Unsafe()}, nil
}

// startSavedSession resumes target's saved session where target ran. A
// worker on another node resumes there. If that node asks for a trust
// decision, the worker ran without one, so it resumes without one: a restart
// never grants trust.
func startSavedSession(ctx context.Context, c *client.CoordinatedClient, target coord.Instance, opts []client.StartOption) (*coord.Instance, error) {
	if target.Node == "" {
		return c.StartNamedSavedSession(ctx, target.CWD, target.SessionID, target.Name, opts...)
	}
	start := client.NodeStart{Node: target.Node, Directory: target.CWD, SessionID: target.SessionID, Name: target.Name, RequestID: c.NewStartRequestID(), Unsafe: target.Unsafe}
	started, err := c.StartOnNode(ctx, start)
	if e, ok := errors.AsType[*coord.Error](err); ok && e.Code == coord.CodeTrustRequired {
		start.Trust = coord.TrustNo
		started, err = c.StartOnNode(ctx, start)
	}
	return started.Instance, err
}

func restartWorker(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) (*coord.Instance, error) {
	// Check that the daemon can resume the session before stopping anything.
	if !restartSupported(c) {
		return nil, errors.New("This Tau daemon can't restart instances. Restart the daemon with the current Tau version. Nothing was stopped.")
	}
	if target.SessionID == "" || !filepath.IsAbs(target.CWD) {
		return nil, errors.New("This instance has no saved session to resume. Nothing was stopped.")
	}
	opts, err := savedSessionStartOptions(c, target)
	if err != nil {
		return nil, fmt.Errorf("%w Nothing was stopped.", err)
	}
	stopCtx, cancel := context.WithTimeout(ctx, restartStopBudget)
	defer cancel()
	if err := c.StopInstanceForRestart(stopCtx, target.ID, target.SessionID); err != nil {
		if errors.Is(err, client.ErrOutcomeUnknown) {
			return nil, err // result explains; nothing is resumed or resent
		}
		return nil, fmt.Errorf("Tau didn't stop the worker: %v", err)
	}
	if err := waitExit(stopCtx, c, target.ID); err != nil {
		return nil, fmt.Errorf("Tau accepted the restart, but the worker hasn't exited yet (%v). Session %s was not resumed; check the instance list before opening it.", err, target.SessionID)
	}
	inst, err := startSavedSession(ctx, c, target, opts)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		// Don't wrap: result would replace this with the generic notice.
		return nil, fmt.Errorf("The worker stopped, but Tau may or may not have resumed session %s. Check the instance list before trying again. Nothing was resent.", target.SessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("The worker stopped, but Tau couldn't resume session %s: %v. Its work is saved; resume it from the Tau TUI.", target.SessionID, err)
	}
	return inst, nil
}

// resumableTarget checks that id is a Done instance still running the
// session its card offered, so resume starts what the list shows.
func resumableTarget(ctx context.Context, c *client.CoordinatedClient, id, session string) (coord.Instance, error) {
	items, err := c.ListInstances(ctx)
	if err != nil {
		return coord.Instance{}, err
	}
	i := slices.IndexFunc(items, func(inst coord.Instance) bool { return inst.ID == id })
	if i < 0 {
		return coord.Instance{}, errors.New("This instance left Tau's list, so its session can't be resumed from here. Nothing was started.")
	}
	if items[i].LinkState != coord.LinkExited {
		return coord.Instance{}, errors.New("This instance is already running. Nothing was started.")
	}
	if items[i].SessionID != session {
		return coord.Instance{}, errors.New("This instance switched sessions. Reload the list and resume the session it shows now.")
	}
	return items[i], nil
}

// resumeWorker starts a worker for a Done instance's saved session, in the
// directory the instance ran in. The Done card stays listed, the way a
// restart leaves its instance behind, and the session continues in the new
// worker.
func resumeWorker(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) (*coord.Instance, error) {
	if !restartSupported(c) {
		return nil, errors.New("This Tau daemon can't launch saved sessions. Restart the daemon with the current Tau version. Nothing was started.")
	}
	if target.SessionID == "" || !filepath.IsAbs(target.CWD) {
		return nil, errors.New("This instance has no saved session to resume.")
	}
	opts, err := savedSessionStartOptions(c, target)
	if err != nil {
		return nil, fmt.Errorf("%w Nothing was started.", err)
	}
	inst, err := startSavedSession(ctx, c, target, opts)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		// Don't wrap: result would replace this with the generic notice.
		return nil, fmt.Errorf("Tau may or may not have resumed session %s. Check the instance list before trying again.", target.SessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("Tau couldn't resume session %s: %v. Its work is saved; resume it from the Tau TUI.", target.SessionID, err)
	}
	return inst, nil
}

// resumeElsewhere opens a session the current worker can't take over and
// returns its instance. It returns empty when the current worker should switch.
func resumeElsewhere(ctx context.Context, c *client.CoordinatedClient, current, ref string) (string, error) {
	id, project, err := c.LocateSession(ctx, ref, "")
	if err != nil {
		return "", err
	}
	items, err := c.ListInstances(ctx)
	if err != nil {
		return "", err
	}
	target, launch := resumeTarget(items, current, id, project)
	if !launch {
		return target, nil
	}
	inst, err := c.StartSavedSession(ctx, project, id)
	if err != nil {
		return "", err
	}
	return inst.ID, nil
}

// resumeTarget picks the worker already running id. Without one, a worker
// in another project can't switch to it, so the session needs its own.
func resumeTarget(items []coord.Instance, current, id, project string) (target string, launch bool) {
	var currentCWD string
	for _, inst := range items {
		if inst.SessionID == id && inst.LinkState != coord.LinkExited {
			return inst.ID, false
		}
		if inst.ID == current {
			currentCWD = inst.CWD
		}
	}
	return "", currentCWD != project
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
