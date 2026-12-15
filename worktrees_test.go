package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

// needGit skips worktree tests when git isn't installed; everything they
// cover needs the real binary's on-disk behavior.
func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't available")
	}
}

// gitRun runs one git command in dir and fails the test on any error.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// initRepo creates dir as a git repository with one commit on main.
func initRepo(t *testing.T, dir string) {
	t.Helper()
	needGit(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "-c", "user.email=test@example.com", "-c", "user.name=test", "commit", "-m", "init")
}

// addWorktree is `git -C repo worktree add [args…] target`.
func addWorktree(t *testing.T, repo, target string, args ...string) {
	t.Helper()
	needGit(t)
	gitRun(t, repo, append([]string{"worktree", "add"}, append(args, target)...)...)
}

func TestLinkedMainGitDir(t *testing.T) {
	needGit(t)
	root := t.TempDir()

	proj := filepath.Join(root, "proj")
	initRepo(t, proj)

	// A main checkout and anything inside it are not linked worktrees.
	for _, dir := range []string{proj, filepath.Join(proj, "sub", "inner")} {
		if err := os.MkdirAll(filepath.Join(proj, "sub", "inner"), 0o700); err != nil {
			t.Fatal(err)
		}
		if main, ok := linkedMainGitDir(dir); ok {
			t.Errorf("linkedMainGitDir(%s) = %q, true; want not a linked worktree", dir, main)
		}
	}

	// Convention 2: worktrees in a sibling directory of the checkout.
	feat := filepath.Join(root, "proj.branches", "feat")
	addWorktree(t, proj, feat)
	wantMain := filepath.Join(proj, ".git")
	for _, dir := range []string{feat, filepath.Join(feat, "deep", "inner")} {
		if err := os.MkdirAll(filepath.Join(feat, "deep", "inner"), 0o700); err != nil {
			t.Fatal(err)
		}
		if main, ok := linkedMainGitDir(dir); !ok || main != wantMain {
			t.Errorf("linkedMainGitDir(%s) = %q, %v; want %q, true", dir, main, ok, wantMain)
		}
	}

	// Convention 1: worktrees beside a .bare container.
	seed := filepath.Join(root, "seed")
	initRepo(t, seed)
	container := filepath.Join(root, "w")
	if err := os.MkdirAll(container, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, container, "clone", "--bare", seed, ".bare")
	mainWt := filepath.Join(container, "main")
	addWorktree(t, filepath.Join(container, ".bare"), mainWt)
	if main, ok := linkedMainGitDir(mainWt); !ok || main != filepath.Join(container, ".bare") {
		t.Errorf("linkedMainGitDir(%s) = %q, %v; want %q, true", mainWt, main, ok, filepath.Join(container, ".bare"))
	}

	// A .git file git wouldn't produce is never claimed.
	for _, content := range []string{"hello", "gitdir: /tmp/elsewhere/repo"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if main, ok := linkedMainGitDir(dir); ok {
			t.Errorf("linkedMainGitDir with .git %q claimed main %q", content, main)
		}
	}
}

