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
	h := newApp(t.Context(), socket, "test-password", dir, nil)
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
