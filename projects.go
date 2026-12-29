package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

// project is a named directory on the Tau host. Instances whose working
// directory is inside it group under it in the Projects view.
type project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	// WorktreeDir remembers where the newest worktree was created, so the
	// create dialog suggests the same place again.
	WorktreeDir string `json:"worktreeDir,omitempty"`
}

// projectStore keeps projects in memory and saves every change to one file,
// the same way dismissed usage limits are stored.
type projectStore struct {
	mu       sync.Mutex
	projects map[string]project
	path     string
}

func newProjectStore(path string) *projectStore {
	s := &projectStore{projects: map[string]project{}, path: path}
	s.load()
	return s
}

// load restores the saved projects. Without a readable file the store starts
// empty; the UI can still add projects.
func (s *projectStore) load() {
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		err = json.Unmarshal(data, &s.projects)
	}
	if err != nil {
		s.projects = map[string]project{}
		log.Printf("load projects: %v", err)
	}
}

// save replaces the file atomically. Caller holds mu.
func (s *projectStore) save() {
	if s.path == "" {
		return
	}
	data, err := json.Marshal(s.projects)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(s.path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(s.path+".tmp", data, 0o600)
	}
	if err == nil {
		err = os.Rename(s.path+".tmp", s.path)
	}
	if err != nil {
		log.Printf("save projects: %v", err)
	}
}

// add stores name for the directory dir. The name defaults to the
// directory's base name, and each directory and name belongs to one project.
func (s *projectStore) add(name, dir string) (project, error) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return project{}, errors.New("Enter an absolute directory on the Tau host.")
	}
	if len(dir) > maxProjectPath {
		return project{}, errors.New("That directory path is too long.")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return project{}, fmt.Errorf("%s isn't a directory on the Tau host.", dir)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = filepath.Base(dir)
	}
	if len(name) > 64 {
		return project{}, errors.New("Use a shorter project name.")
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return project{}, errors.New("A project name can't contain slashes.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.projects {
		if p.Path == dir {
			return project{}, fmt.Errorf("%s is already the project %s.", dir, p.Name)
		}
		if strings.EqualFold(p.Name, name) {
			return project{}, fmt.Errorf("There's already a project named %s.", p.Name)
		}
	}
	id, err := s.newID()
	if err != nil {
		return project{}, err
	}
	p := project{ID: id, Name: name, Path: dir}
	s.projects[id] = p
	s.save()
	return p, nil
}

// newID returns an unused random id. Caller holds mu.
func (s *projectStore) newID() (string, error) {
	for range 10 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("make project id: %w", err)
		}
		id := hex.EncodeToString(b[:])
		if _, used := s.projects[id]; !used {
			return id, nil
		}
	}
	return "", errors.New("make project id: every try collided")
}

func (s *projectStore) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.projects[id]; !ok {
		return false
	}
	delete(s.projects, id)
	s.save()
	return true
}

// setWorktreeDir records where a project's newest worktree was created, so
// the create dialog suggests it again next time.
func (s *projectStore) setWorktreeDir(id, dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return
	}
	p.WorktreeDir = dir
	s.projects[id] = p
	s.save()
}

func (s *projectStore) get(id string) (project, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	return p, ok
}

// list returns the projects ordered by name.
func (s *projectStore) list() []project {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Collect(maps.Values(s.projects))
	slices.SortFunc(out, func(a, b project) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.Name, b.Name))
	})
	return out
}

