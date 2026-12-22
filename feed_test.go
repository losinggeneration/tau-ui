package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/losinggeneration/tau/rpc/client"
)

func TestFeedShowsToolFailureDetails(t *testing.T) {
	for _, tc := range []struct {
		name, result, summary, output string
		truncated                     bool
	}{
		{"error field", `"IsError":true,"ErrorMessage":"session already processing","Text":"compaction did not run"`, "session already processing", "session already processing\n\ncompaction did not run", false},
		{"error output", `"IsError":true,"Content":[{"type":"text","text":"Invalid <path>\nCheck the arguments"}]`, "Invalid &lt;path&gt;", "Invalid <path>\nCheck the arguments", false},
		{"no reason", `"IsError":true,"Content":[{"type":"text","text":""}]`, "Tau did not provide an error message.", "", false},
		{"truncated", `"IsError":true`, "Expand to see the full result.", "", true},
		{"success", `"Text":"compacted"`, "", "compacted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := json.RawMessage(`{"Role":"toolResult","ToolCallID":"1","ToolName":"compact",` + tc.result + `}`)
			entries := []client.HistoryEntry{
				{EntryID: "call", Message: json.RawMessage(`{"Role":"assistant","Content":[{"type":"toolCall","id":"1","name":"compact","arguments":{}}]}`)},
				{EntryID: "result", Message: result, Truncated: tc.truncated},
			}
			src := contentSource{"worker", "session"}
			v := feedView{ID: src.Worker, Session: src.Session}
			v.split(src.transcript(entries, liveActivity{}), entries, "call")
			rec := httptest.NewRecorder()
			render(rec, "feed", v)
			body := rec.Body.String()
			_, row, _ := strings.Cut(body, `id="tool:1"`)
			header, _, _ := strings.Cut(row, "</summary>")
			if !strings.Contains(header, `<span class="execution-failure">`+tc.summary+`</span>`) {
				t.Errorf("tool row missing failure summary %q", tc.summary)
			}
			if tc.truncated && !strings.Contains(body, "Show full content") {
				t.Error("truncated result missing its full content button")
			}
			full, err := src.expand(result, client.EntryContentRequest{EntryID: "result"}, "output", 0)
			if err != nil || !full.IsOutput || full.Output != tc.output {
				t.Errorf("expanded tool output = %q, %v; want %q", full.Output, err, tc.output)
			}
		})
	}
}

