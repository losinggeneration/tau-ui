package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/sdk"
)

type app struct {
	socket      string
	inbox       *inboxOrder
	restarts    *restartWatch
	hub         *eventHub
	projectRoot string
	projects    *projectStore
	// suggestions is nil when TAU_UI_SUGGEST_PROMPTS turns them off.
	suggestions *suggestCache
}

var errDial = errors.New("Can't reach Tau. Check that the daemon is running.")

// ponytail: use short-lived RPC connections for polling; keep a live event
// subscription if polling snapshots becomes too expensive or too lossy.
func (a app) rpc(r *http.Request, timeout time.Duration, fn func(context.Context, *client.CoordinatedClient) error) error {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	dial, stopDial := context.WithTimeout(ctx, 2*time.Second)
	c, err := client.NewCoordinatedClient(dial, a.socket)
	stopDial()
	if err != nil {
		return errDial
	}
	defer func() {
		if err := c.Close(); err != nil {
			log.Printf("close Tau connection: %v", err)
		}
	}()
	return fn(ctx, c)
}

type instance struct {
	coord.Instance
	Label, Badge, WaitKey      string
	Active, Restart, Dismissed bool
	// Project is the project id a scoped list stamps on its cards, so a
	// card's link opens the conversation with the same project sidebar.
	Project string
}

// DisplayName is the instance name, then the session name, then the project
// directory.
func (i instance) DisplayName() string {
	return cmp.Or(i.Name, i.SessionName, projectName(i.CWD))
}

// Running reports whether a stop or restart could interrupt a run. An unknown state
// counts because nothing says the worker is idle.
func (i instance) Running() bool {
	return i.Badge == "unknown" || i.Instance.Active()
}

// Updatable reports whether the card can offer a restart onto the current build.
func (i instance) Updatable() bool {
	return i.Outdated && i.Restart && i.SessionID != "" && i.Badge != "offline"
}

var stateBadges = map[string]string{
	coord.StateAwaitingUser: "ready",
	coord.StateWorking:      "busy",
	coord.StateNeedsInput:   "waiting",
	coord.StateUsageLimited: "limited",
	coord.StateRetrying:     "retrying",
	coord.StatePaused:       "paused",
	coord.StateError:        "error",
}

func summary(i coord.Instance) instance {
	out := instance{Instance: i, Label: i.StatusText(), Badge: stateBadges[i.State]}
	switch {
	case i.LinkState == coord.LinkExited:
		out.Label, out.Badge = "exited", "offline"
	case i.LinkState != "" && i.LinkState != coord.LinkConnected:
		out.Label, out.Badge = "disconnected", "offline"
	case i.PendingInputs > 0:
		out.Badge = "waiting"
	case out.Badge == "":
		out.Label, out.Badge = "unknown", "unknown"
		if i.State != "" {
			out.Label += ": " + i.State
		}
	}
	out.WaitKey = waitKey(out)
	return out
}

type instanceGroup struct {
	Key, Title        string
	Collapsible, Open bool
	Items             []instance
}

type registry struct {
	Error   string
	Groups  []instanceGroup
	Current instance
	// Live marks a poll, which also updates the open conversation's heading.
	Live bool
	// NeedsYou leads the Instances view.
	NeedsYou []needsYou
}

// NoneRunning reports whether only exited workers, or none at all, are listed.
func (v registry) NoneRunning() bool {
	return !slices.ContainsFunc(v.Groups, func(g instanceGroup) bool { return g.Key != "done" })
}

const (
	attentionGroup = iota
	inputGroup
	workingGroup
	waitingGroup
	disconnectedGroup
	doneGroup
)

var instanceGroupOrder = [...]instanceGroup{
	attentionGroup:    {Key: "attention", Title: "Needs attention"},
	inputGroup:        {Key: "input", Title: "Needs input"},
	workingGroup:      {Key: "working", Title: "Working", Collapsible: true, Open: true},
	waitingGroup:      {Key: "waiting", Title: "Waiting", Collapsible: true, Open: true},
	disconnectedGroup: {Key: "disconnected", Title: "Disconnected"},
	doneGroup:         {Key: "done", Title: "Done", Collapsible: true},
}

// instanceGroupIndex is shared by the instance lists and project activity counts.
func instanceGroupIndex(i instance) int {
	switch {
	case i.LinkState == coord.LinkExited:
		return doneGroup
	case i.Badge == "offline":
		return disconnectedGroup
	case i.Badge == "error", i.Badge == "unknown", i.Badge == "limited" && !i.Dismissed:
		return attentionGroup
	case i.Dismissed, i.Badge == "limited", i.Badge == "paused":
		return waitingGroup
	case i.Badge == "busy", i.Badge == "retrying":
		return workingGroup
	default:
		return inputGroup
	}
}

// groupInstances returns the sidebar groups in display order, without empty ones.
func groupInstances(items []instance) []instanceGroup {
	groups := instanceGroupOrder
	for _, i := range items {
		at := instanceGroupIndex(i)
		groups[at].Items = append(groups[at].Items, i)
	}
	return slices.DeleteFunc(groups[:], func(g instanceGroup) bool { return len(g.Items) == 0 })
}

