package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// worktree is one linked worktree of a project's repository, as recorded in
// the repository's .git/worktrees directory.
type worktree struct {
	Name   string // the worktree's entry name in .git/worktrees
	Branch string // the branch checked out in it, short form; empty when detached
	Path   string // the worktree's directory on the Tau host
}

// Label names the worktree for people: its branch, falling back to the
// worktree name.
func (wt worktree) Label() string {
	return cmp.Or(wt.Branch, wt.Name)
}

// gitFile parses a worktree's .git file: "gitdir: <path>", absolute or
// relative to the directory holding the file.
func gitFile(dir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(data))
	gitdir, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok || gitdir == "" {
		return "", false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	return filepath.Clean(gitdir), true
}

// linkedMainGitDir reports the repository that owns the linked worktree
// containing path: main is its main gitdir ("…/.git" or "…/.bare"). ok is
// false when path isn't inside a linked worktree, including when the nearest
// repository is a plain checkout.
func linkedMainGitDir(path string) (main string, ok bool) {
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		fi, err := os.Stat(filepath.Join(dir, ".git"))
		if err != nil {
			if parent := filepath.Dir(dir); parent != dir {
				continue
			}
			return "", false
		}
		if fi.IsDir() {
			// The nearest repository is a checkout, not a worktree.
			return "", false
		}
		gitdir, ok := gitFile(dir)
		if !ok || !linkedGitDir(gitdir) {
			return "", false
		}
		return filepath.Clean(gitdir[:strings.LastIndex(gitdir, "/worktrees/")]), true
	}
}

// repoInfo describes the repository behind a project directory.
type repoInfo struct {
	GitDir string // the repository's main gitdir
	Bare   bool   // a bare repository: worktrees live beside it, nothing is checked out here
	Linked bool   // dir is itself a linked worktree of another checkout
}

// workDir is where git can discover this repository. It doesn't look inside .bare.
func (info repoInfo) workDir(projectDir string) string {
	if info.Bare {
		return info.GitDir
	}
	return projectDir
}

// repoAt reports the git repository a project directory stands for. ok is
// false only for plain directories and .git files git couldn't have written;
// every real repository — checkout, bare repo, container, linked worktree,
// submodule checkout — gets a panel, so creating a worktree is always
// possible.
func repoAt(dir string) (info repoInfo, ok bool) {
	fi, err := os.Stat(filepath.Join(dir, ".git"))
	if err == nil {
		if fi.IsDir() {
			return repoInfo{GitDir: filepath.Join(dir, ".git")}, true
		}
		gitdir, ok := gitFile(dir)
		if !ok {
			return repoInfo{}, false
		}
		if linkedGitDir(gitdir) {
			// The project root is itself a linked worktree. Its panel stays
			// plain, but creating worktrees of the same repository from here
			// works through git's own discovery.
			return repoInfo{GitDir: gitdir, Linked: true}, true
		}
		// Any other .git file names the repo's main gitdir directly: a
		// submodule checkout, or the container trick where the root points
		// straight at a bare .bare.
		return repoInfo{GitDir: gitdir, Bare: bareRepo(gitdir)}, true
	}
	if bareRepo(filepath.Join(dir, ".bare")) {
		return repoInfo{GitDir: filepath.Join(dir, ".bare"), Bare: true}, true
	}
	if bareRepo(dir) {
		// The project is the bare repository itself.
		return repoInfo{GitDir: dir, Bare: true}, true
	}
	return repoInfo{}, false
}

// linkedGitDir reports whether gitdir looks like a linked worktree's gitdir:
// "<main>/.git/worktrees/<name>" or "<main>/.bare/worktrees/<name>".
func linkedGitDir(gitdir string) bool {
	at := strings.LastIndex(gitdir, "/worktrees/")
	if at < 0 {
		return false
	}
	name := gitdir[at+len("/worktrees/"):]
	if name == "" || strings.Contains(name, "/") {
		return false
	}
	main := gitdir[:at]
	return strings.HasSuffix(main, "/.git") || strings.HasSuffix(main, "/.bare")
}

// bareRepo reports whether gitdir is a bare repository. git trusts core.bare
// in the config for exactly this question, so the check reads that, plus
// HEAD as proof of a git directory at all.
func bareRepo(gitdir string) bool {
	if head, err := os.ReadFile(filepath.Join(gitdir, "HEAD")); err != nil || len(head) == 0 {
		return false
	}
	data, err := os.ReadFile(filepath.Join(gitdir, "config"))
	if err != nil {
		return false
	}
	inCore := false
	for _, line := range strings.Split(string(data), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, ";") {
			continue
		}
		if strings.HasPrefix(s, "[") {
			inCore = strings.HasPrefix(strings.ToLower(s), "[core]")
			continue
		}
		if !inCore {
			continue
		}
		if key, value, ok := strings.Cut(s, "="); ok && strings.EqualFold(strings.TrimSpace(key), "bare") {
			return strings.EqualFold(strings.TrimSpace(value), "true")
		}
	}
	return false
}