// under reports whether path is dir itself or inside it.
func under(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	if path == dir {
		return true
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// projectGroup is one project and the instances running inside it.
type projectGroup struct {
	Project  project
	Selected bool
	Items    []instance
}

// projectsView is the top of the Projects area: every project as a row.
type projectsView struct {
	Error  string
	Groups []projectActivityGroup
	Other  []instance
}

type projectActivityGroup struct {
	Key, Title string
	Rows       []projectRow
}

type projectRow struct {
	Project project
	Counts  []projectStatusCount
	// Machines is where the project's instances run, with more than one
	// machine.
	Machines []machineCount
}

type projectStatusCount struct {
	Key   string
	Count int
}

// Description supplies the tooltip and accessible text for a status count.
func (s projectStatusCount) Description() string {
	instances, need, are := "instances", "need", "are"
	if s.Count == 1 {
		instances, need, are = "instance", "needs", "is"
	}
	switch s.Key {
	case "attention":
		return fmt.Sprintf("%d %s %s attention", s.Count, instances, need)
	case "input":
		return fmt.Sprintf("%d %s %s input", s.Count, instances, need)
	case "waiting":
		return fmt.Sprintf("%d %s %s waiting", s.Count, instances, are)
	default:
		return fmt.Sprintf("%d %s %s working", s.Count, instances, are)
	}
}

// projectActivity keeps projects in alphabetical order within each activity
// group. The first nonzero count picks the group; all counts stay on the row.
// Waiting is counted but has no group, so those projects stay with the rest.
func (a app) projectActivity(cards []instance) ([]projectActivityGroup, []instance) {
	projects, other := a.projectGroups(cards, "")
	const rest = workingGroup + 1
	var activity [rest + 1]projectActivityGroup
	for i, group := range instanceGroupOrder[:rest] {
		activity[i] = projectActivityGroup{Key: group.Key, Title: group.Title}
	}
	for _, p := range projects {
		var counts [waitingGroup + 1]int
		for _, card := range p.Items {
			if i := instanceGroupIndex(card); i < len(counts) {
				counts[i]++
			}
		}
		row := projectRow{Project: p.Project}
		at := rest
		for i, count := range counts {
			if count > 0 {
				if i < rest {
					at = min(at, i)
				}
				row.Counts = append(row.Counts, projectStatusCount{Key: instanceGroupOrder[i].Key, Count: count})
			}
		}
		activity[at].Rows = append(activity[at].Rows, row)
	}
	return slices.DeleteFunc(activity[:], func(group projectActivityGroup) bool { return len(group.Rows) == 0 }), other
}

// projectOwnsWorktree also matches projects with a separate gitdir, where
// the common directory isn't under the project path.
func projectOwnsWorktree(projectDir, commonDir string) bool {
	if under(projectDir, commonDir) {
		return true
	}
	info, ok := repoAt(projectDir)
	return ok && !info.Linked && info.GitDir == commonDir
}

func projectContainsDir(projectDir, dir string) bool {
	if under(projectDir, dir) {
		return true
	}
	main, ok := linkedMainGitDir(dir)
	return ok && projectOwnsWorktree(projectDir, main)
}

// projectGroups sorts cards under the project that holds their working
// directory, first match wins exactly as before. Anything outside every
// project lands in other — unless it's a linked worktree, which counts as
// its repository's project wherever the worktree directory lives; when
// projects nest, the deepest one holding the repository wins.
//
// Done instances stay out of these lists; the Done group in the Instances
// view keeps them.
func (a app) projectGroups(cards []instance, selected string) (groups []projectGroup, other []instance) {
	projects := a.projects.list()
	groups = make([]projectGroup, len(projects))
	for i, p := range projects {
		groups[i] = projectGroup{Project: p, Selected: p.ID == selected}
	}
	for _, card := range cards {
		if card.LinkState == coord.LinkExited {
			continue
		}
		dir := filepath.Clean(card.CWD)
		at := slices.IndexFunc(groups, func(g projectGroup) bool { return under(g.Project.Path, dir) })
		if at < 0 {
			if main, ok := linkedMainGitDir(dir); ok {
				for i, g := range groups {
					if !projectOwnsWorktree(g.Project.Path, main) {
						continue
					}
					if at < 0 || len(g.Project.Path) > len(groups[at].Project.Path) {
						at = i
					}
				}
			}
		}
		if at < 0 {
			other = append(other, card)
			continue
		}
		groups[at].Items = append(groups[at].Items, card)
	}
	return groups, other
}

// projectCards narrows cards to one project and stamps each with its id, so
// the cards' links keep the project's sidebar. A linked worktree of the
// project's repository belongs here wherever it lives on disk.
func projectCards(cards []instance, p project) []instance {
	var scoped []instance
	for _, card := range cards {
		if !projectContainsDir(p.Path, filepath.Clean(card.CWD)) {
			continue
		}
		card.Project = p.ID
		scoped = append(scoped, card)
	}
	return scoped
}

// projectScope returns the project's id while the conversation's instance
// lives in it, so a redirected action (new, resume, fork) keeps the project's
// sidebar instead of dropping to the full Instances view.
func (a app) projectScope(ctx context.Context, c *client.CoordinatedClient, id, project string) string {
	p, ok := a.projects.get(project)
	if !ok {
		return ""
	}
	items, err := c.ListInstances(ctx)
	if err != nil {
		return ""
	}
	i := slices.IndexFunc(items, func(i coord.Instance) bool { return i.ID == id })
	if i < 0 || len(projectCards([]instance{{Instance: items[i]}}, p)) == 0 {
		return ""
	}
	return p.ID
}

// startPanelView carries a project's worktree data into the start panel.
type startPanelView struct {
	Worktrees []worktree
	Branches  []string // local branches that aren't checked out
	// HasMain says the project directory itself is a working checkout worth
	// offering as the first choice; a bare container has none.
	HasMain bool
	// Git marks a repository this panel can create worktrees in.
	Git     bool
	Suggest string // default parent directory for a new worktree
	// Selected is the directory the select starts on: the open
	// conversation's worktree, or the main checkout.
	Selected string
}

// selectFor starts the select on the worktree holding cwd, the deepest one
// when worktrees nest inside the main checkout. A cwd outside every option
// keeps the default.
func (s *startPanelView) selectFor(main, cwd string) {
	if s == nil || cwd == "" {
		return
	}
	cwd = filepath.Clean(cwd)
	best := ""
	if s.HasMain && under(main, cwd) {
		best = main
	}
	for _, wt := range s.Worktrees {
		if under(wt.Path, cwd) && len(wt.Path) > len(best) {
			best = wt.Path
		}
	}
	if best != "" {
		s.Selected = best
	}
}

// startPanel describes the worktree side of a project's start panel. nil
// keeps the panel in its plain single-directory form: the project isn't a
// git repository. A project rooted at a linked worktree still gets the
// panel's create action, just no worktree list of its own.
func (a app) startPanel(ctx context.Context, p project) *startPanelView {
	info, ok := repoAt(p.Path)
	if !ok {
		return nil
	}
	var wts []worktree
	if !info.Linked {
		wts = worktreesOf(info.GitDir)
	}
	branches, err := availableBranches(ctx, info.workDir(p.Path))
	if err != nil {
		log.Printf("load branches for %q: %v", p.Path, err)
	}
	v := &startPanelView{Worktrees: wts, Branches: branches, HasMain: !info.Bare, Git: true, Suggest: suggestWorktreeDir(p, wts, info)}
	if v.HasMain {
		v.Selected = p.Path
	}
	return v
}

// sidebar renders the switchable part of the sidebar for htmx swaps: the
// view selector, the instance or project list, and its panel. HX-Push-Url
// has htmx push the view's address, so a refresh reopens the view and Back
// returns to the one before.
func (a app) sidebar(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := pageView{ID: q.Get("active"), MachineMenu: q.Get("menu") != ""}
	picked := pickedMachines(w, r)
	switch {
	case q.Get("view") == "projects":
		v.Projects = &projectsView{}
		w.Header().Set("HX-Push-Url", "/projects")
	case q.Get("project") != "":
		p, ok := a.projects.get(q.Get("project"))
		if !ok {
			// The project is gone; show the top of the Projects area.
			v.Projects = &projectsView{}
			w.Header().Set("HX-Push-Url", "/projects")
			break
		}
		v.Project = &p
		v.Start = a.startPanel(r.Context(), p)
		w.Header().Set("HX-Push-Url", "/projects/"+p.ID)
	default:
		w.Header().Set("HX-Push-Url", "/")
	}
	// A filter change reloads the view in place, so the address stays,
	// unless the view it asked for is gone.
	if q.Has("filter") && (v.Project != nil || q.Get("project") == "") {
		w.Header().Del("HX-Push-Url")
	}
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, v.ID)
		if err != nil {
			return err
		}
		if v.Project != nil {
			cards = projectCards(cards, *v.Project)
		}
		v.Nodes, v.NodesError = startNodes(ctx, c)
		v.Machines = newMachineView(v.Nodes, picked, cards)
		shown := v.Machines.filter(cards)
		v.Registry = registryOf(shown, v.ID)
		v.Registry.keepCurrent(cards)
		switch {
		case v.Project != nil:
			v.Start.selectFor(v.Project.Path, v.Registry.Current.CWD)
		case v.Projects != nil:
			v.Projects.Groups, v.Projects.Other = a.projectActivity(shown)
			v.Machines.projectMachines(v.Projects.Groups, shown, a)
		default:
			v.Registry.NeedsYou = a.needsYou(v.Registry, v.Machines)
		}
		return nil
	})
	if err != nil {
		v.Registry.Error = err.Error()
		if v.Projects != nil {
			v.Projects.Error = err.Error()
		}
	}
	render(w, "sidebar-body", v)
}

