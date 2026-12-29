package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

// serveFake runs fake as the coordinator behind a Tau UI and returns a
// function that sends that UI one request.
func serveFake(t *testing.T, fake *nameCoordinator) func(method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	h := fakeHandler(t, fake)
	return func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.SetBasicAuth("tau", "test-password")
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("HX-Request", "true")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

// fakeHandler is a Tau UI with fake as its coordinator.
func fakeHandler(t *testing.T, fake *nameCoordinator) http.Handler {
	t.Helper()
	// t.TempDir can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("", "tau-ui-node-")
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
	return newApp(t.Context(), socket, "test-password", dir, nil)
}

var testNodes = []coord.Node{
	{Name: "desk", Local: true, State: coord.NodeConnected, OS: "linux", Arch: "amd64", Sandbox: true},
	{Name: "pi", State: coord.NodeConnected, OS: "linux", Arch: "arm64", Sandbox: true, Instances: 2},
	{Name: "laptop", State: coord.NodeUnreachable, Detail: "no route to host"},
}

func TestStartOnUnreachableNodeShowsTausReason(t *testing.T) {
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}, nodes: testNodes}
	w := serveFake(t, fake)(http.MethodPost, "/start", url.Values{"cwd": {"/work/repo"}, "node": {"laptop"}})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "node laptop is unreachable") || len(fake.nodeStarts) != 1 {
		t.Errorf("start on an unreachable node = %d %s, starts %+v", w.Code, w.Body, fake.nodeStarts)
	}
}

func TestStartPanelOffersNodes(t *testing.T) {
	inst := coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}
	page := serveFake(t, &nameCoordinator{inst: inst, nodes: testNodes})(http.MethodGet, "/", nil).Body.String()
	for _, want := range []string{
		`<input type="hidden" name="node" value="">`,
		`<button type="button" id="start-node" class="node-picker-button" aria-haspopup="listbox" aria-expanded="false">desk (this machine)</button>`,
		`<input type="search" class="node-picker-search"`,
		`<li id="start-node-0" role="option" data-value="" tabindex="-1" aria-selected="true">desk (this machine)</li>`,
		`<li id="start-node-1" role="option" data-value="pi" tabindex="-1">pi - linux/arm64, 2 running</li>`,
		// Tau decides whether a node that isn't connected can take a start.
		`<li id="start-node-2" role="option" data-value="laptop" tabindex="-1">laptop - unreachable: no route to host</li>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("start panel lacks %s:\n%s", want, page)
		}
	}

	alone := serveFake(t, &nameCoordinator{inst: inst, nodes: testNodes[:1]})(http.MethodGet, "/", nil).Body.String()
	old := serveFake(t, &nameCoordinator{inst: inst})(http.MethodGet, "/", nil).Body.String()
	if strings.Contains(alone, `name="node"`) || strings.Contains(old, `name="node"`) {
		t.Error("the node choice should only show with somewhere else to start")
	}
}

func TestStartPanelSaysWhenNodesFail(t *testing.T) {
	inst := coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}
	page := serveFake(t, &nameCoordinator{inst: inst, nodesErr: "node table locked"})(http.MethodGet, "/", nil).Body.String()
	if strings.Contains(page, `name="node"`) {
		t.Error("the node choice showed without a node list")
	}
	if !strings.Contains(page, "Couldn&#39;t list other machines: unavailable: node table locked") {
		t.Errorf("start panel doesn't say listing nodes failed:\n%s", page)
	}
}

func TestStartOnNodeAsksForTrust(t *testing.T) {
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}, nodes: testNodes}
	request := serveFake(t, fake)
	start := url.Values{"cwd": {"/work/repo"}, "node": {"pi"}}

	w := request(http.MethodPost, "/start", start)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "Trust this project on pi?") || !strings.Contains(body, "Synced 7 files to /home/pi/work/repo") {
		t.Fatalf("first start = %d: %s", w.Code, body)
	}
	id := regexp.MustCompile(`name="request_id" value="([^"]+)"`).FindStringSubmatch(body)
	if id == nil {
		t.Fatalf("trust prompt keeps no request ID: %s", body)
	}

	cancel := url.Values{"cwd": {"/work/repo"}, "node": {"pi"}, "request_id": {id[1]}, "trust": {"cancel"}}
	if w := request(http.MethodPost, "/start", cancel); !strings.Contains(w.Body.String(), "Nothing was started") {
		t.Errorf("cancel = %s", w.Body)
	}

	trust := url.Values{"cwd": {"/work/repo"}, "node": {"pi"}, "sync": {"no"}, "request_id": {id[1]}, "trust": {coord.TrustYes}}
	w = request(http.MethodPost, "/start", trust)
	if got := w.Header().Get("HX-Redirect"); got != "/worker/replacement" {
		t.Fatalf("trusted start redirect = %q: %s", got, w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.nodeStarts) != 2 {
		t.Fatalf("node starts = %+v, want the refused one and the trusted one", fake.nodeStarts)
	}
	first, second := fake.nodeStarts[0], fake.nodeStarts[1]
	if first.NoSync || first.Trust != "" || second.RequestID != first.RequestID || second.Trust != coord.TrustYes || !second.NoSync {
		t.Errorf("node starts = %+v", fake.nodeStarts)
	}
}