// worktreesOf lists the linked worktrees recorded in a main gitdir, ordered
// by path. Entries whose worktree has vanished from disk are skipped; git
// would call them prunable.
func worktreesOf(gitDir string) []worktree {
	entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	if err != nil {
		return nil
	}
	var out []worktree
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		base := filepath.Join(gitDir, "worktrees", entry.Name())
		data, err := os.ReadFile(filepath.Join(base, "gitdir"))
		if err != nil {
			continue
		}
		wtPath := filepath.Dir(strings.TrimSpace(string(data)))
		if fi, err := os.Stat(wtPath); err != nil || !fi.IsDir() {
			continue
		}
		wt := worktree{Name: entry.Name(), Path: wtPath}
		if head, err := os.ReadFile(filepath.Join(base, "HEAD")); err == nil {
			if ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: "); ok {
				wt.Branch = strings.TrimPrefix(ref, "refs/heads/")
			}
		}
		out = append(out, wt)
	}
	slices.SortFunc(out, func(a, b worktree) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// availableBranches lists local branches that aren't checked out, including
// branches in a bare repo where HEAD doesn't represent a checkout.
func availableBranches(ctx context.Context, dir string) ([]string, error) {
	worktrees, err := exec.CommandContext(ctx, "git", "-C", dir, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("list git worktrees: %w", err)
	}
	checkedOut := map[string]bool{}
	for field := range strings.SplitSeq(string(worktrees), "\x00") {
		if ref, ok := strings.CutPrefix(field, "branch refs/heads/"); ok {
			checkedOut[ref] = true
		}
	}
	refs, err := exec.CommandContext(ctx, "git", "-C", dir, "for-each-ref", "--sort=refname", "--format=%(refname:lstrip=2)", "refs/heads/").Output()
	if err != nil {
		return nil, fmt.Errorf("list local git branches: %w", err)
	}
	var branches []string
	for name := range strings.SplitSeq(string(refs), "\n") {
		if name != "" && !checkedOut[name] {
			branches = append(branches, name)
		}
	}
	return branches, nil
}

// suggestWorktreeDir picks the default parent directory for a new worktree:
// the project's stored choice, wherever its existing worktrees live, the
// layout's own convention, or a sibling of the project under the user's home.
func suggestWorktreeDir(p project, wts []worktree, info repoInfo) string {
	if p.WorktreeDir != "" {
		return p.WorktreeDir
	}
	if info.Bare {
		// Worktrees live beside the bare repository: inside the container for
		// the .bare convention, beside it when the project is the repo itself.
		return filepath.Dir(info.GitDir)
	}
	var only string
	single := true
	for _, wt := range wts {
		dir := filepath.Dir(wt.Path)
		if only == "" {
			only = dir
		} else if dir != only {
			single = false
			break
		}
	}
	if single && only != "" {
		return only
	}
	if fi, err := os.Stat(p.Path + ".branches"); err == nil && fi.IsDir() {
		return p.Path + ".branches"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "worktrees", p.Name)
	}
	return p.Path
}

// validWorktreeName checks the name git will use for both the branch and the
// directory. It mirrors the ref rules that matter here; git stays the final
// authority and its own error surfaces verbatim.
func validWorktreeName(name string) error {
	switch {
	case name == "":
		return errors.New("Give the worktree a name.")
	case len(name) > 64:
		return errors.New("Use a shorter worktree name.")
	case name == "@":
		return errors.New("@ can't be a worktree name.")
	}
	if strings.ContainsAny(name, " \t\n~^:?*[\\\x00") {
		return errors.New("A worktree name can't contain spaces or any of ~ ^ : ? * [ \\.")
	}
	if strings.HasPrefix(name, "-") {
		return errors.New("A worktree name can't start with a dash.")
	}
	if strings.Contains(name, "..") {
		return errors.New("A worktree name can't contain \"..\".")
	}
	if strings.HasSuffix(name, ".lock") {
		return errors.New("A worktree name can't end with .lock.")
	}
	for _, part := range strings.Split(name, "/") {
		switch {
		case part == "":
			return errors.New("A worktree name can't start or end with a slash, or repeat one.")
		case strings.HasPrefix(part, "."), strings.HasSuffix(part, "."):
			return errors.New("A worktree name can't have a component starting or ending with a dot.")
		}
	}
	return nil
}