// loadCards fetches every instance and turns it into a sidebar card, most
// recently active first.
func (a app) loadCards(ctx context.Context, c *client.CoordinatedClient, active string) ([]instance, error) {
	items, err := c.ListInstances(ctx)
	if err != nil {
		return nil, err
	}
	sortTimes := a.inbox.sortTimes(c.Generation(), items)
	slices.SortFunc(items, func(a, b coord.Instance) int {
		return cmp.Or(sortTimes[b.ID].Compare(sortTimes[a.ID]), strings.Compare(a.ID, b.ID))
	})
	dismissed := a.inbox.dismissals(items)
	cards := make([]instance, 0, len(items))
	for _, item := range items {
		i := summary(item)
		// Tau says which instances it could bring back after a stop.
		i.Active, i.Restart, i.Dismissed = i.ID == active, c.CheckResume(item) == nil, dismissed[i.ID]
		cards = append(cards, i)
	}
	return cards, nil
}

// registryOf turns cards into the sidebar registry: state groups plus the
// open conversation's card.
func registryOf(cards []instance, active string) registry {
	v := registry{Groups: groupInstances(cards)}
	v.keepCurrent(cards)
	return v
}

// keepCurrent takes the open conversation's card from cards, so the heading
// keeps it when the machine filter hides it from the list.
func (v *registry) keepCurrent(cards []instance) {
	if at := slices.IndexFunc(cards, func(i instance) bool { return i.Active }); at >= 0 {
		v.Current = cards[at]
	}
}

func (a app) instances(w http.ResponseWriter, r *http.Request) {
	active := r.URL.Query().Get("active")
	picked := pickedMachines(w, r)
	var v registry
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, active)
		if err != nil {
			return err
		}
		nodes, err := startNodes(ctx, c)
		if err != nil && len(picked) > 0 {
			return errKeepList
		}
		m := newMachineView(nodes, picked, cards)
		v = registryOf(m.filter(cards), active)
		v.keepCurrent(cards)
		v.NeedsYou = a.needsYou(v, m)
		return nil
	})
	if keepList(w, err) {
		return
	}
	if err != nil {
		v.Error = err.Error()
	}
	v.Live = true
	render(w, "instances", v)
}

type pageView struct {
	Registry         registry
	ID, Session, CWD string
	Feed             feedView
	Before           string
	// Projects marks the Projects sidebar; Project is set when that sidebar
	// is scoped to one project, including on its conversations.
	Projects *projectsView
	Project  *project
	// Start is the project's start-panel worktree data; nil keeps the panel
	// in its plain single-directory form.
	Start *startPanelView
	// Nodes is where the start panel can start an instance; nil offers only
	// this machine.
	Nodes []coord.Node
	// NodesError says why the start panel couldn't list the nodes.
	NodesError error
	// Suggest lets an idle, empty message box ask for a next-prompt guess.
	Suggest bool
	// Machines is the sidebar's machine filter, nil with one machine.
	// MachineMenu keeps its menu open after a pick.
	Machines    *machineView
	MachineMenu bool
	// MachinesPage shows MachineRows in the main pane.
	MachinesPage bool
	MachineRows  []machineRow
}

// DisplayName names the open conversation.
func (v pageView) DisplayName() string {
	return cmp.Or(v.Registry.Current.Name, v.Registry.Current.SessionName, projectName(v.CWD))
}

func (a app) page(w http.ResponseWriter, r *http.Request) {
	if filterLink(w, r) {
		return
	}
	v := pageView{ID: r.PathValue("id"), Suggest: a.suggestions != nil}
	picked := pickedMachines(w, r)
	if pid := r.URL.Query().Get("project"); pid != "" {
		if p, ok := a.projects.get(pid); ok {
			v.Project = &p
			v.Start = a.startPanel(r.Context(), p)
		}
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
		v.Registry = registryOf(v.Machines.filter(cards), v.ID)
		v.Registry.keepCurrent(cards)
		if v.Project == nil {
			v.Registry.NeedsYou = a.needsYou(v.Registry, v.Machines)
		}
		if v.ID == "" {
			return nil
		}
		v.CWD, v.Session = v.Registry.Current.CWD, v.Registry.Current.SessionID
		f, err := snapshot(ctx, c, v.ID, "", "")
		if err != nil {
			v.Feed.Error = err.Error()
			return nil
		}
		v.Feed, v.Session, v.CWD, v.Before = f, f.Session, f.Instance.CWD, f.Before
		return nil
	})
	if err != nil {
		v.Registry.Error, v.Feed.Error = err.Error(), err.Error()
	}
	v.Feed.ID, v.Feed.Session = v.ID, v.Session
	if v.Project != nil {
		v.Start.selectFor(v.Project.Path, v.CWD)
	}
	render(w, "page", v)
}

type dialog struct {
	ID, Method, Title, Message, Placeholder string
	Options                                 []string
}

type queueView struct {
	Steering       int                `json:"steering"`
	FollowUp       int                `json:"follow_up"`
	SteeringPaused bool               `json:"steering_paused"`
	FollowUpPaused bool               `json:"follow_up_paused"`
	CanRemove      bool               `json:"can_remove"`
	CanSendNow     bool               `json:"can_send_now"`
	Items          []sdk.QueuedPrompt `json:"items"`
}

func (q queueView) Total() int { return q.Steering + q.FollowUp }

func (q queueView) Paused() bool { return q.SteeringPaused || q.FollowUpPaused }

// EditableCount decides whether the panel offers Edit all.
func (q queueView) EditableCount() int {
	n := 0
	for _, item := range q.Items {
		if item.Editable {
			n++
		}
	}
	return n
}

