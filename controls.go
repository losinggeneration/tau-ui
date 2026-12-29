package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/sdk"
)

// workerState is get_state. Pointer fields are absent on older workers.
type workerState struct {
	SessionID      string  `json:"session_id"`
	Model          string  `json:"model"`
	ThinkingLevel  string  `json:"thinking_level"`
	IsStreaming    bool    `json:"is_streaming"`
	AutoCompaction *bool   `json:"auto_compaction"`
	AutoRetry      *bool   `json:"auto_retry"`
	SteeringMode   string  `json:"steering_mode"`
	FollowUpMode   string  `json:"follow_up_mode"`
	SessionName    *string `json:"session_name"`
}

func (s workerState) RetryKnown() bool { return s.AutoRetry != nil }
func (s workerState) RetryOn() bool    { return s.AutoRetry != nil && *s.AutoRetry }

func (s workerState) Name() string {
	if s.SessionName == nil {
		return ""
	}
	return *s.SessionName
}

type modelOption struct {
	ID             string   `json:"id"`
	Provider       string   `json:"provider"`
	Name           string   `json:"name"`
	ContextWindow  int      `json:"context_window"`
	Reasoning      bool     `json:"reasoning"`
	ThinkingLevels []string `json:"thinking_levels"`
	Scoped         bool     `json:"-"`
}

// Key is the provider/id form that set_model accepts.
func (m modelOption) Key() string {
	if m.Provider == "" || strings.HasPrefix(m.ID, m.Provider+"/") {
		return m.ID
	}
	return m.Provider + "/" + m.ID
}

type savedSession struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	LastModified string `json:"last_modified"`
	MessageCount int    `json:"message_count"`
	Pinned       bool   `json:"pinned"`
	// Node is the machine the session is saved on, as Tau names it, when
	// Tau lists every machine's. Away marks one that isn't the instance's
	// own, which resuming copies there first. From is the machine a copied
	// session came from.
	Node, From string `json:"-"`
	Away       bool   `json:"-"`
}

// machineName names a machine Tau calls name: coord.LocalNodeName is the
// machine Tau UI talks to.
func machineName(name string) string {
	if name == "" || name == coord.LocalNodeName {
		return "the Tau host"
	}
	return name
}

// nodeLabel is machineName for a badge.
func nodeLabel(name string) string {
	return strings.TrimPrefix(machineName(name), "the ")
}

func (s savedSession) When() string {
	t, err := time.Parse(time.RFC3339Nano, s.LastModified)
	if err != nil {
		return s.LastModified
	}
	t = t.Local()
	switch now := time.Now(); {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return "Today, " + t.Format("15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2, 15:04")
	default:
		return t.Format("Jan 2, 2006")
	}
}

type mcpServer struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	ToolCount int    `json:"tool_count"`
}

type pluginEntry struct {
	Name    string `json:"name"`
	Plugin  string `json:"plugin"`
	Enabled bool   `json:"enabled"`
	Loaded  bool   `json:"loaded"`
}

type pickEntry struct {
	EntryID string `json:"entry_id"`
	Role    string `json:"role"`
	Text    string `json:"text"`
}

func (e pickEntry) DisplayRole() string {
	// ponytail: Tau flattens previews, so only leading tool calls are recognized.
	// Narration stays a Tau message until the RPC exposes content blocks.
	if e.Role == "assistant" && strings.HasPrefix(e.Text, "tool: ") {
		return "tool"
	}
	return e.Role
}

// pickMoreView is a button that loads the picker page before Before.
type pickMoreView struct {
	View          controlsView
	Before, Label string
}

type controlsView struct {
	ID, Session, Tab, Error, Notice string
	// Project is the page's project scope, so a redirected action (new,
	// resume, fork) lands back in the project's sidebar.
	Project      string
	State        workerState
	InstanceName string
	Stats        *sdk.SessionStats
	// Model tab.
	Models         []modelOption
	PinnedModel    string
	Levels         []string
	HasScope       bool
	ThinkingUnsure bool
	// History tab. Place is the instance, for where a session saved on
	// another machine resumes. A note names the machines Tau couldn't list.
	Sessions     []savedSession
	Place        coord.Instance
	SessionsNote string
	// Tools tab. A note says why Tau listed no MCP servers or plugins.
	MCP                 []mcpServer
	Plugins             []pluginEntry
	MCPNote, PluginNote string
	// Fork or forget picker.
	Pick    string
	Entries []pickEntry
	// Before is the requested cursor; Next is the cursor for the next older page.
	Before, Next string
}

