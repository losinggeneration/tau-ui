package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/sdk"
)

type message struct {
	ID, Role, Text, Full string
	Attachments          []messageAttachment
	copyText             string
	Live                 bool
	Run                  *execution
	// OOB morphs the row into its place on the page from a feed poll.
	OOB bool
	// first and last are the history entries that made the row and last
	// changed it. Live progress counts as later than any entry.
	first, last int
}

type messageAttachment struct{ Name, Text, ImageURL string }

// CopyText returns the original message text, including any text attachment blocks.
func (m message) CopyText() string { return cmp.Or(m.copyText, m.Text) }

type contentSource struct{ Worker, Session string }

func (s contentSource) link(entry, kind, part string, index *int) string {
	q := url.Values{"session": {s.Session}, "entry": {entry}}
	if kind != "" {
		q.Set("live", kind)
	}
	if part != "" {
		q.Set("part", part)
	}
	if index != nil {
		q.Set("index", strconv.Itoa(*index))
	}
	return "/worker/" + url.PathEscape(s.Worker) + "/content?" + q.Encode()
}

type liveItem struct {
	ID, Name, Role, Input, Text, Progress string
	Truncated                             bool
}

type liveActivity struct {
	Messages, Tools, Bash []liveItem
	UsageLimitWait        *usageLimitWait `json:"usage_limit_wait"`
}

// usageLimitWait is set while the worker sleeps until a provider limit resets.
type usageLimitWait struct {
	Provider string `json:"provider"`
	ResetsAt string `json:"resets_at"`
}

type argument struct{ Label, Value string }

type execution struct {
	Name, Narration, Command, Output, Status string
	Arguments                                []argument
	InputFull, OutputFull                    string
	ResultOnly, Truncated                    bool
}

// FailureSummary shows the first line of a failed tool's output in the collapsed row.
func (run execution) FailureSummary() string {
	if run.Status != "Failed" {
		return ""
	}
	if output := plain(run.Output); output != "" {
		line, _, _ := strings.Cut(output, "\n")
		for i := range line {
			if i >= 240 {
				return line[:i] + "…"
			}
		}
		return line
	}
	if run.OutputFull != "" {
		return "Expand to see the full result."
	}
	return "Tau did not provide an error message."
}

func executionInput(name string, input json.RawMessage) *execution {
	run := &execution{Name: name}
	var args map[string]any
	if json.Unmarshal(input, &args) != nil {
		// A live snapshot can include only the tail of a long input.
		run.Truncated = len(input) != 0
		return run
	}
	if command, ok := args["command"].(string); ok {
		run.Command = command
		delete(args, "command")
	}
	var add func(string, any, int)
	add = func(label string, value any, depth int) {
		if len(run.Arguments) >= 32 || depth > 6 {
			run.Truncated = true
			return
		}
		switch value := value.(type) {
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(value)) {
				add(label+" › "+key, value[key], depth+1)
			}
		case []any:
			for i, item := range value {
				add(fmt.Sprintf("%s %d", label, i+1), item, depth+1)
			}
		case nil:
			run.Arguments = append(run.Arguments, argument{label, "—"})
		default:
			run.Arguments = append(run.Arguments, argument{label, fmt.Sprint(value)})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(args)) {
		add(key, args[key], 0)
	}
	return run
}

func contentText(block ai.ContentBlock) string {
	if block.Type == ai.ContentBlockText {
		return block.Text
	}
	return ""
}

func messageText(msg sdk.Message) string {
	if len(msg.Content) == 0 {
		return strings.TrimSpace(msg.Text)
	}
	var out strings.Builder
	for _, block := range msg.Content {
		out.WriteString(contentText(block))
	}
	return strings.TrimSpace(out.String())
}

func toolOutput(msg sdk.Message) string {
	output := cmp.Or(messageText(msg), strings.TrimSpace(msg.Text))
	reason := strings.TrimSpace(msg.ErrorMessage)
	if !msg.IsError || reason == "" || output == reason || strings.HasPrefix(output, reason+"\n") {
		return output
	}
	if output == "" {
		return reason
	}
	return reason + "\n\n" + output
}

const fileMarkerPrefix = `<file name=`

func imageMarker(text string) (string, bool) {
	file, ok := strings.CutPrefix(text, fileMarkerPrefix)
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(file, `>[image content]</file>`)
	if !ok {
		return "", false
	}
	alt, err := strconv.Unquote(name)
	return alt, err == nil
}

