package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

func TestDisplayNamePrefersSessionName(t *testing.T) {
	i := instance{Instance: coord.Instance{CWD: "/work/repo/main"}}
	if got := i.DisplayName(); got != "main" {
		t.Errorf("unnamed instance = %q, want the directory", got)
	}
	i.SessionName = "Auth worktree"
	if got := i.DisplayName(); got != "Auth worktree" {
		t.Errorf("named instance = %q, want the session name", got)
	}
	i.Name = "Auth agent"
	if got := i.DisplayName(); got != "Auth agent" {
		t.Errorf("renamed instance = %q, want the instance name", got)
	}
}

// nameCoordinator is a fake coordinator holding one renameable worker.
type nameCoordinator struct {
	mu            sync.Mutex
	inst          coord.Instance
	noUnsafeStart bool
	// noNodeUnsafe leaves out unsafe_on_node only: this machine still starts
	// instances outside the sandbox.
	noNodeUnsafe bool
	launched     *coord.Instance
	// nodeStarts records each start that named a node.
	nodeStarts []coord.Frame
	// nodes answers list_nodes; nil leaves the operation out.
	nodes []coord.Node
	// nodesErr refuses list_nodes with this message.
	nodesErr string
	// others are listed after inst.
	others []coord.Instance
	// projects answers locate_session with each session's project; nil
	// leaves the operation out.
	projects map[string]string
	// otherProject refuses resume_session as Tau does for a session of
	// another project.
	otherProject bool
	// resumes records each resume_session as "id expected_session_id".
	resumes []string
	// allSessions answers list_sessions with all_nodes, with sources; nil
	// leaves node_sessions out.
	allSessions []coord.SessionSummary
	sources     []coord.SessionSource
}

func (n *nameCoordinator) serve(t *testing.T, link *coord.Link) {
	defer func() { _ = link.Close() }()
	hello, err := link.Read()
	if err != nil {
		return
	}
	ops := []string{coord.OperationInstanceRename, coord.OperationSavedSessionLaunch, coord.OperationStopInSession, coord.OperationInstanceNodes, coord.OperationNodeStart}
	n.mu.Lock()
	if !n.noUnsafeStart {
		ops = append(ops, coord.TypeStartUnsafeInstance)
		if !n.noNodeUnsafe {
			ops = append(ops, coord.OperationNodeUnsafe)
		}
	}
	if n.nodes != nil || n.nodesErr != "" {
		ops = append(ops, coord.TypeListNodes)
	}
	if n.projects != nil {
		ops = append(ops, coord.TypeLocateSession)
	}
	if n.allSessions != nil {
		ops = append(ops, coord.TypeListSessions, coord.OperationNodeSessions)
	}
	n.mu.Unlock()
	if link.Send(coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: hello.ClientID, Operations: ops}) != nil {
		return
	}
	for {
		f, err := link.Read()
		if err != nil {
			return
		}
		reply := coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID}
		n.mu.Lock()
		switch f.Type {
		case coord.TypeListInstances, coord.TypeWatchInstances:
			reply.Instances = append([]coord.Instance{n.inst}, n.others...)
		case coord.TypeLocateSession:
			// As the coordinator does, a session this machine doesn't have is
			// refused.
			if dir, ok := n.projects[f.SessionID]; ok {
				reply.SessionID, reply.CWD = f.SessionID, dir
			} else {
				reply.Error = &coord.Error{Code: coord.CodeUnavailable, Message: fmt.Sprintf("session %q not found", f.SessionID)}
			}
		case coord.TypeListSessions:
			if !f.AllNodes || f.CWD != n.inst.CWD {
				t.Errorf("list_sessions = %+v, want all_nodes for %s", f, n.inst.CWD)
			}
			reply.Sessions, reply.SessionSources = n.allSessions, n.sources
		case coord.TypeListNodes:
			reply.Nodes = n.nodes
			if n.nodesErr != "" {
				reply.Error = &coord.Error{Code: coord.CodeUnavailable, Message: n.nodesErr}
			}
		case coord.TypeStopInstance:
			// The coordinator checks the session only of a linked worker.
			if f.SessionID != "" && n.inst.LinkState != coord.LinkExited && f.SessionID != n.inst.SessionID {
				reply.Error = &coord.Error{Code: coord.CodeConflict, Message: "instance switched sessions; select it again"}
				break
			}
			n.inst.LinkState = coord.LinkExited
			reply.Result = json.RawMessage(`{"type":"response","ok":true}`)
		case coord.TypeStartInstance, coord.TypeStartUnsafeInstance:
			if f.Node != "" || f.SessionNode != "" {
				n.nodeStarts = append(n.nodeStarts, f)
			}
			if f.SessionNode != "" {
				reply.Pull = &coord.SessionPull{From: f.SessionNode, Session: f.SessionID, Copy: "copy-of-" + f.SessionID}
			}
			if f.Node != "" && f.SessionID == "" && !f.NoSync {
				reply.Sync = &coord.SyncReport{Roots: []coord.SyncRoot{{Directory: f.CWD, Target: "/home/pi" + f.CWD, Files: 7}}}
			}
			if i := slices.IndexFunc(n.nodes, func(node coord.Node) bool { return node.Name == f.Node }); i >= 0 && n.nodes[i].State != coord.NodeConnected {
				reply.Error = &coord.Error{Code: coord.CodeUnavailable, Message: "node " + f.Node + " is unreachable"}
				break
			}
			if f.Node != "" && f.Trust == "" {
				reply.Error = &coord.Error{Code: coord.CodeTrustRequired, Message: "untrusted project"}
				break
			}
			reply.Instance = &coord.Instance{ID: "replacement", Name: f.Name, CWD: f.CWD, SessionID: f.SessionID, Node: f.Node, Unsafe: f.Type == coord.TypeStartUnsafeInstance}
			if reply.Pull != nil {
				reply.Instance.SessionID = reply.Pull.Copy
			}
			n.launched = reply.Instance
		case coord.TypeCommand:
			// Arguments are read as text; some commands send numbers.
			var cmd struct {
				Type string
				Args map[string]any
			}
			if err := json.Unmarshal(f.Command, &cmd); err != nil {
				t.Error(err)
			}
			arg := func(name string) string {
				text, _ := cmd.Args[name].(string)
				return text
			}
			result := `{}`
			refusal := ""
			switch cmd.Type {
			case "set_instance_name":
				n.inst.Name = arg("name")
			case "get_state":
				result = `{"session_id":"session"}`
			case "resume_session":
				n.resumes = append(n.resumes, arg("id")+" "+arg("expected_session_id"))
				switch {
				case arg("expected_session_id") != n.inst.SessionID:
					refusal = `{"code":"session_changed","message":"the instance switched sessions; nothing was changed"}`
				case n.otherProject:
					refusal = `{"code":"other_project","message":"saved session belongs to another project"}`
				}
			}
			reply.Result = json.RawMessage(`{"type":"response","ok":true,"result":` + result + `}`)
			if refusal != "" {
				reply.Result = json.RawMessage(`{"type":"response","ok":false,"error":` + refusal + `}`)
			}
		}
		n.mu.Unlock()
		if link.Send(reply) != nil {
			return
		}
	}
}

