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
	"os"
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
	Groups []projectGroup
	Other  []instance
}

// projectGroups sorts cards under the project that holds their working
// directory. Anything outside every project lands in other.
//
// Done instances stay out of both lists: the rows count running
// instances, and the Done group in the Instances view keeps them.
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
			other = append(other, card)
			continue
		}
		groups[at].Items = append(groups[at].Items, card)
	}
	return groups, other
}

// projectCards narrows cards to one project and stamps each with its id, so
// the cards' links keep the project's sidebar.
func projectCards(cards []instance, p project) []instance {
	var scoped []instance
	for _, card := range cards {
		if under(p.Path, filepath.Clean(card.CWD)) {
			card.Project = p.ID
			scoped = append(scoped, card)
		}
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

// sidebar renders the switchable part of the sidebar for htmx swaps: the
// view selector, the instance or project list, and its panel. The location
// header lets the page move the address bar, so a refresh reopens the view.
func (a app) sidebar(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := pageView{ID: q.Get("active")}
	switch {
	case q.Get("view") == "projects":
		v.Projects = &projectsView{}
		w.Header().Set("X-Tau-Location", "/projects")
	case q.Get("project") != "":
		p, ok := a.projects.get(q.Get("project"))
		if !ok {
			// The project is gone; show the top of the Projects area.
			v.Projects = &projectsView{}
			w.Header().Set("X-Tau-Location", "/projects")
			break
		}
		v.Project = &p
		w.Header().Set("X-Tau-Location", "/projects/"+p.ID)
	default:
		w.Header().Set("X-Tau-Location", "/")
	}
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, v.ID)
		if err != nil {
			return err
		}
		if v.Project != nil {
			cards = projectCards(cards, *v.Project)
		}
		v.Registry = registryOf(cards, v.ID)
		if v.Projects != nil && v.Project == nil {
			v.Projects.Groups, v.Projects.Other = a.projectGroups(cards, "")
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
	v := pageView{Projects: &projectsView{}}
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		v.Projects.Groups, v.Projects.Other = a.projectGroups(cards, "")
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
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		v.Groups, v.Other = a.projectGroups(cards, "")
		return nil
	})
	if err != nil {
		v.Error = err.Error()
	}
	render(w, "projects", v)
}

// showProject scopes the sidebar to one project. It works with no instances
// running at all.
func (a app) showProject(w http.ResponseWriter, r *http.Request) {
	p, ok := a.projects.get(r.PathValue("id"))
	if !ok {
		http.Redirect(w, r, "/projects", http.StatusFound)
		return
	}
	v := pageView{Projects: &projectsView{}, Project: &p}
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		v.Registry = registryOf(projectCards(cards, p), "")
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
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, r.URL.Query().Get("active"))
		if err != nil {
			return err
		}
		v = registryOf(projectCards(cards, p), r.URL.Query().Get("active"))
		return nil
	})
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
	w.Header().Set("HX-Trigger-After-Settle", "instanceListRefresh")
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