type feedView struct {
	ID, Session, Before, Error string
	Instance                   instance
	// Messages are the rows Tau has saved. When Append is set the page
	// already shows the window up to the entry it sent as its cursor, so
	// Messages holds only the rows after it, and Updated the rows before it
	// that a later result or live progress has changed.
	Messages, Updated []message
	// Live is the tail Tau hasn't saved yet. It's replaced whole each time.
	Live []message
	// Cursor is the newest entry in the window. The page sends it back.
	Cursor        string
	Append, Empty bool
	Requests      []dialog
	Queue         queueView
	Busy, Changed bool
	UsageWait     *usageLimitWait
	// Header chip: model, thinking level, and context use.
	Model, Thinking string
	ContextPct      float64
	// Quota feeds the provider limit chips beside the model chip.
	Quota *providerQuota
	// Statuses are the plugins' status lines, ordered by key.
	Statuses []string
	// OOB swaps the header chip in from a feed poll.
	OOB bool
}

// terminalCodes matches the color (CSI) and link (OSC) escapes plugins put in
// text meant for a terminal.
var terminalCodes = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")

// plain is plugin text without terminal escapes.
func plain(s string) string { return strings.TrimSpace(terminalCodes.ReplaceAllString(s, "")) }

// ModelShort drops the provider for the header chip.
func (v feedView) ModelShort() string {
	_, name, ok := strings.Cut(v.Model, "/")
	if !ok {
		return v.Model
	}
	return name
}

// ContextLevel colors the context meter.
func (v feedView) ContextLevel() string {
	switch {
	case v.ContextPct > 80:
		return "high"
	case v.ContextPct > 60:
		return "mid"
	default:
		return "low"
	}
}

// snapshot reads the conversation. after is the cursor of the snapshot the
// page shows, or empty for the whole window.
func snapshot(ctx context.Context, c *client.CoordinatedClient, id, expected, after string) (feedView, error) {
	v := feedView{ID: id, Session: expected}
	s, err := c.SnapshotPreview(ctx, id)
	if err != nil {
		return v, err
	}
	v.Instance = summary(s.Instance)
	if expected != "" && expected != s.State.SessionID {
		v.Changed = true
		return v, nil
	}
	v.Session, v.Before = s.State.SessionID, s.History.Before
	v.Busy = s.State.IsStreaming
	if len(s.State.Model) > 0 {
		// Older workers may send the model as an object; the chip then uses stats.
		_ = json.Unmarshal(s.State.Model, &v.Model)
	}
	v.Thinking = s.State.ThinkingLevel
	for _, key := range slices.Sorted(maps.Keys(s.State.Statuses)) {
		if text := plain(s.State.Statuses[key]); text != "" {
			v.Statuses = append(v.Statuses, text)
		}
	}
	if st := s.State.Stats; st != nil {
		v.Model, v.Thinking, v.ContextPct = cmp.Or(st.Model, v.Model), cmp.Or(st.ThinkingLevel, v.Thinking), st.ContextUsedPct
		v.Quota = quotaForModel(v.Model, st, time.Now())
	}
	if len(s.State.Queue) > 0 {
		if err := json.Unmarshal(s.State.Queue, &v.Queue); err != nil {
			return v, fmt.Errorf("read Tau queue: %w", err)
		}
	}
	var live liveActivity
	if len(s.Live) != 0 {
		if err := json.Unmarshal(s.Live, &live); err != nil {
			return v, fmt.Errorf("read Tau live activity: %w", err)
		}
	}
	v.UsageWait = live.UsageLimitWait
	entries := s.History.Entries
	if after == "" {
		entries, v.Before = reachPrompt(entries, v.Before, func(before string) (*client.History, error) {
			return c.HistoryPreview(ctx, id, v.Session, before)
		})
	}
	v.split((contentSource{id, v.Session}).transcript(entries, live), entries, after)
	for _, raw := range s.UIRequests {
		var d dialog
		if err := json.Unmarshal(raw, &d); err != nil {
			return v, fmt.Errorf("read Tau input request: %w", err)
		}
		v.Requests = append(v.Requests, d)
	}
	return v, nil
}

// promptPagesMax bounds how far back a first load reads for the last prompt.
const promptPagesMax = 16

// reachPrompt puts older pages in front of entries until they include the
// last prompt, so a reopened conversation shows its whole latest turn rather
// than the last few tool calls. A page that fails to load ends the search and
// leaves the rest to Load older messages.
func reachPrompt(entries []client.HistoryEntry, before string, older func(string) (*client.History, error)) ([]client.HistoryEntry, string) {
	for range promptPagesMax {
		if before == "" || slices.ContainsFunc(entries, isPrompt) {
			break
		}
		page, err := older(before)
		if err != nil {
			break
		}
		entries, before = append(page.Entries, entries...), page.Before
	}
	return entries, before
}

func isPrompt(e client.HistoryEntry) bool {
	var msg struct{ Role string }
	return json.Unmarshal(e.Message, &msg) == nil && msg.Role == "user"
}

// split sorts the rows into saved and live, and with a cursor still in the
// window, keeps only the saved rows the page doesn't have as they are.
// Without one, as when Tau's window has moved past it, the page gets them all.
func (v *feedView) split(rows []message, entries []client.HistoryEntry, after string) {
	v.Empty = len(rows) == 0
	seen := -1
	if len(entries) != 0 {
		v.Cursor = entries[len(entries)-1].EntryID
		if after != "" {
			seen = slices.IndexFunc(entries, func(e client.HistoryEntry) bool { return e.EntryID == after })
		}
	}
	v.Append = seen >= 0
	for _, row := range rows {
		switch {
		case row.Live:
			v.Live = append(v.Live, row)
		case !v.Append || row.first > seen:
			v.Messages = append(v.Messages, row)
		case row.last > seen:
			row.OOB = true
			v.Updated = append(v.Updated, row)
		}
	}
}