// projectsPage is the top of the Projects area: every project as a row.
func (a app) projectsPage(w http.ResponseWriter, r *http.Request) {
	if filterLink(w, r) {
		return
	}
	v := pageView{Projects: &projectsView{}}
	picked := pickedMachines(w, r)
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		v.Nodes, v.NodesError = startNodes(ctx, c)
		v.Machines = newMachineView(v.Nodes, picked, cards)
		shown := v.Machines.filter(cards)
		v.Projects.Groups, v.Projects.Other = a.projectActivity(shown)
		v.Machines.projectMachines(v.Projects.Groups, shown, a)
		return nil
	})
	if err != nil {
		v.Projects.Error = err.Error()
	}
	render(w, "page", v)
}

// projectsList is the top-level Projects sidebar fragment.
func (a app) projectsList(w http.ResponseWriter, r *http.Request) {
	var v projectsView
	picked := pickedMachines(w, r)
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		nodes, err := startNodes(ctx, c)
		if err != nil && len(picked) > 0 {
			return errKeepList
		}
		m := newMachineView(nodes, picked, cards)
		shown := m.filter(cards)
		v.Groups, v.Other = a.projectActivity(shown)
		m.projectMachines(v.Groups, shown, a)
		return nil
	})
	if keepList(w, err) {
		return
	}
	if err != nil {
		v.Error = err.Error()
	}
	render(w, "projects", v)
}