func TestStartOnNodeUnsandboxed(t *testing.T) {
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}, nodes: testNodes}
	start := url.Values{"cwd": {"/work/repo"}, "node": {"pi"}, "unsafe": {"1"}, "trust": {coord.TrustYes}}
	w := serveFake(t, fake)(http.MethodPost, "/start", start)
	if got := w.Header().Get("HX-Redirect"); got != "/worker/replacement" {
		t.Fatalf("unsandboxed start on a node redirect = %q: %d %s", got, w.Code, w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.nodeStarts) != 1 || fake.nodeStarts[0].Type != coord.TypeStartUnsafeInstance {
		t.Errorf("node starts = %+v, want one %s", fake.nodeStarts, coord.TypeStartUnsafeInstance)
	}
}

func TestStartOnNodeUnsandboxedRefusedByTau(t *testing.T) {
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}, nodes: testNodes, noUnsafeStart: true}
	w := serveFake(t, fake)(http.MethodPost, "/start", url.Values{"cwd": {"/work/repo"}, "node": {"pi"}, "unsafe": {"1"}})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "outside the sandbox") || len(fake.nodeStarts) != 0 {
		t.Errorf("unsandboxed start Tau doesn't offer = %d %s, starts %+v", w.Code, w.Body, fake.nodeStarts)
	}
}

func TestInstanceCardNamesItsNode(t *testing.T) {
	for _, test := range []struct {
		node string
		want bool
	}{{"pi", true}, {"", false}} {
		var out strings.Builder
		if err := pages.ExecuteTemplate(&out, "instance-card", summary(coord.Instance{ID: "w", CWD: "/work/repo", Node: test.node, LinkState: coord.LinkConnected})); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), `<span class="instance-node">pi</span>`); got != test.want {
			t.Errorf("node %q: card shows the node = %t, want %t:\n%s", test.node, got, test.want, out.String())
		}
	}
}

func TestStartWithoutNodeStaysHere(t *testing.T) {
	fake := &nameCoordinator{inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected}, nodes: testNodes}
	w := serveFake(t, fake)(http.MethodPost, "/start", url.Values{"cwd": {"/work/repo"}, "node": {""}})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got := w.Header().Get("HX-Redirect"); got != "/worker/replacement" || len(fake.nodeStarts) != 0 || fake.launched == nil {
		t.Errorf("start on this machine = %q %s, node starts %+v", got, w.Body, fake.nodeStarts)
	}
}

// nodeSessions is a project with one session on pi, where the instance
// runs, and one on the Tau host. laptop couldn't be listed.
func nodeSessions() *nameCoordinator {
	return &nameCoordinator{
		inst:  coord.Instance{ID: "worker", CWD: "/work/repo", Node: "pi", SessionID: "session", LinkState: coord.LinkConnected},
		nodes: testNodes,
		allSessions: []coord.SessionSummary{
			{ID: "session", Name: "On pi", Node: "pi", LastModified: "2026-12-29T10:00:00Z", MessageCount: 4},
			{ID: "here", Name: "Desk work", Node: coord.LocalNodeName, LastModified: "2026-12-29T09:00:00Z", MessageCount: 9},
			{ID: "back", Name: "Brought back", Node: coord.LocalNodeName, ParentNode: "pi", LastModified: "2026-12-29T08:00:00Z", MessageCount: 2},
		},
		sources: []coord.SessionSource{{Node: coord.LocalNodeName}, {Node: "pi"}, {Node: "laptop", Error: &coord.Error{Code: coord.CodeUnavailable, Message: "node laptop is unreachable"}}},
	}
}