func (a app) feed(w http.ResponseWriter, r *http.Request) {
	id, expected := r.PathValue("id"), r.URL.Query().Get("session")
	v := feedView{ID: id, Session: expected}
	var next, state string
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) (err error) {
		v, err = snapshot(ctx, c, id, expected, r.URL.Query().Get("after"))
		if err != nil {
			next, state = a.restarts.fate(ctx, c, id, expected)
			return err
		}
		a.restarts.view(id)
		return nil
	})
	if err != nil {
		if next != "" {
			w.Header().Set(replacementHeader, next)
		}
		if state != "" {
			w.Header().Set(instanceStateHeader, state)
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	v.OOB = true
	render(w, "feed", v)
}

const historyPagesPerLoad = 4

type historyView struct {
	ID, Session, Before, Error string
	Messages                   []message
}

func (a app) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := historyView{ID: r.PathValue("id"), Session: q.Get("session"), Before: q.Get("before")}
	if v.Before == "" || v.Session == "" {
		http.Error(w, "Missing history position", http.StatusBadRequest)
		return
	}
	var entries []client.HistoryEntry
	err := a.rpc(r, 5*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		for range historyPagesPerLoad {
			page, err := c.HistoryPreview(ctx, v.ID, v.Session, v.Before)
			if err != nil {
				return err
			}
			entries = append(page.Entries, entries...)
			v.Before = page.Before
			if v.Before == "" {
				break
			}
		}
		return nil
	})
	if err != nil {
		v.Error = err.Error()
	}
	v.Messages = (contentSource{v.ID, v.Session}).transcript(entries, liveActivity{})
	render(w, "history", v)
}

func form(w http.ResponseWriter, r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return false
	}
	return true
}

func parsePromptForm(w http.ResponseWriter, r *http.Request) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return fmt.Errorf("invalid prompt form: %w", err)
	}
	switch media {
	case "multipart/form-data":
		// Files beyond the memory threshold are spooled to disk.
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			return fmt.Errorf("Could not read the message and attachments: %w", err)
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			return fmt.Errorf("Could not read the message: %w", err)
		}
	default:
		return errors.New("Unsupported prompt format.")
	}
	return nil
}

type notice struct {
	Text  string
	Error bool
}

func result(w http.ResponseWriter, good string, err error) {
	if err != nil {
		explain(w, failure(err))
		return
	}
	render(w, "notice", notice{Text: good})
}

// explain answers a request Tau UI couldn't carry out with the reason. The
// page shows a 422 where the request's result would have gone. It shows no
// other error status, because a proxy can send those and has nothing to say.
func explain(w http.ResponseWriter, v notice) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnprocessableEntity)
	render(w, "notice", v)
}

func failure(err error) notice {
	if errors.Is(err, client.ErrOutcomeUnknown) {
		return notice{Text: "Tau may have received this. Check the conversation or instance list before trying again. Nothing was resent.", Error: true}
	}
	return notice{Text: err.Error(), Error: true}
}

func (a app) command(r *http.Request, name string, args any) error {
	return a.rpc(r, 20*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		_, err := workerCommand(ctx, c, r.PathValue("id"), name, args)
		return err
	})
}

// sessionSwitched explains a request for a session the instance no longer
// shows. Tau's session_changed refusal says the same.
const sessionSwitched = "This instance switched sessions. Open the active session first."

// workerCommand runs a worker command and passes on the reason Tau gives
// for refusing it, under the error code it gave.
func workerCommand(ctx context.Context, c *client.CoordinatedClient, id, name string, args any) (*client.Response, error) {
	reply, err := c.Command(ctx, id, client.Command{Type: name, Args: args})
	if err != nil || reply.OK {
		return reply, err
	}
	if reply.Error == nil {
		return nil, errors.New("Tau refused the request.")
	}
	message := cmp.Or(reply.Error.Message, "Tau refused the request.")
	if reply.Error.Code == "session_changed" {
		// Tau's text is worded for its own clients; this one says what to do here.
		message = sessionSwitched
	}
	return nil, tauError{reply.Error.Code, message}
}

// tauError keeps a worker's error code for callers that handle it specially.
type tauError struct{ Code, Message string }

func (e tauError) Error() string { return e.Message }

// hasTauCode reports whether err is a refusal from Tau with code, from a
// worker or from the coordinator.
func hasTauCode(err error, code string) bool {
	if e, ok := errors.AsType[tauError](err); ok {
		return e.Code == code
	}
	e, ok := errors.AsType[*coord.Error](err)
	return ok && e.Code == code
}

// outdated reports a command the worker is too old to know.
func outdated(err error) bool { return hasTauCode(err, "unknown_command") }

// errOutdated replaces an outdated worker's refusal, which only names the command.
var errOutdated = errors.New("This Tau worker doesn't support that yet. Update Tau and restart the instance.")