func TestInstanceNameLifecycle(t *testing.T) {
	// t.TempDir can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("", "tau-ui-name-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", SessionID: "session", SessionName: "Login fix", State: coord.StateAwaitingUser, LinkState: coord.LinkConnected}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go fake.serve(t, coord.NewLink(conn))
		}
	}()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := newApp(t.Context(), socket, "test-password", dir, nil)
	request := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.SetBasicAuth("tau", "test-password")
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("HX-Request", "true")
			r.Header.Set("Origin", "http://example.com")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	do := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		w := request(method, path, form)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", method, path, w.Code, w.Body)
		}
		return w
	}
	rename := func(value string) *httptest.ResponseRecorder {
		t.Helper()
		return do(http.MethodPost, "/worker/worker/controls", url.Values{"action": {"instance_name"}, "value": {value}, "session": {"session"}, "tab": {"session"}})
	}

	w := rename("  Auth   agent ")
	if body := w.Body.String(); !strings.Contains(body, `value="Auth agent"`) || !strings.Contains(body, "Instance renamed.") {
		t.Errorf("rename panel: %s", body)
	}
	if got := w.Header().Get("HX-Trigger"); !strings.Contains(got, "instanceListRefresh") {
		t.Errorf("rename trigger = %q", got)
	}
	list := do(http.MethodGet, "/instances?active=worker", nil).Body.String()
	if !strings.Contains(list, `<span class="instance-name">Auth agent</span>`) || !strings.Contains(list, "Login fix") {
		t.Errorf("card should show the instance and session names: %s", list)
	}

	if !strings.Contains(list, `data-rename="Auth agent"`) {
		t.Errorf("card has no rename action: %s", list)
	}
	card := do(http.MethodPost, "/worker/worker/controls", url.Values{"action": {"instance_name"}, "inline": {"card"}, "value": {"Auth agent"}})
	if strings.Contains(card.Body.String(), "renamed") || !strings.Contains(card.Header().Get("HX-Trigger"), "instanceListRefresh") {
		t.Errorf("card rename: %q, trigger %q", card.Body, card.Header().Get("HX-Trigger"))
	}

	if w := rename(strings.Repeat("x", coord.MaxInstanceNameBytes+1)); !strings.Contains(w.Body.String(), "at most 128 bytes") {
		t.Errorf("long name: %s", w.Body)
	}
	fake.mu.Lock()
	kept := fake.inst.Name
	fake.mu.Unlock()
	if kept != "Auth agent" {
		t.Errorf("rejected rename changed the name to %q", kept)
	}

	for _, op := range []string{"restart", "resume"} {
		for _, test := range []struct {
			name                        string
			unsafe                      bool
			noUnsafeStart, noNodeUnsafe bool
			node                        string
			// refused is part of the reason Tau gives for starting nothing.
			refused string
		}{
			{name: "sandboxed"},
			{name: "on another node", node: "pi"},
			{name: "unsandboxed", unsafe: true},
			{name: "unsandboxed on another node", unsafe: true, node: "pi"},
			{name: "daemon cannot start unsandboxed", unsafe: true, noUnsafeStart: true, refused: "without the sandbox"},
			{name: "daemon cannot start unsandboxed on nodes", unsafe: true, node: "pi", noNodeUnsafe: true, refused: "outside the sandbox"},
		} {
			t.Run(op+"/"+test.name, func(t *testing.T) {
				fake.mu.Lock()
				original := fake.inst
				fake.inst.Unsafe = test.unsafe
				fake.inst.Node = test.node
				fake.nodeStarts = nil
				if op == "resume" {
					fake.inst.LinkState = coord.LinkExited
				}
				before := fake.inst.LinkState
				fake.noUnsafeStart, fake.noNodeUnsafe = test.noUnsafeStart, test.noNodeUnsafe
				fake.launched = nil
				fake.mu.Unlock()
				t.Cleanup(func() {
					fake.mu.Lock()
					fake.inst = original
					fake.noUnsafeStart, fake.noNodeUnsafe = false, false
					fake.mu.Unlock()
				})
				w := request(http.MethodPost, "/worker/worker/lifecycle", url.Values{"op": {op}, "session": {"session"}})
				fake.mu.Lock()
				launched, state, nodeStarts := fake.launched, fake.inst.LinkState, fake.nodeStarts
				fake.mu.Unlock()
				if test.refused != "" {
					if w.Code != http.StatusUnprocessableEntity || launched != nil || state != before || !strings.Contains(w.Body.String(), test.refused) {
						t.Fatalf("%s should leave the original worker unchanged: replacement=%+v, state=%q, response=%s", op, launched, state, w.Body)
					}
					return
				}
				if w.Code != http.StatusOK || launched == nil {
					t.Fatalf("no replacement launched: status=%d, response=%s", w.Code, w.Body)
				}
				if got := w.Header().Get("HX-Redirect"); op == "resume" && got != "/worker/replacement" {
					t.Errorf("resume redirect = %q, want /worker/replacement", got)
				}
				if launched.Name != "Auth agent" || launched.SessionID != "session" || launched.CWD != "/work/repo" {
					t.Errorf("%s changed the instance name, session or working directory: %+v", op, launched)
				}
				if launched.Unsafe != test.unsafe {
					t.Errorf("replacement unsafe = %t, want %t", launched.Unsafe, test.unsafe)
				}
				if launched.Node != test.node {
					t.Errorf("replacement node = %q, want %q", launched.Node, test.node)
				}
				// The worker ran without a trust decision, so it resumes
				// without one, under the same launch ID.
				if test.node != "" && (len(nodeStarts) != 2 || nodeStarts[1].Trust != coord.TrustNo || nodeStarts[0].RequestID != nodeStarts[1].RequestID) {
					t.Errorf("node starts = %+v, want a refused start then the same start with trust %q", nodeStarts, coord.TrustNo)
				}
			})
		}
	}

	if w := rename(""); !strings.Contains(w.Body.String(), "Instance name cleared.") {
		t.Errorf("clear: %s", w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.inst.Name != "" {
		t.Errorf("name after clear = %q", fake.inst.Name)
	}
}

func TestRenameNeedsNoSession(t *testing.T) {
	for _, test := range []struct {
		name string
		inst coord.Instance
		want bool
	}{
		{"new worker", coord.Instance{ID: "w", State: coord.StateAwaitingUser, LinkState: coord.LinkConnected}, true},
		{"disconnected", coord.Instance{ID: "w", State: coord.StateAwaitingUser, LinkState: coord.LinkDisconnected}, false},
		{"exited", coord.Instance{ID: "w", LinkState: coord.LinkExited}, false},
	} {
		var out strings.Builder
		if err := pages.ExecuteTemplate(&out, "instance-card", summary(test.inst)); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "data-rename="); got != test.want {
			t.Errorf("%s: rename shown = %t", test.name, got)
		}
		if strings.Contains(out.String(), `value="stop"`) {
			t.Errorf("%s: Stop needs a session", test.name)
		}
	}
}

// An unsandboxed instance swaps its status dot for a warning and tints its card.
func TestUnsafeCardMarked(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		var out strings.Builder
		inst := coord.Instance{ID: "w", State: coord.StateAwaitingUser, LinkState: coord.LinkConnected, Unsafe: unsafe}
		if err := pages.ExecuteTemplate(&out, "instance-card", summary(inst)); err != nil {
			t.Fatal(err)
		}
		for _, mark := range []string{`class="instance-card unsafe"`, `title="Not sandboxed"`} {
			if got := strings.Contains(out.String(), mark); got != unsafe {
				t.Errorf("unsafe=%t: %s shown = %t", unsafe, mark, got)
			}
		}
	}
}