func TestRepoAt(t *testing.T) {
	needGit(t)
	root := t.TempDir()

	proj := filepath.Join(root, "proj")
	initRepo(t, proj)
	info, ok := repoAt(proj)
	if !ok || info.GitDir != filepath.Join(proj, ".git") || info.Bare || info.Linked {
		t.Errorf("repoAt(%s) = %+v, %v", proj, info, ok)
	}

	seed := filepath.Join(root, "seed")
	initRepo(t, seed)
	container := filepath.Join(root, "w")
	if err := os.MkdirAll(container, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, container, "clone", "--bare", seed, ".bare")
	info, ok = repoAt(container)
	if !ok || info.GitDir != filepath.Join(container, ".bare") || !info.Bare {
		t.Errorf("repoAt(%s) = %+v, %v; want the .bare container", container, info, ok)
	}

	// The project registered at the bare repository itself.
	info, ok = repoAt(filepath.Join(container, ".bare"))
	if !ok || info.GitDir != filepath.Join(container, ".bare") || !info.Bare {
		t.Errorf("repoAt(bare repo) = %+v, %v; want the repo itself", info, ok)
	}

	// The container-root .git trick: a relative gitdir pointing at the bare
	// repo (the cforth layout).
	cf := filepath.Join(root, "cf")
	if err := os.MkdirAll(cf, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, cf, "clone", "--bare", seed, ".bare")
	if err := os.WriteFile(filepath.Join(cf, ".git"), []byte("gitdir: .bare\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, ok = repoAt(cf)
	if !ok || info.GitDir != filepath.Join(cf, ".bare") || !info.Bare {
		t.Errorf("repoAt(%s) = %+v, %v; want the .bare the gitdir names", cf, info, ok)
	}

	// A submodule-style .git file names an ordinary gitdir.
	module := filepath.Join(root, "modules", "m")
	initRepo(t, module)
	modProj := filepath.Join(root, "modproj")
	if err := os.MkdirAll(modProj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modProj, ".git"), []byte("gitdir: "+filepath.Join(module, ".git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, ok = repoAt(modProj)
	if !ok || info.GitDir != filepath.Join(module, ".git") || info.Bare || info.Linked {
		t.Errorf("repoAt(submodule checkout) = %+v, %v", info, ok)
	}

	// A worktree-rooted project still gets a panel, marked linked.
	feat := filepath.Join(root, "proj.branches", "feat")
	addWorktree(t, proj, feat)
	info, ok = repoAt(feat)
	if !ok || !info.Linked {
		t.Errorf("repoAt(worktree %s) = %+v, %v; want linked", feat, info, ok)
	}
	if info, ok = repoAt(filepath.Join(root, "plain")); ok {
		t.Errorf("repoAt(plain) = %+v, %v", info, ok)
	}
}

func TestWorktreesOf(t *testing.T) {
	needGit(t)
	proj := filepath.Join(t.TempDir(), "proj")
	initRepo(t, proj)
	root := filepath.Dir(proj)

	feat := filepath.Join(root, "proj.branches", "feat")
	addWorktree(t, proj, feat)
	other := filepath.Join(root, "proj.branches", "other")
	addWorktree(t, proj, other, "-b", "other")
	detached := filepath.Join(root, "proj.branches", "loose")
	addWorktree(t, proj, detached, "--detach")

	wts := worktreesOf(filepath.Join(proj, ".git"))
	if len(wts) != 3 {
		t.Fatalf("worktreesOf = %+v; want 3 entries", wts)
	}
	for i, wt := range wts {
		if i > 0 && wt.Path <= wts[i-1].Path {
			t.Errorf("worktrees not ordered by path: %v", wts)
		}
	}
	byName := func(name string) worktree {
		for _, wt := range wts {
			if wt.Name == name {
				return wt
			}
		}
		return worktree{}
	}
	if wt := byName("feat"); wt.Branch != "feat" || wt.Label() != "feat" {
		t.Errorf("feat worktree = %+v", wt)
	}
	if wt := byName("loose"); wt.Branch != "" || wt.Label() != "loose" {
		t.Errorf("detached worktree = %+v; label falls back to the name", wt)
	}

	// A worktree whose directory vanished is prunable, not listable.
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	wts = worktreesOf(filepath.Join(proj, ".git"))
	if len(wts) != 2 {
		t.Errorf("worktreesOf after removal = %+v; want 2 entries", wts)
	}
}

func TestWorktreeMembership(t *testing.T) {
	needGit(t)
	root := t.TempDir()

	// A repo nested inside a bigger project directory: both projects claim
	// its worktrees, and the deepest project wins.
	code := filepath.Join(root, "code")
	proj := filepath.Join(code, "proj")
	initRepo(t, proj)
	feat := filepath.Join(root, "proj.branches", "feat")
	addWorktree(t, proj, feat)

	store := newProjectStore("")
	codeProject, err := store.add("Code", code)
	if err != nil {
		t.Fatal(err)
	}
	projProject, err := store.add("Proj", proj)
	if err != nil {
		t.Fatal(err)
	}
	a := app{projects: store}

	inWorktree := instance{Instance: coord.Instance{ID: "w1", CWD: filepath.Join(feat, "sub")}}
	inRepo := instance{Instance: coord.Instance{ID: "w2", CWD: proj}}
	elsewhere := instance{Instance: coord.Instance{ID: "w3", CWD: filepath.Join(root, "other")}}

	groups, other := a.projectGroups([]instance{inWorktree, inRepo, elsewhere}, "")
	if len(other) != 1 || other[0].ID != "w3" {
		t.Errorf("other = %+v; only the unrelated instance belongs there", other)
	}
	for _, g := range groups {
		switch g.Project.ID {
		case codeProject.ID:
			// The checkout instance keeps today's first-match grouping; the
			// code project's name sorts first among the two prefixes that hold it.
			if len(g.Items) != 1 || g.Items[0].ID != "w2" {
				t.Errorf("project %s items = %+v", g.Project.Name, g.Items)
			}
		case projProject.ID:
			// The worktree instance lands on the repo's own project: the
			// deepest project holding the repository wins.
			if len(g.Items) != 1 || g.Items[0].ID != "w1" {
				t.Errorf("project %s items = %+v", g.Project.Name, g.Items)
			}
		}
	}

	scoped := projectCards([]instance{inWorktree, elsewhere}, projProject)
	if len(scoped) != 1 || scoped[0].ID != "w1" || scoped[0].Project != projProject.ID {
		t.Errorf("projectCards = %+v; want the worktree instance stamped with the project", scoped)
	}
}

func TestExternalWorktreeWithSeparateGitDir(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "tau-ui")
	initRepo(t, checkout)
	gitDir := filepath.Join(root, "tau-ui-metadata")
	gitRun(t, checkout, "init", "--separate-git-dir", gitDir)
	worktree := filepath.Join(root, "tau-ui.branches", "project-activity", "project-activity")
	addWorktree(t, checkout, worktree)

	store := newProjectStore("")
	p, err := store.add("Tau UI", checkout)
	if err != nil {
		t.Fatal(err)
	}
	a := app{projects: store}
	cwd := filepath.Join(worktree, "subdir")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	card := summary(coord.Instance{ID: "external", CWD: cwd, State: coord.StateWorking})
	groups, other := a.projectActivity([]instance{card})
	if len(groups) != 1 || groups[0].Key != "working" || len(groups[0].Rows) != 1 || groups[0].Rows[0].Project.ID != p.ID || len(other) != 0 {
		t.Errorf("project activity = %+v, Other folders = %q; want the external instance under Tau UI", groups, ids(other))
	}
	if scoped := projectCards([]instance{card}, p); len(scoped) != 1 || scoped[0].Project != p.ID {
		t.Errorf("scoped cards = %+v; want the external instance in the project", scoped)
	}
	if got, want := a.startRedirect(card.ID, card.CWD, p.ID), "/worker/external?project="+p.ID; got != want {
		t.Errorf("project redirect = %q, want %q", got, want)
	}
}

func TestSuggestWorktreeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projDir := filepath.Join(t.TempDir(), "tau-ui")

	p := project{ID: "abc", Name: "tau-ui", Path: projDir}
	info := repoInfo{GitDir: filepath.Join(projDir, ".git")}

	// The stored choice wins.
	stored := project(p)
	stored.WorktreeDir = filepath.Join(home, "somewhere")
	if got := suggestWorktreeDir(stored, nil, info); got != stored.WorktreeDir {
		t.Errorf("suggest with stored dir = %q", got)
	}

	// A bare repository: suggestions go beside it, whether the project is
	// the container or the bare repo itself.
	if got := suggestWorktreeDir(p, nil, repoInfo{GitDir: filepath.Join(projDir, ".bare"), Bare: true}); got != projDir {
		t.Errorf("suggest for bare container = %q", got)
	}
	if got := suggestWorktreeDir(p, nil, repoInfo{GitDir: projDir, Bare: true}); got != filepath.Dir(projDir) {
		t.Errorf("suggest for bare repo project = %q", got)
	}

	// One existing worktree: follow its parent.
	existing := []worktree{{Name: "feat", Path: filepath.Join(projDir+".branches", "feat")}}
	if got := suggestWorktreeDir(p, existing, info); got != projDir+".branches" {
		t.Errorf("suggest with one worktree = %q", got)
	}

	// Several parents and no convention: fall back to .branches when it exists.
	if err := os.MkdirAll(projDir+".branches", 0o700); err != nil {
		t.Fatal(err)
	}
	spread := append(existing, worktree{Name: "x", Path: filepath.Join(home, "wt", "x")})
	if got := suggestWorktreeDir(p, spread, info); got != projDir+".branches" {
		t.Errorf("suggest with .branches present = %q", got)
	}

	// Nothing to go on: ~/worktrees/<project name>.
	if err := os.RemoveAll(projDir + ".branches"); err != nil {
		t.Fatal(err)
	}
	if got := suggestWorktreeDir(p, nil, info); got != filepath.Join(home, "worktrees", "tau-ui") {
		t.Errorf("suggest with nothing to go on = %q", got)
	}
}

func TestValidWorktreeName(t *testing.T) {
	for _, name := range []string{"hotfix", "feature/x", "v1.2", "x.y"} {
		if err := validWorktreeName(name); err != nil {
			t.Errorf("validWorktreeName(%q) = %v", name, err)
		}
	}
	for _, name := range []string{"", " ", "bad name", "-flag", "..", "a/../b", "tip.lock", "@", "dot./x", "x~", strings.Repeat("n", 65)} {
		if err := validWorktreeName(name); err == nil {
			t.Errorf("validWorktreeName(%q) passed", name)
		}
	}
}

// worktreeTestApp starts the app against a fake coordinator whose started
// instances have id "started" and echo the requested directory. It returns
// the handler, a POST helper, the started cwds, and the fixture and state
// directories.
func worktreeTestApp(t *testing.T) (h http.Handler, post func(path string, values url.Values) *httptest.ResponseRecorder, started <-chan string, dir, state string) {
	t.Helper()
	dir = t.TempDir()
	state = t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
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
	h = newApp(t.Context(), socket, "test-password", dir, nil)
	post = func(path string, values url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("HX-Request", "true")
		r.Header.Set("Origin", "http://example.com")
		r.SetBasicAuth("tau", "test-password")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	startedC := make(chan string, 8)
	go func() {
		for raw := range commands {
			var cwd string
			if err := json.Unmarshal(raw, &cwd); err != nil {
				t.Errorf("started cwd: %v", err)
				continue
			}
			startedC <- cwd
		}
	}()
	return h, post, startedC, dir, state
}

// storedProjects reads the persisted project store.
func storedProjects(t *testing.T, state string) map[string]project {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "tau-ui", "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]project
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

// projectIDByPath finds the id of the project registered at path.
func projectIDByPath(t *testing.T, saved map[string]project, path string) string {
	t.Helper()
	for id, p := range saved {
		if p.Path == path {
			return id
		}
	}
	t.Fatalf("no project registered at %s", path)
	return ""
}

// The create flow end to end: the worktree lands on disk, git accepts it, and
// an instance starts inside it with the project scope kept.
func TestCreateWorktree(t *testing.T) {
	needGit(t)
	_, post, started, dir, state := worktreeTestApp(t)

	alpha := filepath.Join(dir, "alpha")
	initRepo(t, alpha)
	plain := filepath.Join(dir, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}

	if w := post("/projects", url.Values{"path": {alpha}}); w.Code != http.StatusOK {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), alpha)

	w := post("/projects/"+id+"/worktrees", url.Values{"name": {"hotfix"}, "dir": {alpha + ".branches"}, "branch": {""}})
	wantRedirect := "/worker/started?project=" + id
	if w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != wantRedirect {
		t.Fatalf("create = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}

	// Git accepts the worktree, and the started instance points into it.
	target := filepath.Join(alpha+".branches", "hotfix")
	if fi, err := os.Stat(filepath.Join(target, "README.md")); err != nil || fi.IsDir() {
		t.Errorf("worktree checkout missing README: %v", err)
	}
	var listed strings.Builder
	checkout := exec.Command("git", "-C", alpha, "worktree", "list")
	checkout.Stdout = &listed
	if err := checkout.Run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed.String(), target) {
		t.Errorf("git worktree list =\n%s; want %s", listed.String(), target)
	}
	if gotCWD := <-started; gotCWD != target {
		t.Errorf("started instance cwd = %q, want %q", gotCWD, target)
	}

	// "Run without sandbox" from the start panel carries over to the new
	// worktree's instance.
	w = post("/projects/"+id+"/worktrees", url.Values{"name": {"unsafe"}, "dir": {alpha + ".branches"}, "unsafe": {"1"}})
	if w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != wantRedirect {
		t.Fatalf("unsafe create = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	if gotCWD, want := <-started, "unsafe:"+filepath.Join(alpha+".branches", "unsafe"); gotCWD != want {
		t.Errorf("unsafe started instance = %q, want %q", gotCWD, want)
	}

	// The location is remembered for the next dialog.
	if got := storedProjects(t, state)[id].WorktreeDir; got != alpha+".branches" {
		t.Errorf("stored worktree dir = %q", got)
	}

	// Failures report inline and create nothing. The plain project gets its
	// own id for the not-a-repository case.
	if w := post("/projects", url.Values{"path": {plain}}); w.Code != http.StatusOK {
		t.Fatalf("add plain project: %d %s", w.Code, w.Body.String())
	}
	plainID := projectIDByPath(t, storedProjects(t, state), plain)
	if err := os.MkdirAll(filepath.Join(alpha+".branches", "taken"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		label, id string
		values    url.Values
		want      string
	}{
		{"missing name", id, url.Values{"dir": {alpha + ".branches"}}, "Give the worktree a name"},
		{"bad name", id, url.Values{"name": {"bad name"}, "dir": {alpha + ".branches"}}, "contain spaces"},
		{"existing target", id, url.Values{"name": {"taken"}, "dir": {alpha + ".branches"}}, "already exists"},
		{"relative dir", id, url.Values{"name": {"x"}, "dir": {"rel"}}, "absolute"},
		{"not a repo", plainID, url.Values{"name": {"x"}, "dir": {plain + ".wt"}}, "a git repository on the Tau host"},
		{"missing project", "gone", url.Values{"name": {"x"}, "dir": {alpha + ".branches"}}, "already gone"},
	} {
		w := post("/projects/"+test.id+"/worktrees", test.values)
		if w.Header().Get("HX-Redirect") != "" {
			t.Errorf("%s: redirected anyway", test.label)
		}
		if !strings.Contains(w.Body.String(), test.want) {
			t.Errorf("%s: body %s; want it to mention %q", test.label, w.Body.String(), test.want)
		}
	}
}

func worktreeProjectPage(h http.Handler, id string) string {
	r := httptest.NewRequest(http.MethodGet, "/projects/"+id, nil)
	r.SetBasicAuth("tau", "test-password")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Body.String()
}

func TestCreateWorktreeOnExistingBranch(t *testing.T) {
	needGit(t)
	h, post, started, dir, state := worktreeTestApp(t)
	repo := filepath.Join(dir, "repo")
	initRepo(t, repo)
	gitRun(t, repo, "branch", "feature/htmx")
	gitRun(t, repo, "pack-refs", "--all")
	gitRun(t, repo, "update-ref", "refs/remotes/origin/remote-only", "HEAD")
	// Discovery from a linked project still accounts for the main checkout.
	linked := filepath.Join(dir, "linked")
	addWorktree(t, repo, linked, "-b", "occupied")
	if w := post("/projects", url.Values{"path": {linked}}); w.Code != http.StatusOK {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), linked)
	page := worktreeProjectPage(h, id)
	if !strings.Contains(page, `<option value="feature/htmx">feature/htmx</option>`) {
		t.Fatal("the available branch is missing from the dialog")
	}
	for _, branch := range []string{"main", "occupied", "origin/remote-only"} {
		if strings.Contains(page, `<option value="`+branch+`">`) {
			t.Errorf("dialog offers unavailable branch %q", branch)
		}
	}

	endpoint := "/projects/" + id + "/worktrees"
	w := post(endpoint, url.Values{"dir": {dir}, "branch": {"feature/htmx"}})
	if want := "/worker/started?project=" + id; w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != want {
		t.Fatalf("create on existing branch = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	target := filepath.Join(dir, "feature", "htmx")
	if got := <-started; got != target {
		t.Errorf("started instance in %q, want %q", got, target)
	}
	out, err := exec.Command("git", "-C", target, "symbolic-ref", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(out)) != "refs/heads/feature/htmx" {
		t.Fatalf("new checkout's HEAD = %q, %v; want refs/heads/feature/htmx", out, err)
	}
	if strings.Contains(worktreeProjectPage(h, id), `id="wt-branch"`) {
		t.Error("dialog still has a branch picker when all local branches are checked out")
	}

	w = post(endpoint, url.Values{"name": {"another"}, "dir": {dir}, "branch": {"feature/htmx"}})
	if w.Header().Get("HX-Redirect") != "" || !strings.Contains(w.Body.String(), "no longer available") {
		t.Fatalf("create on checked-out branch = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
}

// A bare-container project (the .bare convention) creates its worktrees
// beside the container: git must be pointed at .bare directly.
func TestCreateWorktreeInBareContainer(t *testing.T) {
	needGit(t)
	h, post, started, dir, state := worktreeTestApp(t)

	seed := filepath.Join(dir, "seed")
	initRepo(t, seed)
	container := filepath.Join(dir, "tau")
	if err := os.MkdirAll(container, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, container, "clone", "--bare", seed, ".bare")

	if w := post("/projects", url.Values{"path": {container}}); w.Code != http.StatusOK {
		t.Fatalf("add container project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), container)

	page := worktreeProjectPage(h, id)
	if !strings.Contains(page, `<option value="main">main</option>`) {
		t.Fatal("bare repo's default branch isn't offered before it has a worktree")
	}
	w := post("/projects/"+id+"/worktrees", url.Values{"name": {"ignored"}, "dir": {container}, "branch": {"main"}})
	if want := "/worker/started?project=" + id; w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != want {
		t.Fatalf("create in container = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	var listed strings.Builder
	listing := exec.Command("git", "-C", filepath.Join(container, ".bare"), "worktree", "list")
	listing.Stdout = &listed
	if err := listing.Run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed.String(), filepath.Join(container, "main")) {
		t.Errorf("git worktree list =\n%s", listed.String())
	}
	if gotCWD := <-started; gotCWD != filepath.Join(container, "main") {
		t.Errorf("started instance cwd = %q", gotCWD)
	}

	// The project's start panel offers the worktrees without a main entry,
	// and suggests the container for the next creation.
	page = worktreeProjectPage(h, id)
	if strings.Contains(page, `id="wt-branch"`) {
		t.Error("branch picker is still visible after checking out the last branch")
	}
	if !strings.Contains(page, `main - worktree - `) || strings.Contains(page, `Main worktree`) {
		t.Errorf("container project page =\n%s", page)
	}
	if !strings.Contains(page, `name="dir" value="`+container+`"`) {
		t.Errorf("container project page missing suggestion:\n%s", page)
	}
}

// The cforth2 shape: the project is registered at the bare repository itself.
func TestCreateWorktreeAtBareRepo(t *testing.T) {
	needGit(t)
	_, post, started, dir, state := worktreeTestApp(t)

	seed := filepath.Join(dir, "seed")
	initRepo(t, seed)
	container := filepath.Join(dir, "cforth")
	if err := os.MkdirAll(container, 0o700); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(container, ".bare")
	gitRun(t, container, "clone", "--bare", seed, ".bare")

	if w := post("/projects", url.Values{"path": {bare}}); w.Code != http.StatusOK {
		t.Fatalf("add bare project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), bare)

	w := post("/projects/"+id+"/worktrees", url.Values{"name": {"main"}, "dir": {container}})
	if want := "/worker/started?project=" + id; w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != want {
		t.Fatalf("create at bare = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	var listed strings.Builder
	listing := exec.Command("git", "-C", bare, "worktree", "list")
	listing.Stdout = &listed
	if err := listing.Run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed.String(), filepath.Join(container, "main")) {
		t.Errorf("git worktree list =\n%s", listed.String())
	}
	if gotCWD := <-started; gotCWD != filepath.Join(container, "main") {
		t.Errorf("started instance cwd = %q", gotCWD)
	}
}

// A project rooted at a linked worktree creates worktrees of the same
// repository: git discovers it through the worktree's .git file.
func TestCreateWorktreeFromLinkedProject(t *testing.T) {
	needGit(t)
	_, post, started, dir, state := worktreeTestApp(t)

	proj := filepath.Join(dir, "proj")
	initRepo(t, proj)
	feat := filepath.Join(dir, "proj.branches", "feat")
	addWorktree(t, proj, feat)

	if w := post("/projects", url.Values{"path": {feat}}); w.Code != http.StatusOK {
		t.Fatalf("add worktree project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), feat)

	w := post("/projects/"+id+"/worktrees", url.Values{"name": {"next"}, "dir": {dir}})
	if want := "/worker/started?project=" + id; w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != want {
		t.Fatalf("create from linked = %d %q %s", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	var listed strings.Builder
	listing := exec.Command("git", "-C", proj, "worktree", "list")
	listing.Stdout = &listed
	if err := listing.Run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed.String(), filepath.Join(dir, "next")) {
		t.Errorf("git worktree list =\n%s", listed.String())
	}
	if gotCWD := <-started; gotCWD != filepath.Join(dir, "next") {
		t.Errorf("started instance cwd = %q", gotCWD)
	}
}

func TestProjectPageWithWorktrees(t *testing.T) {
	var out strings.Builder
	wts := []worktree{{Name: "tau-ui-gh-pages", Branch: "gh-pages", Path: "/tmp/gh"}, {Name: "loose", Path: "/tmp/loose"}}
	v := pageView{
		Projects: &projectsView{},
		Project:  &project{ID: "abc", Name: "Alpha", Path: "/tmp/alpha"},
		Start: &startPanelView{
			Worktrees: wts, HasMain: true, Git: true,
			Suggest: "/tmp/alpha.branches", Selected: "/tmp/alpha",
		},
	}
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		`<select id="wt-select" name="cwd">`,
		`value="/tmp/alpha" selected>Main worktree — /tmp/alpha`,
		`gh-pages - worktree - /tmp/gh`,
		`loose - worktree - /tmp/loose`, // a detached worktree falls back to its name
		`<option value="">New worktree…</option>`,
		`data-open-wt-dialog`,
		`id="wt-dialog"`,
		`hx-post="/projects/abc/worktrees" hx-include=".start-panel [name=unsafe]"`,
		`name="dir" value="/tmp/alpha.branches"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("worktree start panel is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `name="cwd" value="/tmp/alpha"`) {
		t.Errorf("worktree panel kept the hidden directory input:\n%s", got)
	}

	// A conversation in a worktree starts the select on that worktree.
	out.Reset()
	v.Start.Selected = "/tmp/gh"
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	if !strings.Contains(got, `value="/tmp/gh" selected>gh-pages - worktree`) || strings.Contains(got, `value="/tmp/alpha" selected`) {
		t.Errorf("select doesn't start on the conversation's worktree:\n%s", got)
	}
	v.Start.Selected = "/tmp/alpha"

	// A git project without worktrees keeps the plain button and offers creation.
	out.Reset()
	v.Start = &startPanelView{Git: true, HasMain: true, Suggest: "/tmp/alpha.branches"}
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	if strings.Contains(got, `id="wt-select"`) {
		t.Errorf("panel shows a select without worktrees:\n%s", got)
	}
	if strings.Contains(got, `id="wt-branch"`) {
		t.Errorf("dialog shows a select without branches:\n%s", got)
	}
	for _, want := range []string{`name="cwd" value="/tmp/alpha"`, `data-open-wt-dialog`, `id="wt-dialog"`} {
		if !strings.Contains(got, want) {
			t.Errorf("plain panel with creation is missing %q:\n%s", want, got)
		}
	}

	// Without git data at all, the panel is exactly today's: plain form, no dialog.
	out.Reset()
	v.Start = nil
	if err := pages.ExecuteTemplate(&out, "page", v); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	if strings.Contains(got, "data-open-wt-dialog") || strings.Contains(got, "id=\"wt-dialog\"") {
		t.Errorf("non-git project shows worktree controls:\n%s", got)
	}
	if !strings.Contains(got, `name="cwd" value="/tmp/alpha"`) || !strings.Contains(got, "Start instance in Alpha") {
		t.Errorf("non-git project lost the plain panel:\n%s", got)
	}
}

func TestStartPanelSelectFor(t *testing.T) {
	wts := []worktree{{Path: "/tmp/alpha/.worktrees/nested"}, {Path: "/tmp/gh"}}
	for _, tc := range []struct {
		cwd, want string
		hasMain   bool
	}{
		{"", "/tmp/alpha", true},
		{"/tmp/alpha/sub", "/tmp/alpha", true},
		{"/tmp/gh", "/tmp/gh", true},
		{"/tmp/gh/src/", "/tmp/gh", true},
		{"/tmp/alpha/.worktrees/nested/x", "/tmp/alpha/.worktrees/nested", true}, // deepest wins
		{"/elsewhere", "/tmp/alpha", true},
		{"/tmp/alpha", "", false}, // a bare container has no main option
	} {
		s := &startPanelView{Worktrees: wts, HasMain: tc.hasMain}
		if tc.hasMain {
			s.Selected = "/tmp/alpha"
		}
		s.selectFor("/tmp/alpha", tc.cwd)
		if s.Selected != tc.want {
			t.Errorf("selectFor(%q) = %q, want %q", tc.cwd, s.Selected, tc.want)
		}
	}
	var nilPanel *startPanelView
	nilPanel.selectFor("/tmp/alpha", "/tmp/alpha") // a non-git project has no panel
}

// A conversation opened inside a project keeps the worktree select and the
// create action, not just the plain start button.
func TestConversationKeepsWorktreePanel(t *testing.T) {
	needGit(t)
	h, post, _, dir, state := worktreeTestApp(t)
	proj := filepath.Join(dir, "proj")
	initRepo(t, proj)
	addWorktree(t, proj, filepath.Join(dir, "proj.branches", "feat"))
	if w := post("/projects", url.Values{"path": {proj}}); w.Code != http.StatusOK {
		t.Fatalf("add project: %d %s", w.Code, w.Body.String())
	}
	id := projectIDByPath(t, storedProjects(t, state), proj)

	r := httptest.NewRequest(http.MethodGet, "/worker/worker?project="+id, nil)
	r.SetBasicAuth("tau", "test-password")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	got := w.Body.String()
	for _, want := range []string{`id="wt-select"`, "feat - worktree - ", `data-open-wt-dialog`, `id="wt-dialog"`} {
		if !strings.Contains(got, want) {
			t.Errorf("conversation page is missing %q:\n%s", want, got)
		}
	}
}
