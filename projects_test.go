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
	"strings"
	"sync/atomic"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

func TestProjectStore(t *testing.T) {
	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	if err := os.MkdirAll(alpha, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tau-ui", "projects.json")
	s := newProjectStore(path)
	for _, folder := range []string{"beta", "long", "zeta"} {
		if err := os.MkdirAll(filepath.Join(root, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.add("", alpha)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "alpha" {
		t.Errorf("default name = %q, want the folder's name", p.Name)
	}
	if _, err := s.add("Other", alpha); err == nil || !strings.Contains(err.Error(), p.Name) {
		t.Errorf("second project on one directory: %v", err)
	}
	if _, err := s.add("ALPHA", filepath.Join(root, "beta")); err == nil || !strings.Contains(err.Error(), "already a project") {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := s.add("Rel", filepath.Join("rel", "x")); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative path: %v", err)
	}
	if _, err := s.add("Missing", filepath.Join(root, "missing")); err == nil || !strings.Contains(err.Error(), "isn't a directory") {
		t.Errorf("missing directory: %v", err)
	}
	if _, err := s.add(strings.Repeat("n", 65), filepath.Join(root, "long")); err == nil || !strings.Contains(err.Error(), "shorter") {
		t.Errorf("long name: %v", err)
	}
	re := newProjectStore(path)
	got := re.list()
	if len(got) != 1 || got[0].ID != p.ID || got[0].Path != alpha {
		t.Fatalf("reloaded store = %+v, want %s", got, p.ID)
	}
	if !re.remove(p.ID) || len(newProjectStore(path).list()) != 0 {
		t.Error("remove didn't persist")
	}
	if re.remove("no-such-id") {
		t.Error("removed an unknown project")
	}
}

func TestUnderDirectory(t *testing.T) {
	for _, test := range []struct {
		dir, path string
		want      bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b", "/a/b/c", true},
		{"/a/b", "/a/b/c/d", true},
		{"/a/b", "/a/bc", false},
		{"/a/b", "/a", false},
		{"/a/b", "/c/d", false},
		{"/a/b", "", false},
		{"", "/a/b", false},
	} {
		if got := under(test.dir, test.path); got != test.want {
			t.Errorf("under(%q, %q) = %v", test.dir, test.path, got)
		}
	}
}

func TestProjectGroups(t *testing.T) {
	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	if err := os.MkdirAll(alpha, 0o700); err != nil {
		t.Fatal(err)
	}
	a := app{projects: newProjectStore("")}
	beta := filepath.Join(root, "beta")
	if err := os.MkdirAll(beta, 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := a.projects.add("Alpha", alpha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.projects.add("Beta", beta); err != nil {
		t.Fatal(err)
	}
	cards := []instance{
		{Instance: coord.Instance{ID: "under", CWD: filepath.Join(alpha, "sub")}},
		{Instance: coord.Instance{ID: "in", CWD: alpha}},
		{Instance: coord.Instance{ID: "nocwd"}},
		{Instance: coord.Instance{ID: "out", CWD: filepath.Join(root, "zeta")}},
		{Instance: coord.Instance{ID: "done", CWD: alpha, LinkState: coord.LinkExited}},
		{Instance: coord.Instance{ID: "done-out", CWD: filepath.Join(root, "zeta"), LinkState: coord.LinkExited}},
	}
	groups, other := a.projectGroups(cards, first.ID)
	if len(groups) != 2 || groups[0].Project.Name != "Alpha" || groups[1].Project.Name != "Beta" {
		t.Fatalf("groups = %+v", groups)
	}
	if !groups[0].Selected || groups[1].Selected {
		t.Errorf("selected flag = %+v", groups)
	}
	if ids(groups[0].Items) != "under in " || ids(groups[1].Items) != "" {
		t.Errorf("grouped items = %q and %q", ids(groups[0].Items), ids(groups[1].Items))
	}
	if ids(other) != "nocwd out " {
		t.Errorf("other = %q", ids(other))
	}
}

func ids(items []instance) string {
	var b strings.Builder
	for _, i := range items {
		b.WriteString(i.ID)
		b.WriteString(" ")
	}
	return b.String()
}

func TestProjectCards(t *testing.T) {
	p := project{ID: "p1", Name: "Alpha", Path: "/alpha"}
	cards := []instance{
		{Instance: coord.Instance{ID: "in", CWD: "/alpha"}},
		{Instance: coord.Instance{ID: "under", CWD: "/alpha/sub"}},
		{Instance: coord.Instance{ID: "out", CWD: "/beta"}},
		{Instance: coord.Instance{ID: "nocwd"}},
	}
	scoped := projectCards(cards, p)
	if ids(scoped) != "in under " {
		t.Fatalf("scoped = %q", ids(scoped))
	}
	for _, card := range scoped {
		if card.Project != "p1" {
			t.Errorf("card %s isn't stamped with the project", card.ID)
		}
	}
}

func TestProjectActivity(t *testing.T) {
	a := app{projects: newProjectStore("")}
	var cards []instance
	for _, p := range []struct {
		name   string
		states []string
	}{
		{"Alpha", []string{coord.StateWorking}},
		{"Beta", []string{coord.StateNeedsInput, coord.StateRetrying}},
		{"Gamma", []string{coord.StateError, coord.StateNeedsInput, coord.StateWorking, coord.StateError, coord.StatePaused}},
		{"Delta", []string{coord.StatePaused}},
		{"Epsilon", nil},
		{"Zeta", []string{coord.StateUsageLimited}},
	} {
		dir := t.TempDir()
		if _, err := a.projects.add(p.name, dir); err != nil {
			t.Fatal(err)
		}
		for _, state := range p.states {
			cards = append(cards, summary(coord.Instance{CWD: dir, State: state}))
		}
		// An exited instance doesn't add an attention count, even with an error.
		cards = append(cards, summary(coord.Instance{CWD: dir, State: coord.StateError, LinkState: coord.LinkExited}))
	}

	for _, test := range []struct {
		name       string
		cards      []instance
		wantGroups string
	}{
		{"mixed activity", cards, "[attention Gamma attention:2 input:1 working:1 waiting:1 Zeta attention:1] [input Beta input:1 working:1] [working Alpha working:1] [ Delta waiting:1 Epsilon] "},
		{"no activity", nil, "[ Alpha Beta Delta Epsilon Gamma Zeta] "},
	} {
		t.Run(test.name, func(t *testing.T) {
			groups, _ := a.projectActivity(test.cards)
			var got strings.Builder
			for _, group := range groups {
				fmt.Fprintf(&got, "[%s", group.Key)
				for _, row := range group.Rows {
					fmt.Fprintf(&got, " %s", row.Project.Name)
					for _, status := range row.Counts {
						fmt.Fprintf(&got, " %s:%d", status.Key, status.Count)
					}
				}
				got.WriteString("] ")
			}
			if got.String() != test.wantGroups {
				t.Errorf("groups = %q, want %q", got.String(), test.wantGroups)
			}
		})
	}
}

func TestProjectTemplates(t *testing.T) {
	inside := instance{Instance: coord.Instance{ID: "w1", Name: "One", CWD: "/tmp/alpha", State: coord.StateNeedsInput}}
	var out strings.Builder
	if err := pages.ExecuteTemplate(&out, "projects", projectsView{
		Groups: []projectActivityGroup{
			{Key: "attention", Title: "Needs attention", Rows: []projectRow{{
				Project: project{ID: "abc", Name: "Alpha", Path: "/tmp/alpha"},
				Counts:  []projectStatusCount{{Key: "attention", Count: 2}, {Key: "input", Count: 1}, {Key: "working", Count: 4}},
			}}},
			{Rows: []projectRow{{Project: project{ID: "def", Name: "Beta", Path: "/tmp/beta"}, Counts: []projectStatusCount{{Key: "waiting", Count: 3}}}}},
		},
		Other: []instance{{Instance: coord.Instance{ID: "w2", CWD: "/tmp/zeta"}}},
	}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		`class="option project-row"`, `href="/projects/abc"`, `hx-get="/sidebar?project=abc"`,
		`hx-target="#sidebar-view"`, `>Alpha</span>`, `title="/tmp/alpha"`,
		`Needs attention<svg class="activity-icon" data-status="attention"`,
		`title="2 instances need attention"`, `title="1 instance needs input"`, `title="4 instances are working"`,
		`<svg class="activity-icon" data-status="waiting"`, `title="3 instances are waiting"`,
		`class="sr-only">1 instance needs input</span>`,
		`class="project-rest"`, `>Beta</span>`, "Other folders", `href="/worker/w2"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("projects list is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "instance-card\">\n") && strings.Contains(got, `href="/worker/w1"`) {
		t.Errorf("top-level project rows shouldn't list the project's cards:\n%s", got)
	}

	out.Reset()
	if err := pages.ExecuteTemplate(&out, "projects", projectsView{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No projects yet") {
		t.Errorf("empty projects list = %s", out.String())
	}

	// A project's sidebar is the Instances view scoped to it, with card
	// links that keep the project.
	out.Reset()
	inside.Project = "abc"
	inside.Active = true
	if err := pages.ExecuteTemplate(&out, "instances", registryOf([]instance{inside}, "w1")); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	for _, want := range []string{
		`Needs input<svg class="activity-icon" data-status="input"`, `href="/worker/w1?project=abc"`, `aria-current="page"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scoped sidebar is missing %q:\n%s", want, got)
		}
	}

	out.Reset()
	if err := pages.ExecuteTemplate(&out, "instances", registry{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No running instances") {
		t.Errorf("empty scoped sidebar = %s", out.String())
	}
}

func TestProjectPageShell(t *testing.T) {
	const instancesToggle = `<span aria-current="page">Instances</span><a href="/projects" hx-get="/sidebar?view=projects">Projects</a>`
	var out strings.Builder
	v := pageView{Projects: &projectsView{}}
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		`<div id="sidebar-view">`,
		`<nav class="sidebar-views" aria-label="Sidebar views" hx-target:inherited="#sidebar-view" hx-swap:inherited="outerHTML">`,
		`<a href="/" hx-get="/sidebar">Instances</a><span aria-current="page">Projects</span>`,
		`hx-get="/projects/list"`, `hx-target="#add-project-notice"`, `id="project-path"`,
		`data-browse="#project-path"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("projects top level is missing %q:\n%s", want, got)
		}
	}
	for _, reject := range []string{"<h1>", `id="directory"`, instancesToggle} {
		if strings.Contains(got, reject) {
			t.Errorf("projects top level shows %q:\n%s", reject, got)
		}
	}

	out.Reset()
	v = pageView{Projects: &projectsView{}, Project: &project{ID: "abc", Name: "Alpha", Path: "/tmp/alpha"}}
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	for _, want := range []string{
		`<a href="/" hx-get="/sidebar">Instances</a><a href="/projects" hx-get="/sidebar?view=projects" aria-current="true">Projects</a>`,
		`class="sidebar-project" href="/projects/abc"`, `>Alpha</a>`,
		`hx-get="/projects/abc/list?active="`, `name="cwd" value="/tmp/alpha"`,
		`name="project" value="abc"`,
		"Start instance in Alpha", "Remove project", `hx-confirm="Remove project Alpha?`,
		"Your conversations",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("project page is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `id="directory"`) || strings.Contains(got, "Add a project") {
		t.Errorf("project page shows the wrong panel:\n%s", got)
	}

	// A conversation opened from a project keeps the project's sidebar.
	out.Reset()
	v = pageView{
		ID: "w1", Projects: &projectsView{}, Project: &project{ID: "abc", Name: "Alpha"},
		Registry: registryOf([]instance{{Instance: coord.Instance{ID: "w1", SessionID: "s", State: coord.StateAwaitingUser}, Project: "abc", Active: true}}, "w1"),
	}
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	for _, want := range []string{
		`class="page-conversation"`, `hx-get="/projects/abc/list?active=w1"`,
		`href="/projects/abc"`, `aria-current="page"`, `hx-get="/sidebar?active=w1"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("conversation in a project is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `href="/worker/w1" class="instance"`) {
		t.Errorf("card link lost the project query:\n%s", got)
	}

	out.Reset()
	if err := pages.ExecuteTemplate(&out, "page", pageView{}); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	for _, want := range []string{instancesToggle, `hx-get="/instances?active="`, "Start an instance"} {
		if !strings.Contains(got, want) {
			t.Errorf("instances shell is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Add a project") || strings.Contains(got, "/projects/list") || strings.Contains(got, "sidebar-project") || strings.Contains(got, `name="project"`) {
		t.Errorf("instances view shows project controls:\n%s", got)
	}
}

// The sidebar endpoint swaps the whole switchable region in place. Tau isn't
// running here, so every list carries its error notice; the headers and
// markup are what the test is after.
func TestSidebarFragment(t *testing.T) {
	dir := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	h := newApp(t.Context(), filepath.Join(dir, "unused.sock"), "test-password", dir, nil)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.SetBasicAuth("tau", "test-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	alpha := filepath.Join(dir, "alpha")
	if err := os.MkdirAll(alpha, 0o700); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(url.Values{"path": {alpha}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("HX-Request", "true")
	r.Header.Set("Origin", "http://example.com")
	r.SetBasicAuth("tau", "test-password")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(state, "tau-ui", "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]project
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	var id string
	for key := range saved {
		id = key
	}

	w = get("/sidebar?project=" + id)
	for _, want := range []string{
		`<div id="sidebar-view">`, `aria-current="true">Projects</a>`,
		`hx-get="/projects/` + id + `/list?active="`, "Start instance in alpha",
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("project sidebar is missing %q:\n%s", want, w.Body.String())
		}
	}
	if w.Header().Get("HX-Push-Url") != "/projects/"+id {
		t.Errorf("project sidebar location = %q", w.Header().Get("HX-Push-Url"))
	}

	w = get("/sidebar?view=projects")
	// Tau isn't running, so the list shows its error notice instead of rows;
	// the row markup is covered by TestProjectTemplates.
	if w.Header().Get("HX-Push-Url") != "/projects" || !strings.Contains(w.Body.String(), "Add a project") {
		t.Errorf("projects sidebar is wrong: %s", w.Body.String())
	}

	w = get("/sidebar")
	if !strings.Contains(w.Body.String(), `id="directory"`) || strings.Contains(w.Body.String(), "project-row") {
		t.Errorf("instances sidebar is wrong:\n%s", w.Body.String())
	}
	if w.Header().Get("HX-Push-Url") != "/" {
		t.Errorf("instances sidebar location = %q", w.Header().Get("HX-Push-Url"))
	}

	w = get("/sidebar?project=gone")
	if w.Header().Get("HX-Push-Url") != "/projects" || !strings.Contains(w.Body.String(), "Add a project") {
		t.Errorf("a gone project should fall back to the top level: %s", w.Body.String())
	}
}

func TestProjectForm(t *testing.T) {
	dir := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	h := newApp(t.Context(), filepath.Join(dir, "unused.sock"), "test-password", dir, nil)
	post := func(form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("HX-Request", "true")
		r.Header.Set("Origin", "http://example.com")
		r.SetBasicAuth("tau", "test-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	alpha := filepath.Join(dir, "alpha")
	if err := os.MkdirAll(alpha, 0o700); err != nil {
		t.Fatal(err)
	}
	w := post(url.Values{"name": {"Alpha"}, "path": {alpha}})
	if w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("HX-Trigger") != "instanceListRefresh" {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(state, "tau-ui", "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]project
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 {
		t.Fatalf("saved projects = %s", raw)
	}
	for _, p := range saved {
		if p.Name != "Alpha" || p.Path != alpha {
			t.Errorf("saved project = %+v", p)
		}
		if w := post(url.Values{"path": {alpha}}); !strings.Contains(w.Body.String(), "already the project") ||
			w.Header().Get("HX-Retarget") != "#add-project-notice" {
			t.Errorf("duplicate directory: %d %s", w.Code, w.Body.String())
		}
		if w := post(url.Values{"path": {"relative/x"}}); !strings.Contains(w.Body.String(), "absolute") {
			t.Errorf("relative path: %d %s", w.Code, w.Body.String())
		}
	}

	r := httptest.NewRequest(http.MethodGet, "/projects", nil)
	r.SetBasicAuth("tau", "test-password")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Add a project") {
		t.Errorf("GET /projects: %d %s", w.Code, w.Body.String())
	}

	for id := range saved {
		r := httptest.NewRequest(http.MethodPost, "/projects/"+id+"/remove", strings.NewReader(""))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("HX-Request", "true")
		r.Header.Set("Origin", "http://example.com")
		r.SetBasicAuth("tau", "test-password")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get("HX-Redirect") != "/projects" {
			t.Errorf("remove project: %d %s", w.Code, w.Body.String())
		}
	}
	if len(newProjectStore(filepath.Join(state, "tau-ui", "projects.json")).list()) != 0 {
		t.Error("remove didn't persist")
	}
}

// A start from a project's panel opens the conversation in that project: the
// redirect carries the project, so the sidebar stays scoped instead of
// dropping back to the full Instances view.
func TestStartKeepsProjectScope(t *testing.T) {
	dir := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	alpha := filepath.Join(dir, "alpha")
	if err := os.MkdirAll(alpha, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	commands := make(chan json.RawMessage, 8)
	var modelJSON, queueJSON atomic.Pointer[string]
	modelJSON.Store(new(`"anthropic/claude-opus-5-5"`))
	queueJSON.Store(new(`{"steering":0,"follow_up":0,"items":[]}`))
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go fakeRPC(t, coord.NewLink(conn), commands, &modelJSON, &queueJSON)
		}
	}()
	h := newApp(t.Context(), socket, "test-password", dir, nil)
	post := func(form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/start", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("HX-Request", "true")
		r.Header.Set("Origin", "http://example.com")
		r.SetBasicAuth("tau", "test-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	add := func(form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/projects", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("HX-Request", "true")
		r.Header.Set("Origin", "http://example.com")
		r.SetBasicAuth("tau", "test-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if w := add(url.Values{"path": {alpha}}); w.Code != http.StatusOK {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(state, "tau-ui", "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]project
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	var id string
	for key := range saved {
		id = key
	}

	for _, test := range []struct {
		name    string
		cwd     string
		project string
		want    string
	}{
		{"from the project's panel", alpha, id, "/worker/started?project=" + id},
		{"without a project", alpha, "", "/worker/started"},
		{"with an unknown project", alpha, "gone", "/worker/started"},
		{"with a project the directory isn't in", dir, id, "/worker/started"},
	} {
		if got := post(url.Values{"cwd": {test.cwd}, "project": {test.project}}).Header().Get("HX-Redirect"); got != test.want {
			t.Errorf("%s: redirect %q, want %q", test.name, got, test.want)
		}
	}
}