// PickContentURL addresses the saved entry behind a picker preview.
func (v controlsView) PickContentURL(entry string) string {
	return (contentSource{v.ID, v.Session}).link(entry, "", "", nil)
}

func (v controlsView) ContextText() string {
	if v.Stats == nil || v.Stats.ContextWindow == 0 {
		return "—"
	}
	return fmt.Sprintf("%s / %s", tokens(v.Stats.TotalTokens), tokens(v.Stats.ContextWindow))
}

func (v controlsView) Cost() string {
	if v.Stats == nil {
		return "—"
	}
	return fmt.Sprintf("$%.2f", v.Stats.Usage.Cost.Total)
}

type quotaWindow struct {
	Label, Short, Level, Resets string
	Used                        float64
}

type providerQuota struct {
	Label   string
	Windows []quotaWindow
}

func (v controlsView) Quota() *providerQuota {
	return quotaForModel(v.State.Model, v.Stats, time.Now())
}

// Tau keeps the last quota reading even after a switch to another provider.
func quotaForModel(model string, stats *sdk.SessionStats, now time.Time) *providerQuota {
	provider, id, _ := strings.Cut(model, "/")
	if id == "" || stats == nil {
		return nil
	}
	switch provider {
	case ai.ProviderClaudeAgent:
		if windows := claudeQuotaWindows(stats.ClaudeQuota, now); len(windows) > 0 {
			return &providerQuota{Label: "Claude usage limits", Windows: windows}
		}
	}
	return nil
}

// claudeQuotaWindows leaves out windows Tau hasn't reported.
func claudeQuotaWindows(q sdk.ClaudeQuota, now time.Time) []quotaWindow {
	var out []quotaWindow
	for _, w := range []struct {
		label, short string
		stats        sdk.ClaudeQuotaWindowStats
	}{{"5-hour limit", "5h", q.FiveHour}, {"Weekly limit", "7d", q.Weekly}} {
		if w.stats.ResetsAt.IsZero() {
			continue
		}
		level := "low"
		if w.stats.UsedPct > 80 {
			level = "high"
		} else if w.stats.UsedPct > 60 {
			level = "mid"
		}
		out = append(out, quotaWindow{w.label, w.short, level, resetsText(w.stats.ResetsAt, now), w.stats.UsedPct})
	}
	return out
}

func resetsText(at, now time.Time) string {
	at, now = at.Local(), now.Local()
	switch {
	case !at.After(now):
		return "Reset due"
	case at.YearDay() == now.YearDay() && at.Year() == now.Year():
		return "Resets " + at.Format("15:04")
	default:
		return "Resets " + at.Format("Mon Jan 2, 15:04")
	}
}

func tokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%dk", n/1000)
	default:
		return fmt.Sprint(n)
	}
}