func (a app) prompt(w http.ResponseWriter, r *http.Request) {
	if err := parsePromptForm(w, r); err != nil {
		result(w, "", err)
		return
	}
	if r.MultipartForm != nil {
		defer func() {
			if err := r.MultipartForm.RemoveAll(); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("remove temporary attachments: %v", err)
			}
		}()
	}
	text, session, behavior := r.PostForm.Get("text"), r.PostForm.Get("session"), r.PostForm.Get("behavior")
	if session == "" {
		// Without it the message would go to whatever session the worker shows.
		result(w, "", errors.New("This page hasn't loaded the session yet. Wait for the conversation to load, then send again."))
		return
	}
	var files []*multipart.FileHeader
	if r.MultipartForm != nil {
		files = r.MultipartForm.File["attachment"]
	}
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		result(w, "", errors.New("Enter a message or attach a file."))
		return
	}
	err := a.rpc(r, 25*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		id := r.PathValue("id")
		ids, err := uploadAttachments(ctx, c, id, files)
		if err != nil {
			if errors.Is(err, client.ErrOutcomeUnknown) {
				return errors.New("Could not confirm the attachment upload. The prompt was not sent.")
			}
			return err
		}
		// expand_refs has the worker attach each @path from its own disk.
		args := map[string]any{"text": text, "expected_session_id": session, "streaming_behavior": behavior, "expand_refs": true}
		if len(ids) != 0 {
			args["attachment_ids"] = ids
		}
		_, err = workerCommand(ctx, c, id, "send_message", args)
		if errors.Is(err, coord.ErrFrameTooLarge) {
			return fmt.Errorf("This message is larger than Tau's %s message limit, so it wasn't sent. Attach the text as a file instead.", byteSize(coord.MaxFrameBytes))
		}
		return err
	})
	if err != nil {
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Trigger", "promptAccepted")
	w.WriteHeader(http.StatusOK)
}

// byteSize writes n in the largest binary unit that divides it.
func byteSize(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// queueKinds is in delivery order. Resuming steering first stops an idle
// session from running follow-ups ahead of it.
var queueKinds = []string{"steer", "follow_up"}

type queueEditRow struct {
	sdk.QueuedPrompt
	Note string
}

// queueEditor is the edit dialog. Resume names only the queues this dialog
// paused, so closing it can't release a pause someone else set.
type queueEditor struct {
	Worker, Session      string
	Resume               []string
	Rows                 []queueEditRow
	Partial, CannotPause bool
	Notice               notice
}

func (v queueEditor) CanSave() bool {
	return slices.ContainsFunc(v.Rows, func(row queueEditRow) bool { return row.Editable })
}

func queueState(ctx context.Context, c *client.CoordinatedClient, id, session string) (queueView, error) {
	var q queueView
	s, err := c.SnapshotPreview(ctx, id)
	if err != nil {
		return q, err
	}
	if s.State.SessionID != session {
		// The snapshot is of another session, so its queue isn't the one shown.
		return q, errors.New(sessionSwitched)
	}
	if len(s.State.Queue) > 0 {
		if err := json.Unmarshal(s.State.Queue, &q); err != nil {
			return q, fmt.Errorf("read Tau queue: %w", err)
		}
	}
	return q, nil
}

func resumeQueues(ctx context.Context, c *client.CoordinatedClient, id, session string, queues []string) error {
	for _, kind := range queueKinds {
		if !slices.Contains(queues, kind) {
			continue
		}
		args := map[string]string{"expected_session_id": session, "queue": kind}
		if _, err := workerCommand(ctx, c, id, "resume_queue", args); err != nil {
			return err
		}
	}
	return nil
}

// pauseQueue holds both queues and opens the editor on one message, or on
// every message when no id is given.
func (a app) pauseQueue(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	worker, session, only := r.PathValue("id"), r.PostForm.Get("session"), r.PostForm.Get("id")
	v := queueEditor{Worker: worker, Session: session}
	err := a.rpc(r, 20*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		q, err := queueState(ctx, c, worker, session)
		if err != nil {
			return err
		}
		for _, kind := range queueKinds {
			if kind == "steer" && q.SteeringPaused || kind == "follow_up" && q.FollowUpPaused {
				continue
			}
			args := map[string]string{"expected_session_id": session, "queue": kind}
			if _, err := workerCommand(ctx, c, worker, "pause_queue", args); hasTauCode(err, "unknown_command") {
				v.CannotPause = true
				break
			} else if err != nil {
				return errors.Join(err, resumeQueues(ctx, c, worker, session, v.Resume))
			}
			v.Resume = append(v.Resume, kind)
		}
		// Read again now that nothing can leave: the click may have raced delivery.
		if q, err = queueState(ctx, c, worker, session); err != nil {
			return errors.Join(err, resumeQueues(ctx, c, worker, session, v.Resume))
		}
		for _, item := range q.Items {
			if only != "" && item.ID != only {
				continue
			}
			row := queueEditRow{QueuedPrompt: item}
			if !item.Editable {
				row.Note = "This message can't be edited here."
			}
			v.Rows = append(v.Rows, row)
		}
		v.Partial = only == "" && q.Total() > len(q.Items)
		if !v.CanSave() {
			return errors.Join(errors.New("That message has left the queue or can't be edited here."), resumeQueues(ctx, c, worker, session, v.Resume))
		}
		return nil
	})
	if err != nil {
		w.Header().Set("HX-Retarget", "#notice")
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Trigger", "queueEditOpen")
	render(w, "queue-editor", v)
}

// resumeQueue resumes the named queues, or every paused queue when none is named.
func (a app) resumeQueue(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	worker, session := r.PathValue("id"), r.PostForm.Get("session")
	// The page sends its queues as one comma-separated value.
	queues := strings.FieldsFunc(strings.Join(r.PostForm["queue"], ","), func(c rune) bool { return c == ',' })
	err := a.rpc(r, 20*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		if len(queues) == 0 {
			q, err := queueState(ctx, c, worker, session)
			if err != nil {
				return err
			}
			if q.SteeringPaused {
				queues = append(queues, "steer")
			}
			if q.FollowUpPaused {
				queues = append(queues, "follow_up")
			}
		}
		return resumeQueues(ctx, c, worker, session, queues)
	})
	result(w, "Queue resumed.", err)
}