// showProject scopes the sidebar to one project. It works with no instances
// running at all.
func (a app) showProject(w http.ResponseWriter, r *http.Request) {
	if filterLink(w, r) {
		return
	}
	p, ok := a.projects.get(r.PathValue("id"))
	if !ok {
		http.Redirect(w, r, "/projects", http.StatusFound)
		return
	}
	v := pageView{Projects: &projectsView{}, Project: &p, Start: a.startPanel(r.Context(), p)}
	picked := pickedMachines(w, r)
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		cards = projectCards(cards, p)
		v.Nodes, v.NodesError = startNodes(ctx, c)
		v.Machines = newMachineView(v.Nodes, picked, cards)
		v.Registry = registryOf(v.Machines.filter(cards), "")
		return nil
	})
	if err != nil {
		v.Registry.Error = err.Error()
	}
	render(w, "page", v)
}

// projectList is one project's sidebar fragment: the same groups as the
// Instances view, scoped to the project.
func (a app) projectList(w http.ResponseWriter, r *http.Request) {
	p, ok := a.projects.get(r.PathValue("id"))
	if !ok {
		http.Error(w, "This project is gone. Reload the page.", http.StatusNotFound)
		return
	}
	var v registry
	active := r.URL.Query().Get("active")
	picked := pickedMachines(w, r)
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, active)
		if err != nil {
			return err
		}
		cards = projectCards(cards, p)
		nodes, err := startNodes(ctx, c)
		if err != nil && len(picked) > 0 {
			return errKeepList
		}
		v = registryOf(newMachineView(nodes, picked, cards).filter(cards), active)
		v.keepCurrent(cards)
		return nil
	})
	if keepList(w, err) {
		return
	}
	if err != nil {
		v.Error = err.Error()
	}
	render(w, "instances", v)
}