// call runs a worker command and decodes its result into out, if non-nil.
func call(ctx context.Context, c *client.CoordinatedClient, worker, name string, args, out any) error {
	if args == nil {
		args = struct{}{}
	}
	reply, err := workerCommand(ctx, c, worker, name, args)
	if err != nil || out == nil {
		return err
	}
	data, err := json.Marshal(reply.Result)
	if err != nil {
		return fmt.Errorf("read %s reply: %w", name, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("read %s reply: %w", name, err)
	}
	return nil
}

// listNote explains why a list Tau couldn't give is empty: the worker is too
// old for the command, or Tau says why this session has none. Other errors
// get no note.
func listNote(err error, outdatedNote string) string {
	switch {
	case outdated(err):
		return outdatedNote
	case hasTauCode(err, "not_supported"):
		return err.Error()
	}
	return ""
}

func loadControls(ctx context.Context, c *client.CoordinatedClient, v *controlsView) error {
	if err := call(ctx, c, v.ID, "get_state", nil, &v.State); err != nil {
		return err
	}
	if v.Session != "" && v.State.SessionID != "" && v.State.SessionID != v.Session {
		return errors.New("This instance switched sessions. Reload the conversation to continue.")
	}
	switch v.Tab {
	case "model":
		return loadModels(ctx, c, v)
	case "sessions":
		if err := loadSessions(ctx, c, v); err != nil {
			return err
		}
		slices.SortStableFunc(v.Sessions, func(a, b savedSession) int {
			if a.Pinned != b.Pinned {
				if a.Pinned {
					return -1
				}
				return 1
			}
			return cmp.Compare(b.LastModified, a.LastModified)
		})
	case "tools":
		var servers struct {
			Servers []mcpServer `json:"servers"`
		}
		err := call(ctx, c, v.ID, "get_mcp_servers", nil, &servers)
		v.MCPNote = listNote(err, "This Tau worker can't report MCP servers yet. Update Tau and restart the instance.")
		if err != nil && v.MCPNote == "" {
			return err
		}
		v.MCP = servers.Servers
		var plugins struct {
			Entries []pluginEntry `json:"entries"`
		}
		err = call(ctx, c, v.ID, "get_plugins", nil, &plugins)
		v.PluginNote = listNote(err, "This Tau worker can't report plugins yet. Update Tau and restart the instance.")
		if err != nil && v.PluginNote == "" {
			return err
		}
		// Plugins are listed; their individual tools are not.
		for _, p := range plugins.Entries {
			if p.Plugin == "" {
				v.Plugins = append(v.Plugins, p)
			}
		}
	default:
		v.Tab = "session"
		var stats sdk.SessionStats
		if err := call(ctx, c, v.ID, "get_session_stats", nil, &stats); err != nil {
			return err
		}
		v.Stats = &stats
		items, err := c.ListInstances(ctx)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(items, func(i coord.Instance) bool { return i.ID == v.ID }); i >= 0 {
			v.InstanceName = items[i].Name
		}
	}
	return nil
}

// sessionsTimeout covers Tau asking every node for its sessions, which
// waits up to ten seconds for a node that doesn't answer.
const sessionsTimeout = 15 * time.Second

// loadSessions lists the sessions saved for the instance's project. A
// coordinator that can lists them on every machine, labeling the ones saved
// on another machine than the instance's; an older one lists the worker's.
func loadSessions(ctx context.Context, c *client.CoordinatedClient, v *controlsView) error {
	if !c.CanListAllSessions() {
		var list struct {
			Sessions []savedSession `json:"sessions"`
		}
		err := call(ctx, c, v.ID, "list_sessions", map[string]int{"limit": 50}, &list)
		v.Sessions = list.Sessions
		return err
	}
	inst, err := lifecycleTarget(ctx, c, v.ID)
	if err != nil {
		return err
	}
	// Project paths match on every node, so the instance's directory names
	// the project wherever it runs.
	all, err := c.ListAllSessions(ctx, inst.CWD)
	if err != nil {
		return err
	}
	v.Place = inst
	own := cmp.Or(inst.Node, coord.LocalNodeName)
	for _, s := range all.Sessions {
		v.Sessions = append(v.Sessions, savedSession{
			ID: s.ID, Name: s.Name, LastModified: s.LastModified, MessageCount: s.MessageCount, Pinned: s.Pinned,
			Node: s.Node, From: s.ParentNode, Away: s.Node != own,
		})
	}
	var missing []string
	for _, src := range all.Sources {
		if src.Error != nil {
			missing = append(missing, fmt.Sprintf("%s (%s)", machineName(src.Node), cmp.Or(src.Error.Message, src.Error.Code)))
		}
	}
	if len(missing) > 0 {
		v.SessionsNote = "Couldn't list the sessions saved on " + strings.Join(missing, ", ") + "."
	}
	return nil
}

func loadModels(ctx context.Context, c *client.CoordinatedClient, v *controlsView) error {
	var list struct {
		Models []modelOption `json:"models"`
	}
	if err := call(ctx, c, v.ID, "get_available_models", nil, &list); err != nil {
		return err
	}
	v.Models = list.Models
	var scope struct {
		Patterns []string `json:"patterns"`
		Models   []struct {
			Model string `json:"model"`
		} `json:"models"`
	}
	// Without a scope from Tau, every model is offered alike.
	err := call(ctx, c, v.ID, "get_scoped_models", nil, &scope)
	if err != nil && !outdated(err) && !hasTauCode(err, "not_supported") {
		return err
	}
	if err == nil && scope.Patterns != nil {
		v.HasScope = true
		for i := range v.Models {
			key := v.Models[i].Key()
			v.Models[i].Scoped = slices.ContainsFunc(scope.Models, func(s struct {
				Model string `json:"model"`
			},
			) bool {
				return s.Model == key
			})
		}
	}
	slices.SortStableFunc(v.Models, func(a, b modelOption) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Key(), b.Key()))
	})
	// Older workers don't report per-model levels; offer the whole ladder.
	v.Levels, v.ThinkingUnsure = ai.ThinkingLevels, true
	for _, m := range v.Models {
		if m.Key() == v.State.Model && m.ThinkingLevels != nil {
			v.Levels, v.ThinkingUnsure = m.ThinkingLevels, false
		}
	}
	return nil
}