func (a app) removeQueuedMessage(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	args := map[string]string{"expected_session_id": r.PostForm.Get("session"), "id": r.PostForm.Get("id")}
	err := a.command(r, "remove_queued_message", args)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		err = errors.New("Could not confirm removal. Check the queue before trying again.")
	}
	result(w, "Queued message removed.", err)
}

// sendQueuedNow sends a queued message right away instead of at the next turn.
func (a app) sendQueuedNow(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	args := map[string]string{"expected_session_id": r.PostForm.Get("session"), "id": r.PostForm.Get("id")}
	err := a.command(r, "send_queued_now", args)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		err = errors.New("Could not confirm Tau got the message. Check the conversation before trying again.")
	}
	result(w, "Sent now.", err)
}

// editQueue saves the dialog and resumes what it paused. Tau replaces a
// message's ID on each edit, so after a partial failure the dialog keeps only
// the unsaved rows; a retry can't target an ID that's already gone.
func (a app) editQueue(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	worker, session, ids, texts := r.PathValue("id"), r.PostForm.Get("session"), r.PostForm["id"], r.PostForm["text"]
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	if session == "" || len(ids) == 0 || len(ids) != len(texts) || slices.ContainsFunc(ids, blank) || slices.ContainsFunc(texts, blank) {
		w.Header().Set("HX-Retarget", "#queue-edit-notice")
		result(w, "", errors.New("Choose a queued message and enter its new text."))
		return
	}
	lf := strings.NewReplacer("\r\n", "\n")
	v := queueEditor{Worker: worker, Session: session, Resume: r.PostForm["resume"]}
	for i, id := range ids {
		v.Rows = append(v.Rows, queueEditRow{QueuedPrompt: sdk.QueuedPrompt{ID: id, Text: lf.Replace(texts[i]), Editable: true}})
	}
	const staleNote = "This message changed or left the queue. Copy your text if you still need it."
	saved := 0
	err := a.rpc(r, 20*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		q, err := queueState(ctx, c, worker, session)
		if err != nil {
			return err
		}
		current := make(map[string]sdk.QueuedPrompt, len(q.Items))
		for _, item := range q.Items {
			current[item.ID] = item
		}
		stale := false
		for i := range v.Rows {
			row := &v.Rows[i]
			item, ok := current[row.ID]
			row.Kind = item.Kind
			if !ok || !item.Editable {
				row.Editable, row.Note, stale = false, staleNote, true
			}
		}
		if stale {
			return errors.New("A message left the queue or changed. Your edit was not sent.")
		}
		for len(v.Rows) > 0 {
			row := &v.Rows[0]
			if row.Text != lf.Replace(current[row.ID].Text) {
				args := map[string]string{"expected_session_id": session, "id": row.ID, "text": row.Text}
				if _, err := workerCommand(ctx, c, worker, "edit_queued_text", args); err != nil {
					if hasTauCode(err, "queue_changed") || errors.Is(err, client.ErrOutcomeUnknown) {
						row.Editable, row.Note = false, staleNote
					}
					return err
				}
				saved++
			}
			v.Rows = v.Rows[1:]
		}
		return resumeQueues(ctx, c, worker, session, v.Resume)
	})
	if err != nil && len(v.Rows) > 0 {
		v.Notice = failure(err)
		if saved > 0 {
			v.Notice.Text = fmt.Sprintf("Saved %d. %s", saved, v.Notice.Text)
		}
		render(w, "queue-editor", v)
		return
	}
	w.Header().Set("HX-Trigger", "queueEditSaved")
	if err != nil {
		log.Printf("resume queue after edit: %v", err)
		w.Header().Set("HX-Retarget", "#notice")
		render(w, "notice", notice{Text: "Your edits were saved, but Tau didn't confirm the queue resumed. Select Resume if it still shows as paused.", Error: true})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (a app) interrupt(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	session := r.PostForm.Get("session")
	if session == "" {
		result(w, "", errors.New("Choose a connected session first."))
		return
	}
	err := a.command(r, "interrupt", map[string]string{"expected_session_id": session})
	result(w, "Interrupt requested.", err)
}

func (a app) answer(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	f := r.PostForm
	args := map[string]any{"id": f.Get("request"), "method": f.Get("method")}
	switch f.Get("action") {
	case "approve", "reject":
		args["confirmed"] = f.Get("action") == "approve"
	case "cancel":
		args["cancelled"] = true
	default:
		args["value"] = f.Get("value")
	}
	result(w, "Response sent.", a.command(r, "ui_response", args))
}

const (
	maxProjectPath     = 4096
	maxProjectSymlinks = 5
	projectSearchLimit = 1000
	// Search the most recently changed top-level folders first.
	projectSearchRecent = 10
	// Levels below each top-level folder searched before going deeper anywhere.
	projectSearchEarlyDepth = 3
)

type projectSearchDir struct {
	projectFolder
	rel     string
	level   int // 0 for a direct child of the search folder.
	modTime time.Time
}

// Keep the resolved path and hop count separate from the picker's path through the links.
type projectFolder struct {
	path string
	hops int
}

func (f projectFolder) resolve(path string) (projectFolder, error) {
	if filepath.IsAbs(path) {
		vol := filepath.VolumeName(path)
		f.path, path = vol+string(filepath.Separator), path[len(vol):]
	}
	for name := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		switch name {
		case "", ".":
			continue
		case "..":
			f.path = filepath.Dir(f.path)
			continue
		}
		next := filepath.Join(f.path, name)
		if len(next) > maxProjectPath || !fs.ValidPath(name) || strings.ContainsAny(name, "\x00\r\n") {
			return projectFolder{}, errors.New("unsupported project path")
		}
		info, err := os.Lstat(next)
		if err != nil {
			return projectFolder{}, fmt.Errorf("stat project folder: %w", err)
		}
		if info.IsDir() {
			f.path = next
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return projectFolder{}, errors.New("project path is not a directory")
		}
		if f.hops >= maxProjectSymlinks {
			return projectFolder{}, errors.New("too many project symlinks")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return projectFolder{}, fmt.Errorf("read project symlink: %w", err)
		}
		// Resolve each component before processing any '..' in the target.
		f.hops++
		f, err = f.resolve(target)
		if err != nil {
			return projectFolder{}, err
		}
	}
	return f, nil
}