func TestHistoryListsEveryMachine(t *testing.T) {
	body := serveFake(t, nodeSessions())(http.MethodGet, "/worker/worker/controls?tab=sessions&session=session", nil).Body.String()
	for _, want := range []string{
		// Every row names its machine, the instance's own too.
		`On pi<span class="instance-node" title="Saved on pi">pi</span>`,
		`Desk work<span class="instance-node" title="Saved on the Tau host">Tau host</span>`,
		"2 messages · copied from pi",
		`<input type="hidden" name="session_id" value="here"><input type="hidden" name="session_node" value="local">`,
		`<input type="hidden" name="node" value="pi"><input type="hidden" name="sync" value="no">`,
		`class="session-actions session-copy" hx-post="/start" hx-config="timeout:11m"`,
		"Resume on pi</button>",
		"Couldn&#39;t list the sessions saved on laptop (node laptop is unreachable).",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("History tab lacks %s:\n%s", want, body)
		}
	}
	// Only pi's own session is resumed and pinned by this worker; the
	// Tau host's two are copied here instead.
	if strings.Count(body, `name="action" value="pin"`) != 1 || strings.Count(body, "Resume on pi</button>") != 2 {
		t.Errorf("History tab offers the wrong action on a row:\n%s", body)
	}
}

func TestResumeCopyOnNodeAsksForTrust(t *testing.T) {
	fake := nodeSessions()
	request := serveFake(t, fake)
	start := url.Values{"cwd": {"/work/repo"}, "node": {"pi"}, "sync": {"no"}, "session_id": {"here"}, "session_node": {coord.LocalNodeName}}
	w := request(http.MethodPost, "/start", start)
	body := w.Body.String()
	id := regexp.MustCompile(`name="request_id" value="([^"]+)"`).FindStringSubmatch(body)
	if id == nil || !strings.Contains(body, `<input type="hidden" name="copy" value="copy-of-here">`) {
		t.Fatalf("first copy start = %d: %s", w.Code, body)
	}
	// The answer resubmits the whole form with what the prompt added.
	start.Set("request_id", id[1])
	start.Set("copy", "copy-of-here")
	start.Set("trust", coord.TrustYes)
	if got := request(http.MethodPost, "/start", start).Header().Get("HX-Redirect"); got != "/worker/replacement" {
		t.Fatalf("trusted copy start redirect = %q", got)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.nodeStarts) != 2 {
		t.Fatalf("node starts = %+v", fake.nodeStarts)
	}
	first, second := fake.nodeStarts[0], fake.nodeStarts[1]
	if first.SessionID != "here" || first.SessionNode != coord.LocalNodeName || !first.NoSync {
		t.Errorf("first start = %+v, want a copy of the Tau host's session", first)
	}
	// Copying again would make a second copy.
	if second.SessionID != "copy-of-here" || second.SessionNode != "" || second.RequestID != first.RequestID || second.Trust != coord.TrustYes {
		t.Errorf("trusted start = %+v, want the copy resumed under the same request", second)
	}
}

func TestResumeCopyOnTauHost(t *testing.T) {
	fake := nodeSessions()
	fake.inst.Node = ""
	start := url.Values{"cwd": {"/work/repo"}, "session_id": {"session"}, "session_node": {"pi"}}
	if w := serveFake(t, fake)(http.MethodPost, "/start", start); w.Header().Get("HX-Redirect") != "/worker/replacement" {
		t.Fatalf("copy to the Tau host = %d %s", w.Code, w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.nodeStarts) != 1 || fake.nodeStarts[0].Node != "" || fake.nodeStarts[0].SessionNode != "pi" || fake.launched == nil {
		t.Errorf("node starts = %+v, want pi's session copied here", fake.nodeStarts)
	}
}