// pinModel moves one model to the top without changing the order of the others.
func (v *controlsView) pinModel(key string) {
	v.PinnedModel = key
	if i := slices.IndexFunc(v.Models, func(m modelOption) bool { return m.Key() == key }); i > 0 {
		model := v.Models[i]
		copy(v.Models[1:i+1], v.Models[:i])
		v.Models[0] = model
	}
}

func (v controlsView) NoThinking() bool {
	return !v.ThinkingUnsure && (len(v.Levels) == 0 || slices.Equal(v.Levels, []string{"off"}))
}

func (a app) controls(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := controlsView{ID: r.PathValue("id"), Session: q.Get("session"), Tab: q.Get("tab"), Project: q.Get("project")}
	timeout := 8 * time.Second
	if v.Tab == "sessions" {
		timeout = sessionsTimeout
	}
	err := a.rpc(r, timeout, func(ctx context.Context, c *client.CoordinatedClient) error {
		return loadControls(ctx, c, &v)
	})
	if err != nil {
		v.Error = err.Error()
	}
	if v.Tab == "model" {
		v.pinModel(v.State.Model)
	}
	render(w, "controls-body", v)
}

func (a app) controlsPick(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := controlsView{ID: r.PathValue("id"), Session: q.Get("session"), Tab: "session", Pick: q.Get("kind"), Project: q.Get("project"), Before: q.Get("before")}
	name := map[string]string{"fork": "get_fork_entries", "forget": "get_forget_entries"}[v.Pick]
	if name == "" {
		http.Error(w, "Unknown picker", http.StatusBadRequest)
		return
	}
	err := a.rpc(r, 8*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		var out struct {
			Entries []pickEntry `json:"entries"`
			More    bool        `json:"more"`
		}
		args := map[string]string{"expected_session_id": v.Session}
		if v.Before != "" {
			args["before"] = v.Before
		}
		err := call(ctx, c, v.ID, name, args, &out)
		if outdated(err) {
			return errOutdated
		}
		v.Entries = out.Entries
		if out.More && len(out.Entries) > 0 {
			v.Next = out.Entries[0].EntryID
		}
		if v.Pick == "forget" {
			slices.Reverse(v.Entries)
		}
		return err
	})
	if err != nil {
		v.Error = err.Error()
	}
	// An earlier page replaces its Load earlier row in the open list.
	if v.Before != "" {
		render(w, "pick-rows", v)
		return
	}
	render(w, "controls-body", v)
}