func (f projectFolder) child(entry fs.DirEntry) (projectFolder, bool) {
	if entry.IsDir() {
		f.path = filepath.Join(f.path, entry.Name())
		return f, len(f.path) <= maxProjectPath
	}
	if entry.Type()&os.ModeSymlink != 0 {
		child, err := f.resolve(entry.Name())
		return child, err == nil
	}
	return projectFolder{}, false
}

type projectDir struct {
	Name, Relative string
}

const projectDirsError = "Can't browse this folder. Choose a different folder or enter the project path manually."

// projectDirOptions are the picker's advanced search settings.
type projectDirOptions struct {
	Hidden bool // Browse and search dot-folders.
	Deps   bool // Search dependency and build folders.
}

type projectDirsView struct {
	projectDirOptions
	Path, Parent, Dir, Query, Error string
	Dirs                            []projectDir
	Limited, Incomplete             bool
	InHidden                        bool // The current folder is inside a dot-folder.
	NewName, NewError               string
}

// Search skips these unless asked. Browsing still lists them.
var projectDepDirs = []string{"node_modules", "target", "vendor"}

func (o projectDirOptions) browsable(name string) bool {
	return (o.Hidden || !strings.HasPrefix(name, ".")) && !strings.ContainsAny(name, "\x00\r\n")
}

func (a app) projectDirs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := projectDirOptions{Hidden: q.Get("hidden") == "1", Deps: q.Get("deps") == "1"}
	v, err := a.readProjectDirs(r.Context(), cmp.Or(q.Get("dir"), "."), strings.TrimSpace(q.Get("q")), opts)
	if err != nil {
		v.Dirs = nil
		v.Error = projectDirsError
	}
	render(w, "project-dirs", v)
}

// createProjectDir makes a subfolder of the picker's folder, then opens it.
func (a app) createProjectDir(w http.ResponseWriter, r *http.Request) {
	opts := projectDirOptions{Hidden: r.FormValue("hidden") == "1", Deps: r.FormValue("deps") == "1"}
	dir := cmp.Or(r.FormValue("dir"), ".")
	name := strings.TrimSpace(r.FormValue("name"))
	v, err := a.readProjectDirs(r.Context(), dir, "", opts)
	if err == nil {
		if problem := makeProjectDir(v.Path, name, opts); problem != "" {
			v.NewName, v.NewError = name, problem
			render(w, "project-dirs", v)
			return
		}
		v, err = a.readProjectDirs(r.Context(), filepath.ToSlash(filepath.Join(dir, name)), "", opts)
	}
	if err != nil {
		v.Dirs = nil
		v.Error = projectDirsError
	}
	render(w, "project-dirs", v)
}