// Tau stores each text attachment in its own block. A history preview can cut off the closing tag.
func textAttachment(text string, preview bool) (messageAttachment, bool) {
	file, ok := strings.CutPrefix(text, fileMarkerPrefix)
	if !ok {
		return messageAttachment{}, false
	}
	quoted, body, ok := strings.Cut(file, ">\n")
	if !ok || !strings.HasPrefix(quoted, `"`) {
		return messageAttachment{}, false
	}
	name, err := strconv.Unquote(quoted)
	if err != nil || name == "" {
		return messageAttachment{}, false
	}
	body, closed := strings.CutSuffix(body, "\n</file>")
	return messageAttachment{Name: name, Text: body}, closed || preview
}

// Tau swaps each @path in a prompt for a tag the Markdown renderer drops, so
// the reference would vanish from the bubble. Put the @path back.
var refPlaceholder = regexp.MustCompile(`<file name=("(?:[^"\\]|\\.)*")>\[(?:attached|image content)\]</file>|<directory name=("(?:[^"\\]|\\.)*")>\n</directory>`)

func restoreRefs(text string, code bool) string {
	return refPlaceholder.ReplaceAllStringFunc(text, func(tag string) string {
		m := refPlaceholder.FindStringSubmatch(tag)
		path, err := strconv.Unquote(m[1] + m[2])
		if err != nil {
			return tag
		}
		if code {
			return "`@" + path + "`"
		}
		return "@" + path
	})
}

func (src contentSource) userMessage(entry string, msg sdk.Message, preview bool) message {
	bubble := message{ID: "entry:" + entry, Role: "user"}
	var text, copyText []string
	var imageIndex int
	addImage := func(block ai.ContentBlock, alt string) {
		if alt == "" {
			alt = "Attached image"
		}
		if rasterMIME(block.MimeType) {
			bubble.Attachments = append(bubble.Attachments, messageAttachment{Name: alt, ImageURL: src.link(entry, "", "image", &imageIndex)})
		}
		imageIndex++
	}
	for i, block := range msg.Content {
		switch block.Type {
		case ai.ContentBlockText:
			if i+1 < len(msg.Content) && msg.Content[i+1].Type == ai.ContentBlockImage {
				if _, marker := imageMarker(block.Text); marker {
					continue
				}
			}
			if strings.TrimSpace(block.Text) != "" {
				if file, ok := textAttachment(block.Text, preview); ok {
					copyText = append(copyText, block.Text)
					bubble.Attachments = append(bubble.Attachments, file)
				} else {
					copyText = append(copyText, restoreRefs(block.Text, false))
					text = append(text, restoreRefs(block.Text, true))
				}
			}
		case ai.ContentBlockImage:
			var alt string
			if i > 0 {
				alt, _ = imageMarker(msg.Content[i-1].Text)
			}
			addImage(block, alt)
		}
	}
	if imageIndex == 0 {
		for _, block := range msg.Images {
			if block.Type == ai.ContentBlockImage {
				addImage(block, "")
			}
		}
	}
	if len(msg.Content) == 0 {
		bubble.Text = strings.TrimSpace(msg.Text)
	} else {
		bubble.Text = strings.Join(text, "\n\n")
		if copied := strings.Join(copyText, "\n\n"); copied != bubble.Text {
			bubble.copyText = copied
		}
	}
	return bubble
}