// controlAction runs one panel action and re-renders the tab it came from.
func (a app) controlAction(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	f := r.PostForm
	v := controlsView{ID: r.PathValue("id"), Session: f.Get("session"), Tab: f.Get("tab"), Project: f.Get("project")}
	action, value := f.Get("action"), f.Get("value")
	enabled := f.Get("enabled") == "on"
	// A command run from the composer reports in the composer's notice line.
	inline := f.Get("inline") != ""
	var (
		name     string
		args     any
		redirect bool
		timeout  = 20 * time.Second
	)
	switch action {
	case "model":
		name, args = "set_model", map[string]string{"model_spec": value}
	case "thinking":
		name, args = "set_thinking_level", map[string]string{"level": value}
	case "auto_compaction", "auto_retry":
		name, args = "set_"+action, map[string]bool{"enabled": enabled}
	case "steering_mode", "follow_up_mode":
		name, args = "set_"+action, map[string]string{"mode": value}
	case "name":
		name, args, v.Notice = "set_session_name", map[string]string{"name": strings.TrimSpace(value), "expected_session_id": v.Session}, "Renamed."
	case "instance_name":
		// An empty name clears it. The name belongs to the worker, so it
		// needs no session guard.
		name, v.Notice = action, "Instance renamed."
		if strings.TrimSpace(value) == "" {
			v.Notice = "Instance name cleared."
		}
	case "compact":
		// Compaction replies only once it finishes.
		name, args, timeout, v.Notice = "compact", map[string]string{"custom_instructions": value, "expected_session_id": v.Session}, 10*time.Minute, "History compacted."
	case "retry":
		name, args, v.Notice = "send_message", map[string]string{"text": "/retry", "expected_session_id": v.Session, "streaming_behavior": "steer"}, "Retrying the last run."
	case "reload":
		name, args, v.Notice = "slash_command", map[string]string{"name": "reload", "args": ""}, "Reloaded plugins and resources."
	case "new":
		name, args, redirect = "new_session", map[string]string{"expected_session_id": v.Session}, true
	case "resume":
		// resumeSession picks the worker and builds the command.
		name, redirect, timeout = "resume_session", true, resumeTimeout
	case "pin", "unpin":
		name, args = action+"_session", map[string]string{"id": value}
	case "fork":
		name, args, redirect = "fork", map[string]string{"entry_id": value, "expected_session_id": v.Session}, true
	case "forget":
		name, args, v.Notice = "forget", map[string]string{"expected_session_id": v.Session, "entry_id": value}, "Dropped those messages."
	case "mcp_toggle":
		name, args = "mcp_configure", map[string]any{"name": value, "enabled": enabled}
	case "mcp_reconnect", "mcp_sign_out":
		name, args = action, map[string]string{"name": value}
	case "mcp_sign_in":
		name, args, v.Notice = action, map[string]string{"name": value}, "Sign-in started. Follow the request in the conversation."
	case "plugin_toggle":
		name, args = "disable_plugin", map[string]string{"name": value}
		if enabled {
			name = "enable_plugin"
		}
	default:
		v.Error = fmt.Sprintf("Unknown action %q.", action)
	}
	var scope string
	err := a.rpc(r, timeout+10*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		defer func() {
			// A redirected action keeps the project's sidebar while the
			// conversation's instance still lives in that project.
			if redirect {
				scope = a.projectScope(ctx, c, v.ID, v.Project)
			}
		}()
		if name != "" {
			var err error
			switch action {
			case "instance_name":
				cctx, cancel := context.WithTimeout(ctx, timeout)
				err = c.RenameInstance(cctx, v.ID, value)
				cancel()
			case "resume":
				// Starting a worker for the session can take longer than a command.
				var target string
				if target, err = resumeSession(ctx, c, v.ID, value, v.Session); err == nil {
					v.ID = target
				}
			default:
				cctx, cancel := context.WithTimeout(ctx, timeout)
				err = call(cctx, c, v.ID, name, args, nil)
				cancel()
			}
			switch {
			case errors.Is(err, client.ErrOutcomeUnknown):
				err = errors.New("Tau may have applied this. Check before trying again; nothing was resent.")
			case outdated(err):
				err = errOutdated
			case errors.Is(err, coord.ErrInvalidInstanceName):
				err = fmt.Errorf("Use one line of at most %d bytes for the instance name.", coord.MaxInstanceNameBytes)
			}
			if inline || (redirect && err == nil) {
				return err
			}
			if err != nil {
				v.Error, v.Notice = err.Error(), ""
			}
		}
		if inline {
			return nil
		}
		// Reload after a failure too, so the error doesn't blank the panel.
		failed := v.Error
		err := loadControls(ctx, c, &v)
		if failed != "" {
			v.Error = failed
			return nil
		}
		return err
	})
	if err != nil {
		v.Error, v.Notice = err.Error(), ""
	}
	if redirect && err == nil && v.Error == "" {
		location := "/worker/" + url.PathEscape(v.ID)
		if scope != "" {
			location += "?project=" + url.QueryEscape(scope)
		}
		w.Header().Set("HX-Redirect", location)
		return
	}
	if v.Error == "" {
		trigger := "conversationRefresh"
		if action == "name" || action == "instance_name" {
			trigger += ", instanceListRefresh"
		}
		w.Header().Set("HX-Trigger", trigger)
	}
	if inline {
		// A card shows its result in the list, so only a failure needs a notice.
		if f.Get("inline") == "card" {
			v.Notice = ""
		}
		if v.Error != "" {
			explain(w, notice{Text: v.Error, Error: true})
			return
		}
		render(w, "notice", notice{Text: v.Notice})
		return
	}
	if v.Tab == "model" {
		// Keep the list steady until the user comes back to the tab.
		v.pinModel(f.Get("pinned_model"))
	}
	render(w, "controls-body", v)
}

