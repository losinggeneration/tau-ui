package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

// nodeStartTimeout covers a start on another node: the sync or session
// copy before it, which takes as long as copying the project or session
// there, and the worker loading a saved session it resumes.
const nodeStartTimeout = 10 * time.Minute

// startNodes lists where the start panel can start an instance: this machine
// first, then each configured node. It's nil when there's nowhere else.
func startNodes(ctx context.Context, c *client.CoordinatedClient) ([]coord.Node, error) {
	if !c.CanStartOnNodes() || !c.CanListNodes() {
		return nil, nil
	}
	nodes, err := c.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("Couldn't list other machines: %w", err)
	}
	if len(nodes) < 2 {
		return nil, nil
	}
	return nodes, nil
}

// nodeTrust is the start panel's question when a node won't start an
// untrusted project without an answer.
type nodeTrust struct {
	Node, RequestID string
	Sync            *coord.SyncReport
	// Copy is the session a start from another machine's session copied,
	// which the answer resumes instead of copying again.
	Copy string
}

// startOnNode starts an instance in cwd on node, syncing cwd there first
// unless the form asks to use the node's copy. With session_id and
// session_node, it resumes a copy of that machine's saved session, and node
// may be empty for this machine. A trust_required refusal asks the person,
// and their answer resends the start under the same request ID so it can't
// start a second instance.
func (a app) startOnNode(w http.ResponseWriter, r *http.Request, node, cwd string) {
	if r.PostForm.Get("trust") == "cancel" {
		result(w, "Nothing was started.", nil)
		return
	}
	start := client.NodeStart{
		Node:      node,
		Directory: cwd,
		NoSync:    r.PostForm.Get("sync") == "no",
		RequestID: r.PostForm.Get("request_id"),
		Trust:     r.PostForm.Get("trust"),
		Unsafe:    r.PostForm.Get("unsafe") != "",

		SessionID:   r.PostForm.Get("session_id"),
		SessionNode: r.PostForm.Get("session_node"),
	}
	if copied := r.PostForm.Get("copy"); copied != "" {
		start.SessionID, start.SessionNode = copied, ""
	}
	var started client.NodeStarted
	err := a.rpc(r, nodeStartTimeout, func(ctx context.Context, c *client.CoordinatedClient) (err error) {
		if start.RequestID == "" {
			start.RequestID = c.NewStartRequestID()
		}
		started, err = c.StartOnNode(ctx, start)
		return err
	})
	if e, ok := errors.AsType[*coord.Error](err); ok && e.Code == coord.CodeTrustRequired {
		trust := nodeTrust{Node: node, RequestID: start.RequestID, Sync: started.Sync}
		if started.Pull != nil {
			trust.Copy = started.Pull.Copy
		}
		render(w, "node-trust", trust)
		return
	}
	if err != nil {
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Redirect", a.startRedirect(started.Instance.ID, cwd, r.PostForm.Get("project")))
	w.WriteHeader(http.StatusOK)
}

// nodeOption names n in the start panel's node choice.
func nodeOption(n coord.Node) string {
	if n.Local {
		return n.Name + " (this machine)"
	}
	if n.State != coord.NodeConnected {
		state := strings.ReplaceAll(cmp.Or(n.State, "unknown"), "_", " ")
		if n.Detail != "" {
			state += ": " + n.Detail
		}
		return n.Name + " - " + state
	}
	var facts []string
	if n.OS != "" {
		facts = append(facts, n.OS+"/"+n.Arch)
	}
	if n.Instances > 0 {
		facts = append(facts, fmt.Sprintf("%d running", n.Instances))
	}
	if !n.Sandbox {
		facts = append(facts, "no sandbox")
	}
	if len(facts) == 0 {
		return n.Name
	}
	return n.Name + " - " + strings.Join(facts, ", ")
}
