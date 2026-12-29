package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

func machineCards() []instance {
	return []instance{
		summary(coord.Instance{ID: "here", CWD: "/work/repo", LinkState: coord.LinkConnected, State: coord.StateAwaitingUser}),
		summary(coord.Instance{ID: "pi-busy", CWD: "/work/repo", LinkState: coord.LinkConnected, State: coord.StateWorking, Node: "pi"}),
		summary(coord.Instance{ID: "pi-done", CWD: "/work/repo", LinkState: coord.LinkExited, Node: "pi"}),
		summary(coord.Instance{ID: "away", CWD: "/work/other", LinkState: coord.LinkDisconnected, Node: "laptop"}),
	}
}

func TestMachineView(t *testing.T) {
	cards := machineCards()
	if m := newMachineView(testNodes[:1], []string{"desk"}, cards); m != nil {
		t.Fatalf("one machine should have no filter, got %+v", m)
	}
	var none *machineView
	if got := ids(none.filter(cards)); got != ids(cards) {
		t.Errorf("no filter kept %s, want every card", got)
	}

	for _, test := range []struct {
		name             string
		picked           []string
		wantPicked, kept string
		summary, counts  string
		wantDesk, wantPi string
	}{
		{"every machine", nil, "[]", ids(cards), "All machines", "desk:1 pi:1 laptop:1",
			"filter=1&machine=desk", "filter=1&machine=pi"},
		{"one machine, one gone", []string{"pi", "gone"}, "[pi]", ids(cards[1:3]), "pi", "desk:1 pi:1 laptop:1",
			"filter=1&machine=desk&machine=pi", "filter=1"},
		{"two machines", []string{"laptop", "desk"}, "[desk laptop]", ids([]instance{cards[0], cards[3]}), "desk, laptop", "desk:1 pi:1 laptop:1",
			"filter=1&machine=laptop", "filter=1&machine=desk&machine=pi&machine=laptop"},
		{"all three is none", []string{"desk", "pi", "laptop"}, "[]", ids(cards), "All machines", "desk:1 pi:1 laptop:1",
			"filter=1&machine=desk", "filter=1&machine=pi"},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newMachineView(testNodes, test.picked, cards)
			if got := fmt.Sprint(m.Picked); got != test.wantPicked {
				t.Errorf("picked = %s, want %s", got, test.wantPicked)
			}
			if got := ids(m.filter(cards)); got != test.kept {
				t.Errorf("kept %s, want %s", got, test.kept)
			}
			if got := m.Summary(); got != test.summary {
				t.Errorf("summary = %q, want %q", got, test.summary)
			}
			var counts []string
			for _, n := range m.Nodes {
				counts = append(counts, fmt.Sprintf("%s:%d", n.Name, n.Count))
			}
			if got := strings.Join(counts, " "); got != test.counts {
				t.Errorf("counts = %s, want %s", got, test.counts)
			}
			if m.Total != 3 {
				t.Errorf("total = %d, want 3 running", m.Total)
			}
			if m.Nodes[0].Toggle != test.wantDesk || m.Nodes[1].Toggle != test.wantPi {
				t.Errorf("toggles = %q, %q, want %q, %q", m.Nodes[0].Toggle, m.Nodes[1].Toggle, test.wantDesk, test.wantPi)
			}
		})
	}
	m := &machineView{Picked: []string{"a", "b", "c"}}
	if got := m.Summary(); got != "a +2" {
		t.Errorf("summary of three = %q, want %q", got, "a +2")
	}
}