// exportHTML has Tau write the export on this host, then sends it to the browser.
func (a app) exportHTML(w http.ResponseWriter, r *http.Request) {
	dir, err := os.MkdirTemp("", "tau-ui-export-")
	if err != nil {
		http.Error(w, "Could not prepare the export.", http.StatusInternalServerError)
		return
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("remove export: %v", err)
		}
	}()
	var out struct {
		Path string `json:"path"`
	}
	err = a.rpc(r, 60*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		return call(ctx, c, r.PathValue("id"), "export_html", map[string]string{"output_path": filepath.Join(dir, "session.html")}, &out)
	})
	if err != nil {
		http.Error(w, "Export failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	data, err := os.ReadFile(out.Path)
	if err != nil {
		http.Error(w, "Tau exported the session, but Tau UI couldn't read the file. Tau UI must run as the same user on the same host.", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="tau-session.html"`)
	// The export is a standalone document; don't apply this app's policy to it.
	w.Header().Set("Content-Security-Policy", "sandbox")
	if _, err := w.Write(data); err != nil {
		log.Printf("send export: %v", err)
	}
}

func (a app) lastReply(w http.ResponseWriter, r *http.Request) {
	var out struct {
		Text string `json:"text"`
	}
	err := a.rpc(r, 8*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		return call(ctx, c, r.PathValue("id"), "get_last_assistant_text", nil, &out)
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := w.Write([]byte(out.Text)); err != nil {
		log.Printf("send last reply: %v", err)
	}
}

type queueModeView struct {
	View                       controlsView
	Action, Title, Hint, Value string
}

type controlButtonView struct {
	View                                 controlsView
	Action, Value, Label, Confirm, Class string
}

var linkPattern = regexp.MustCompile(`https?://[^\s<>"]+[^\s<>".,;:!?)\]]`)

// linkify escapes text and turns its web addresses into links that open in a
// new tab, such as an MCP sign-in page in an input request.
func linkify(text string) template.HTML {
	var out strings.Builder
	last := 0
	for _, m := range linkPattern.FindAllStringIndex(text, -1) {
		out.WriteString(template.HTMLEscapeString(text[last:m[0]]))
		url := template.HTMLEscapeString(text[m[0]:m[1]])
		fmt.Fprintf(&out, `<a href="%s" target="_blank" rel="noopener noreferrer">%s</a>`, url, url)
		last = m[1]
	}
	out.WriteString(template.HTMLEscapeString(text[last:]))
	return template.HTML(out.String())
}

// controlFuncs are the template helpers for the controls panel.
var controlFuncs = map[string]any{
	"tokens":  tokens,
	"linkify": linkify,
	"queueMode": func(v controlsView, action, title, hint, value string) queueModeView {
		return queueModeView{v, action, title, hint, value}
	},
	"controlButton": func(v controlsView, action, value, label, confirm string) controlButtonView {
		class := map[string]string{"new": "danger-outline", "forget": "danger-outline", "resume": "primary"}[action]
		return controlButtonView{v, action, value, label, confirm, class}
	},
	"pickMore": func(v controlsView, before, label string) pickMoreView {
		return pickMoreView{v, before, label}
	},
	// sessionCopy resumes s, saved on another machine, where v's instance runs.
	"sessionCopy": func(v controlsView, s savedSession) any {
		return struct {
			Session savedSession
			Place   coord.Instance
			Project string
		}{s, v.Place, v.Project}
	},
	"mcpStatus": func(status string) string {
		return map[string]string{
			"connected": "Connected", "connecting": "Connecting…", "disabled": "Disabled",
			"failed": "Failed", "needs-auth": "Sign-in needed", "closed": "Closed",
		}[status]
	},
	"pickLabel": func(kind string) string {
		return map[string]string{"fork": "Fork here", "forget": "Forget from here"}[kind]
	},
	"pickConfirm": func(kind string) string {
		return map[string]string{
			"fork":   "Start a new session that branches at this message?",
			"forget": "Remove this message and all newer messages from the session? This can't be undone.",
		}[kind]
	},
}

type paletteCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"`
}

// commands lists the worker's skill, prompt, and plugin commands for the
// composer's command menu. The menu adds its own built-in entries.
func (a app) commands(w http.ResponseWriter, r *http.Request) {
	var out struct {
		Commands []paletteCommand `json:"commands"`
	}
	err := a.rpc(r, 8*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		return call(ctx, c, r.PathValue("id"), "get_commands", nil, &out)
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	extra := slices.DeleteFunc(out.Commands, func(c paletteCommand) bool { return c.Source == "builtin" || c.Name == "" })
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(extra); err != nil {
		log.Printf("send commands: %v", err)
	}
}