// addProject stores a named directory. The list refreshes itself, so an
// error is the only thing this replies with inline.
func (a app) addProject(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	if _, err := a.projects.add(r.PostForm.Get("name"), r.PostForm.Get("path")); err != nil {
		w.Header().Set("HX-Retarget", "#add-project-notice")
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Trigger", "instanceListRefresh")
	w.WriteHeader(http.StatusOK)
}

// removeProject forgets a project. Its instances keep running.
func (a app) removeProject(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	if !a.projects.remove(r.PathValue("id")) {
		w.Header().Set("HX-Retarget", "#start-notice")
		result(w, "", errors.New("This project is already gone. Reload the page."))
		return
	}
	w.Header().Set("HX-Redirect", "/projects")
	w.WriteHeader(http.StatusOK)
}

// createWorktree adds a worktree to the project's repository and starts an
// instance in it. The dialog only opens from "Start an instance", so
// creation always ends with a running instance.
func (a app) createWorktree(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	p, ok := a.projects.get(r.PathValue("id"))
	if !ok {
		result(w, "", errors.New("This project is already gone. Reload the page."))
		return
	}
	info, isRepo := repoAt(p.Path)
	if !isRepo {
		result(w, "", fmt.Errorf("%s isn't a git repository on the Tau host.", p.Path))
		return
	}
	dir := filepath.Clean(r.PostForm.Get("dir"))
	workDir := info.workDir(p.Path)
	branch := r.PostForm.Get("branch")
	name := branch
	if branch == "" {
		name = strings.TrimSpace(r.PostForm.Get("name"))
		if err := validWorktreeName(name); err != nil {
			result(w, "", err)
			return
		}
	} else {
		branches, err := availableBranches(r.Context(), workDir)
		if err != nil {
			result(w, "", err)
			return
		}
		if !slices.Contains(branches, branch) {
			result(w, "", fmt.Errorf("Branch %q is no longer available. Reload the page to see the available branches.", branch))
			return
		}
	}
	if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		result(w, "", errors.New("Enter an absolute directory on the Tau host."))
		return
	}
	target := filepath.Join(dir, name)
	if len(target) > maxProjectPath {
		result(w, "", errors.New("That directory path is too long."))
		return
	}
	if _, err := os.Lstat(target); err == nil {
		result(w, "", fmt.Errorf("%s already exists on the Tau host.", target))
		return
	}
	args := []string{"-C", workDir, "worktree", "add", "--", target}
	if branch != "" {
		args = append(args, branch)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		result(w, "", fmt.Errorf("Could not create the directory: %w", err))
		return
	}
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		message := strings.TrimSpace(string(out))
		if message == "" {
			message = err.Error()
		}
		result(w, "", fmt.Errorf("Could not create the worktree: %s", message))
		return
	}
	a.projects.setWorktreeDir(p.ID, dir)
	var inst *coord.Instance
	err := a.rpc(r, 22*time.Second, func(ctx context.Context, c *client.CoordinatedClient) (err error) {
		inst, err = c.StartInstance(ctx, target, startOptions(r)...)
		return err
	})
	if err != nil {
		result(w, "", err)
		return
	}
	// Creation always happens from a project's panel, so the new worktree's
	// conversation opens with that project's sidebar regardless of where the
	// worktree directory landed.
	w.Header().Set("HX-Redirect", "/worker/"+url.PathEscape(inst.ID)+"?project="+url.QueryEscape(p.ID))
	w.WriteHeader(http.StatusOK)
}