// A poll that sends the cursor of the snapshot the page shows gets back only
// what changed, so rows the reader is looking at are left alone.
func TestFeedSendsOnlyChanges(t *testing.T) {
	var s client.Snapshot
	if err := json.Unmarshal([]byte(`{
		"history":{"entries":[
			{"entry_id":"ask","message":{"Role":"user","Text":"Run both"}},
			{"entry_id":"calls","message":{"Role":"assistant","Content":[
				{"type":"toolCall","id":"first","name":"bash","arguments":{"command":"make"}},
				{"type":"toolCall","id":"second","name":"bash","arguments":{"command":"make test"}}]}},
			{"entry_id":"made","message":{"Role":"toolResult","ToolCallID":"first","Text":"built"}},
			{"entry_id":"aside","message":{"Role":"user","Text":"Also lint"}}
		]},
		"live":{"tools":[{"id":"second","name":"bash","progress":"ok 1"},{"id":"third","name":"read"}],
			"messages":[{"id":"reply","role":"assistant","text":"Working on it"}]}
	}`), &s); err != nil {
		t.Fatal(err)
	}
	var live liveActivity
	if err := json.Unmarshal(s.Live, &live); err != nil {
		t.Fatal(err)
	}
	rows := contentSource{"worker", "session"}.transcript(s.History.Entries, live)
	ids := func(rows []message) []string {
		var out []string
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return out
	}
	for _, tc := range []struct {
		name, after              string
		append                   bool
		messages, updated, lives []string
	}{
		{"first load", "", false, []string{"entry:ask", "tool:first", "tool:second", "entry:aside"}, nil, []string{"tool:third", "live:reply"}},
		{"cursor Tau has dropped", "gone", false, []string{"entry:ask", "tool:first", "tool:second", "entry:aside"}, nil, []string{"tool:third", "live:reply"}},
		// The first call's result came after the cursor. The second call is still running.
		{"result since", "calls", true, []string{"entry:aside"}, []string{"tool:first", "tool:second"}, []string{"tool:third", "live:reply"}},
		{"nothing saved since", "aside", true, nil, []string{"tool:second"}, []string{"tool:third", "live:reply"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v feedView
			v.split(rows, s.History.Entries, tc.after)
			if v.Append != tc.append || v.Cursor != "aside" || !slices.Equal(ids(v.Messages), tc.messages) ||
				!slices.Equal(ids(v.Updated), tc.updated) || !slices.Equal(ids(v.Live), tc.lives) {
				t.Fatalf("append %v, cursor %q, messages %v, updated %v, live %v", v.Append, v.Cursor, ids(v.Messages), ids(v.Updated), ids(v.Live))
			}
		})
	}

	v := feedView{ID: "worker", Session: "session", Busy: true}
	v.split(rows, s.History.Entries, "calls")
	rec := httptest.NewRecorder()
	render(rec, "feed", v)
	body := rec.Body.String()
	for _, want := range []string{
		`id="feed-state" data-session="session" data-ready="true" data-running="true" hx-swap-oob="outerMorph"`,
		`<input type="hidden" id="feed-cursor" name="after" value="aside">`,
		`id="tool:first" data-entry="tool:first"   hx-swap-oob="outerMorph"`,
		`<hx-partial hx-target="#live" hx-swap="innerMorph">`,
		`<hx-partial hx-target="#latest" hx-swap="beforeend">`,
		"Also lint", "Working on it", "Tau is working",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("feed is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Run both") || strings.Contains(body, `id="latest"`) {
		t.Errorf("feed resends rows the page has, or the whole list:\n%s", body)
	}
	if strings.Index(body, `hx-target="#live"`) > strings.Index(body, `hx-target="#latest"`) {
		t.Error("the live tail must leave before saved rows arrive, or an id shows twice")
	}

	// Without a cursor the page gets the window whole, to morph.
	v = feedView{ID: "worker", Session: "session"}
	v.split(rows, s.History.Entries, "")
	rec = httptest.NewRecorder()
	render(rec, "feed", v)
	body = rec.Body.String()
	if !strings.Contains(body, `<div id="latest">`) || !strings.Contains(body, "Run both") || strings.Contains(body, "hx-swap-oob") || strings.Contains(body, "hx-partial") {
		t.Errorf("whole feed:\n%s", body)
	}
}

// A first load reads back to the last prompt, so a long run of tool calls
// doesn't hide what was asked.
func TestFirstLoadReachesPrompt(t *testing.T) {
	entry := func(id, role string) client.HistoryEntry {
		return client.HistoryEntry{EntryID: id, Message: json.RawMessage(`{"Role":"` + role + `"}`)}
	}
	pages := map[string]client.History{
		"b":  {Entries: []client.HistoryEntry{entry("a2", "assistant"), entry("a3", "toolResult")}, Before: "a2"},
		"a2": {Entries: []client.HistoryEntry{entry("ask", "user"), entry("a1", "assistant")}, Before: "ask"},
	}
	var asked []string
	older := func(before string) (*client.History, error) {
		asked = append(asked, before)
		page, ok := pages[before]
		if !ok {
			return nil, errors.New("gone")
		}
		return &page, nil
	}
	ids := func(entries []client.HistoryEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, e.EntryID)
		}
		return out
	}
	for _, tc := range []struct {
		name, role, before, wantBefore string
		want, asked                    []string
	}{
		{"prompt in window", "user", "b", "b", []string{"b"}, nil},
		{"prompt pages back", "toolResult", "b", "ask", []string{"ask", "a1", "a2", "a3", "b"}, []string{"b", "a2"}},
		{"start of session", "toolResult", "", "", []string{"b"}, nil},
		{"page fails", "toolResult", "x", "x", []string{"b"}, []string{"x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked = nil
			entries, before := reachPrompt([]client.HistoryEntry{entry("b", tc.role)}, tc.before, older)
			if before != tc.wantBefore || !slices.Equal(ids(entries), tc.want) || !slices.Equal(asked, tc.asked) {
				t.Fatalf("entries %v, before %q, asked %v", ids(entries), before, asked)
			}
		})
	}
}