func (src contentSource) transcript(entries []client.HistoryEntry, live liveActivity) []message {
	var out []message
	calls := make(map[string]*execution)
	rows := make(map[string]int) // A call's row in out, for its result to update.
	for n, entry := range entries {
		id := "entry:" + entry.EntryID
		start := len(out)
		if entry.Omitted {
			out = append(out, message{ID: id, Role: "note", Full: src.link(entry.EntryID, "", "", nil), first: n, last: n})
			continue
		}
		var msg sdk.Message
		if json.Unmarshal(entry.Message, &msg) != nil {
			continue
		}
		switch msg.Role {
		case "user":
			bubble := src.userMessage(entry.EntryID, msg, entry.Truncated)
			if entry.Truncated {
				bubble.Full = src.link(entry.EntryID, "", "", nil)
			}
			if bubble.Text != "" || len(bubble.Attachments) != 0 || bubble.Full != "" {
				out = append(out, bubble)
			}
		case "assistant":
			if len(msg.Content) == 0 {
				bubble := message{ID: id, Role: msg.Role, Text: messageText(msg)}
				if entry.Truncated {
					bubble.Full = src.link(entry.EntryID, "", "", nil)
				}
				if bubble.Text != "" || bubble.Full != "" {
					out = append(out, bubble)
				}
				break
			}
			narration := -1
			for i, block := range msg.Content {
				key := fmt.Sprintf("%s:%d", id, i)
				if block.Type == ai.ContentBlockToolCall {
					run := executionInput(block.Name, block.Arguments)
					if entry.Truncated || run.Truncated {
						run.InputFull = src.link(entry.EntryID, "", "call", &i)
					}
					if narration >= 0 {
						run.Narration = out[narration].Text
						out = out[:narration]
						narration = -1
					}
					if block.ID != "" {
						key = "tool:" + block.ID
						calls[block.ID] = run
						rows[block.ID] = len(out)
					}
					out = append(out, message{ID: key, Run: run})
				} else if text := strings.TrimSpace(contentText(block)); text != "" {
					narration = -1
					if msg.Role == "assistant" && block.Type == ai.ContentBlockText {
						narration = len(out)
					}
					bubble := message{ID: key, Role: msg.Role, Text: text}
					if entry.Truncated {
						bubble.Full = src.link(entry.EntryID, "", "text", &i)
					}
					out = append(out, bubble)
				}
			}
		case "tool", "toolResult":
			run := calls[msg.ToolCallID]
			if run == nil {
				run = &execution{Name: msg.ToolName, ResultOnly: true}
				if msg.ToolCallID != "" {
					id = "tool:" + msg.ToolCallID
					calls[msg.ToolCallID] = run
					rows[msg.ToolCallID] = len(out)
				}
				out = append(out, message{ID: id, Run: run})
			} else if row, ok := rows[msg.ToolCallID]; ok {
				out[row].last = n
			}
			run.Output, run.Status = toolOutput(msg), "Done"
			if entry.Truncated {
				run.OutputFull = src.link(entry.EntryID, "", "output", nil)
			}
			if msg.IsError {
				run.Status = "Failed"
			}
		case "custom":
			if msg.CustomType != sdk.BashExecutionCustomType {
				continue
			}
			details, err := json.Marshal(msg.Details)
			if err != nil {
				continue
			}
			var bash sdk.BashExecution
			if json.Unmarshal(details, &bash) != nil || bash.Command == "" {
				continue
			}
			run := &execution{Name: "Shell", Command: bash.Command, Output: bash.Output, Truncated: bash.Truncated, Status: "Done"}
			if entry.Truncated {
				run.OutputFull = src.link(entry.EntryID, "", "output", nil)
			}
			if bash.Cancelled {
				run.Status = "Canceled"
			} else if bash.ExitCode != 0 {
				run.Status = fmt.Sprintf("Exit %d", bash.ExitCode)
			}
			out = append(out, message{ID: id, Run: run})
		}
		if msg.Role == "assistant" && msg.ErrorMessage != "" && messageText(msg) == "" {
			out = append(out, message{ID: id + ":error", Role: "error", Text: msg.ErrorMessage})
		}
		for i := start; i < len(out); i++ {
			out[i].first, out[i].last = n, n
		}
	}
	for _, tool := range live.Tools {
		run := calls[tool.ID]
		if run == nil {
			run = executionInput(tool.Name, json.RawMessage(tool.Input))
			out = append(out, message{ID: "tool:" + tool.ID, Run: run, Live: true})
		} else if run.Status == "" {
			out[rows[tool.ID]].last = len(entries)
		}
		if run.Status == "" {
			run.Output, run.Status = tool.Progress, "Running"
			if tool.Truncated || run.Truncated {
				run.OutputFull = src.link(tool.ID, "tool", "output", nil)
			}
		}
	}
	for _, bash := range live.Bash {
		run := &execution{Name: "Shell", Command: bash.Input, Output: bash.Text, Status: "Running"}
		if bash.Truncated {
			run.OutputFull = src.link(bash.ID, "bash", "output", nil)
		}
		out = append(out, message{ID: "bash:" + bash.ID, Live: true, Run: run})
	}
	for _, msg := range live.Messages {
		if msg.Role == "assistant" && msg.Text != "" {
			bubble := message{ID: "live:" + msg.ID, Role: msg.Role, Text: msg.Text, Live: true}
			if msg.Truncated {
				bubble.Full = src.link(msg.ID, "message", "", nil)
			}
			out = append(out, bubble)
		}
	}
	return out
}