func TestPickedMachinesCookie(t *testing.T) {
	w := httptest.NewRecorder()
	got := pickedMachines(w, httptest.NewRequest(http.MethodGet, "/?filter=1&machine=pi&machine=laptop", nil))
	if fmt.Sprint(got) != "[pi laptop]" {
		t.Fatalf("picked = %v", got)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != machineCookie || cookies[0].MaxAge <= 0 || !cookies[0].HttpOnly {
		t.Fatalf("cookie = %+v", cookies)
	}

	r := httptest.NewRequest(http.MethodGet, "/instances", nil)
	r.AddCookie(cookies[0])
	if got := pickedMachines(httptest.NewRecorder(), r); fmt.Sprint(got) != "[pi laptop]" {
		t.Errorf("cookie gave %v", got)
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/?filter=1", nil)
	r.AddCookie(cookies[0])
	if got := pickedMachines(w, r); got != nil {
		t.Errorf("clearing the filter gave %v", got)
	}
	if c := w.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Errorf("clearing should drop the cookie, got %+v", c)
	}
}

func TestProjectRowMachines(t *testing.T) {
	a := app{projects: newProjectStore("")}
	dir := t.TempDir()
	if _, err := a.projects.add("Repo", dir); err != nil {
		t.Fatal(err)
	}
	cards := []instance{
		summary(coord.Instance{ID: "a", CWD: dir, LinkState: coord.LinkConnected, State: coord.StateWorking}),
		summary(coord.Instance{ID: "b", CWD: dir, LinkState: coord.LinkConnected, State: coord.StateWorking, Node: "pi"}),
		summary(coord.Instance{ID: "c", CWD: dir, LinkState: coord.LinkConnected, State: coord.StateNeedsInput, Node: "pi"}),
	}
	groups, _ := a.projectActivity(cards)
	newMachineView(testNodes, nil, cards).projectMachines(groups, cards, a)
	if got := fmt.Sprint(groups[0].Rows[0].Machines); got != "[{desk true 1} {pi true 2}]" {
		t.Errorf("row machines = %s", got)
	}
	groups, _ = a.projectActivity(cards)
	var none *machineView
	none.projectMachines(groups, cards, a)
	if got := groups[0].Rows[0].Machines; got != nil {
		t.Errorf("one machine should name none, got %v", got)
	}
}

func machineCoordinator() *nameCoordinator {
	return &nameCoordinator{
		inst: coord.Instance{ID: "worker", CWD: "/work/repo", LinkState: coord.LinkConnected, State: coord.StateNeedsInput},
		others: []coord.Instance{
			{ID: "pi-ask", CWD: "/work/tool", LinkState: coord.LinkConnected, State: coord.StateNeedsInput, Node: "pi"},
			{ID: "pi-busy", CWD: "/work/tool", LinkState: coord.LinkConnected, State: coord.StateWorking, Node: "pi"},
		},
		nodes: testNodes,
	}
}

func TestMachineFilterInSidebar(t *testing.T) {
	h := fakeHandler(t, machineCoordinator())
	get := func(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		return get(t, h, path, cookies...)
	}

	page := get("/").Body.String()
	for _, want := range []string{
		`<a class="button quiet header-link" href="/machines">Machines</a>`,
		`<details class="machine-filter">`, `<span class="machine-filter-label">Machines:</span> All machines`,
		`hx-get="/sidebar?active=&amp;filter=1&amp;machine=pi&amp;menu=1"`,
		`<span class="needs-you-where">repo · desk</span>`, `<span class="needs-you-where">tool · pi</span>`,
		`id="card-worker"`, `id="card-pi-busy"`,
		// CSS matches these exactly.
		`<button type="button" class="machine-pick" aria-pressed="true" hx-get="/sidebar?active=&amp;filter=1&amp;menu=1">`,
		`<span class="machine-dot" data-reachable="true" aria-hidden="true"></span><span class="machine-name">desk`,
		`<span class="machine-dot" data-reachable="false" aria-hidden="true"></span><span class="machine-name">laptop`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("Instances page is missing %q", want)
		}
	}

	w := get("/?filter=1&machine=pi")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("a filter link should be stored and dropped from the address, got %d %q", w.Code, w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	page = get("/", cookies...).Body.String()
	for _, want := range []string{
		`<summary class="filtered"><span class="machine-filter-label">Machines:</span> pi</summary>`,
		`id="card-pi-ask"`, `id="card-pi-busy"`, `<span class="needs-you-where">tool · pi</span>`,
		`<input type="hidden" name="node" value="pi">`,
		`<button type="button" class="machine-pick" aria-pressed="false" hx-get="/sidebar?active=&amp;filter=1&amp;menu=1">`,
		// pi's row: unpicking the only pick is the same query as All machines.
		`aria-pressed="true" hx-get="/sidebar?active=&amp;filter=1&amp;menu=1"><span class="machine-check" aria-hidden="true"></span><span class="machine-dot"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("filtered page is missing %q", want)
		}
	}
	if strings.Contains(page, `id="card-worker"`) || strings.Contains(page, `repo · desk`) {
		t.Error("filtering to pi should hide desk's instance")
	}

	list := get("/instances", cookies...).Body.String()
	if strings.Contains(list, `id="card-worker"`) || !strings.Contains(list, `id="card-pi-ask"`) {
		t.Errorf("the list refresh should keep the filter:\n%s", list)
	}

	sidebar := get("/sidebar?active=&filter=1&machine=desk&menu=1")
	if sidebar.Header().Get("HX-Push-Url") != "" {
		t.Errorf("a filter change shouldn't push an address, got %q", sidebar.Header().Get("HX-Push-Url"))
	}
	if body := sidebar.Body.String(); !strings.Contains(body, `<details class="machine-filter" open>`) || !strings.Contains(body, `<input type="hidden" name="node" value="">`) {
		t.Errorf("picking from the menu should keep it open and start here on desk:\n%s", body)
	}

	if push := get("/sidebar?project=gone&active=&filter=1").Header().Get("HX-Push-Url"); push != "/projects" {
		t.Errorf("a filter click on a gone project should still move to /projects, got %q", push)
	}

	machines := get("/machines").Body.String()
	for _, want := range []string{
		`<body class="page-conversation">`, `<h1>Machines</h1>`,
		`<article class="machine-card" aria-label="desk">`, `<small>this machine</small>`,
		`<dt>Running</dt><dd>Other folders (1)</dd>`, `<dt>Running</dt><dd>Other folders (2)</dd>`,
		`<article class="machine-card down" aria-label="laptop">`, `unreachable: no route to host`,
		`<a class="button quiet" href="/?filter=1&amp;machine=pi">Show only pi</a>`,
	} {
		if !strings.Contains(machines, want) {
			t.Errorf("Machines page is missing %q:\n%s", want, machines[strings.Index(machines, `<div class="machines-body">`):])
		}
	}
}

// get sends h one signed-in GET with cookies.
func get(t *testing.T, h http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.SetBasicAuth("tau", "test-password")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func piCookie() *http.Cookie {
	return &http.Cookie{Name: machineCookie, Value: "machine=pi"}
}

func TestFilteredRefreshKeepsListWithoutNodes(t *testing.T) {
	fake := machineCoordinator()
	fake.nodes, fake.nodesErr = nil, "nodes are down"
	h := fakeHandler(t, fake)
	for _, path := range []string{"/instances?active=", "/projects/list"} {
		if w := get(t, h, path, piCookie()); w.Code != http.StatusNoContent {
			t.Errorf("%s with a filter and no nodes = %d, want 204 so the list stays", path, w.Code)
		}
		if w := get(t, h, path); w.Code != http.StatusOK {
			t.Errorf("%s without a filter = %d, want the list", path, w.Code)
		}
	}
}

func TestOneMachineHasNoFilter(t *testing.T) {
	fake := machineCoordinator()
	fake.nodes, fake.others = nil, nil
	page := get(t, fakeHandler(t, fake), "/", piCookie()).Body.String()
	for _, unwanted := range []string{`href="/machines"`, `class="machine-filter"`, `repo · `} {
		if strings.Contains(page, unwanted) {
			t.Errorf("one machine shouldn't show %q", unwanted)
		}
	}
	if !strings.Contains(page, `<span class="needs-you-where">repo</span>`) || !strings.Contains(page, `id="card-worker"`) {
		t.Error("one machine should still list its instances and Needs you")
	}
}