// makeProjectDir returns what went wrong, worded for the picker, or "".
func makeProjectDir(parent, name string, opts projectDirOptions) string {
	if name == "" || strings.ContainsRune(name, '/') || !fs.ValidPath(name) {
		return "Enter a folder name without slashes."
	}
	if !opts.validChild(parent, name) {
		if strings.HasPrefix(name, ".") && !opts.Hidden {
			return "To create a hidden folder, turn on Include hidden folders."
		}
		return "That folder name isn't supported."
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return "Can't create a folder here."
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(name, 0o755); errors.Is(err, fs.ErrExist) {
		return name + " already exists."
	} else if err != nil {
		return "Can't create a folder here."
	}
	return ""
}

// Folder navigation uses paths relative to the configured browse root.
func (a app) readProjectDirs(ctx context.Context, dir, query string, opts projectDirOptions) (projectDirsView, error) {
	v := projectDirsView{projectDirOptions: opts, Dir: dir, Query: query}
	local, err := filepath.Localize(dir)
	if err != nil {
		return v, fmt.Errorf("invalid project folder: %w", err)
	}
	full := filepath.Join(a.projectRoot, local)
	if len(full) > maxProjectPath {
		return v, errors.New("project path is too long")
	}
	if dir != "." {
		for name := range strings.SplitSeq(dir, "/") {
			if !opts.browsable(name) {
				return v, errors.New("project folder hidden or unsupported")
			}
			v.InHidden = v.InHidden || strings.HasPrefix(name, ".")
		}
		v.Parent = filepath.ToSlash(filepath.Dir(local))
	}
	root, err := filepath.EvalSymlinks(a.projectRoot)
	if err != nil {
		return v, fmt.Errorf("resolve project browse root: %w", err)
	}
	folder, err := (projectFolder{path: root}).resolve(local)
	if err != nil {
		return v, fmt.Errorf("resolve project folder: %w", err)
	}
	if query != "" {
		if err := v.search(ctx, folder, full); err != nil {
			return v, fmt.Errorf("search project folders: %w", err)
		}
	} else {
		dir, err := os.OpenRoot(folder.path)
		if err != nil {
			return v, fmt.Errorf("open project folder: %w", err)
		}
		defer func() { _ = dir.Close() }()
		entries, err := fs.ReadDir(dir.FS(), ".")
		if err != nil {
			return v, fmt.Errorf("list project folders: %w", err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !opts.validChild(full, name) {
				continue
			}
			if _, ok := folder.child(entry); ok {
				rel := filepath.ToSlash(filepath.Join(local, name))
				v.Dirs = append(v.Dirs, projectDir{Name: name, Relative: rel})
			}
		}
	}
	// Submit the resolved path so projects match the worker's directory.
	v.Path = folder.path
	return v, nil
}

func (o projectDirOptions) validChild(parent, name string) bool {
	return o.browsable(name) && fs.ValidPath(name) && len(filepath.Join(parent, name)) <= maxProjectPath
}

func (v *projectDirsView) search(ctx context.Context, folder projectFolder, full string) error {
	remaining := projectSearchLimit
	query := strings.ToLower(v.Query)
	// Read one folder, recording its matches and returning its visible children.
	scan := func(parent projectSearchDir) ([]projectSearchDir, error) {
		dir, err := os.OpenRoot(parent.path)
		if err != nil {
			return nil, fmt.Errorf("open search folder: %w", err)
		}
		defer func() { _ = dir.Close() }()
		f, err := dir.Open(".")
		if err != nil {
			return nil, fmt.Errorf("open search listing: %w", err)
		}
		defer func() { _ = f.Close() }()
		base := filepath.Join(full, parent.rel)
		var children []projectSearchDir
		// Read incrementally so no directory is scanned past the shared budget.
		for remaining > 0 {
			if err := ctx.Err(); err != nil {
				return children, err
			}
			entries, err := f.ReadDir(1)
			if errors.Is(err, io.EOF) {
				return children, nil
			}
			if err != nil {
				return children, fmt.Errorf("read search listing: %w", err)
			}
			entry := entries[0]
			name := entry.Name()
			if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			if !v.validChild(base, name) || !v.Deps && slices.Contains(projectDepDirs, name) {
				continue
			}
			folder, ok := parent.child(entry)
			if !ok {
				continue
			}
			remaining--
			rel := filepath.Join(parent.rel, name)
			child := projectSearchDir{projectFolder: folder, rel: rel, level: parent.level + 1}
			if parent.level == -1 {
				// A folder removed mid-search sorts last and fails its own scan.
				if info, err := os.Stat(folder.path); err == nil {
					child.modTime = info.ModTime()
				}
			}
			children = append(children, child)
			if strings.Contains(strings.ToLower(name), query) {
				v.Dirs = append(v.Dirs, projectDir{
					Name: filepath.ToSlash(rel), Relative: filepath.ToSlash(filepath.Join(v.Dir, rel)),
				})
			}
		}
		return children, nil
	}
	top, err := scan(projectSearchDir{projectFolder: folder, rel: ".", level: -1})
	if err != nil {
		return err
	}
	slices.SortFunc(top, func(a, b projectSearchDir) int {
		return cmp.Or(b.modTime.Compare(a.modTime), strings.Compare(a.rel, b.rel))
	})
	// Walk breadth-first, deferring anything at maxLevel or below to the last pass.
	var deferred []projectSearchDir
	walk := func(queue []projectSearchDir, maxLevel int) {
		for len(queue) > 0 && remaining > 0 && ctx.Err() == nil {
			next := queue[0]
			queue = queue[1:]
			children, err := scan(next)
			if err != nil {
				v.Incomplete = true
			}
			for _, child := range children {
				if child.level < maxLevel {
					queue = append(queue, child)
				} else {
					deferred = append(deferred, child)
				}
			}
		}
	}
	recent := min(projectSearchRecent, len(top))
	walk(top[:recent:recent], projectSearchEarlyDepth)
	walk(top[recent:], projectSearchEarlyDepth)
	pending := deferred
	deferred = nil
	walk(pending, math.MaxInt)
	v.Limited = remaining == 0
	slices.SortFunc(v.Dirs, func(a, b projectDir) int { return strings.Compare(a.Name, b.Name) })
	return ctx.Err()
}

func (a app) start(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	cwd := r.PostForm.Get("cwd")
	if !filepath.IsAbs(cwd) {
		cwd = strings.TrimSpace(cwd)
	}
	// The node field is empty for this machine, where only Tau can copy a
	// session saved on another machine.
	if node := r.PostForm.Get("node"); node != "" || r.PostForm.Get("session_node") != "" {
		a.startOnNode(w, r, node, cwd)
		return
	}
	var inst *coord.Instance
	err := a.rpc(r, 22*time.Second, func(ctx context.Context, c *client.CoordinatedClient) (err error) {
		inst, err = c.StartInstance(ctx, cwd, startOptions(r)...)
		return err
	})
	if err != nil {
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Redirect", a.startRedirect(inst.ID, cwd, r.PostForm.Get("project")))
	w.WriteHeader(http.StatusOK)
}

// startOptions reads the start panel's advanced settings.
func startOptions(r *http.Request) []client.StartOption {
	if r.PostForm.Get("unsafe") != "" {
		return []client.StartOption{client.Unsafe()}
	}
	return nil
}

// startRedirect is where a started instance opens: its conversation, keeping
// the project scope when the start came from a project's panel. A linked
// worktree of the project's repository keeps the scope wherever it lives.
func (a app) startRedirect(id, cwd, project string) string {
	location := "/worker/" + url.PathEscape(id)
	if p, ok := a.projects.get(project); ok && projectContainsDir(p.Path, filepath.Clean(cwd)) {
		location += "?project=" + url.QueryEscape(p.ID)
	}
	return location
}
