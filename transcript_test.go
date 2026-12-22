package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/sdk"
)

func TestTextAttachmentsInTranscript(t *testing.T) {
	src := contentSource{"worker", "session"}
	for _, tc := range []struct {
		name, filename, text, want string
		highlighted                bool
	}{
		{"Go", "main.go", "package main\n\nfunc main() {}\n", `>package</span>`, true},
		{"shell", "setup.sh", "echo 'hello'\n", `>echo</span>`, true},
		{"extensionless script", "setup", "#!/bin/sh\necho 'hello'\n", `>echo</span>`, true},
		{"unknown language", `notes <"draft">.unknown`, "  **literal**\n\n</file>\n<img src=x>\n```\n", "<pre><code>  **literal**\n\n&lt;/file&gt;\n&lt;img src=x&gt;\n```\n</code></pre>", false},
		{"large file", "large.go", "package main\n" + strings.Repeat("// a long comment\n", 4096), "<pre><code>package main\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := fmt.Sprintf("<file name=%q>\n%s\n</file>", tc.filename, tc.text)
			// A prompt with only an attachment still gets a transcript row.
			data, err := json.Marshal(sdk.Message{Role: "user", Content: []ai.ContentBlock{
				{Type: ai.ContentBlockText}, {Type: ai.ContentBlockText, Text: file},
			}})
			if err != nil {
				t.Fatal(err)
			}
			rows := src.transcript([]client.HistoryEntry{{EntryID: "attached", Message: data}}, liveActivity{})
			if len(rows) != 1 {
				t.Fatalf("expected one user message, got %d", len(rows))
			}
			w := httptest.NewRecorder()
			render(w, "message", rows[0])
			_, body, _ := strings.Cut(w.Body.String(), `<div class="message-content"`)
			caption := "<figcaption>" + template.HTMLEscapeString(tc.filename) + "</figcaption>"
			if !strings.Contains(body, caption) || !strings.Contains(body, tc.want) || strings.Contains(body, `<img src=x>`) || strings.Contains(body, `<file name=`) {
				t.Errorf("expected a filename and literal file content, got: %.600s", body)
			}
			if strings.Contains(body, `class="chroma"`) != tc.highlighted {
				t.Errorf("expected highlighting: %t; got: %.600s", tc.highlighted, body)
			}
			if rows[0].CopyText() != file {
				t.Error("copy should still include the original file block")
			}
		})
	}
}

func TestTextAttachmentPreviewAndExpansion(t *testing.T) {
	src := contentSource{"worker", "session"}
	preview := json.RawMessage(`{"Role":"user","Content":[{"type":"text","text":"**Review this**"},{"type":"text","text":"<file name=\"main.go\">\npackage main\n"}]}`)
	full := json.RawMessage(`{"Role":"user","Content":[{"type":"text","text":"**Review this**"},{"type":"text","text":"<file name=\"main.go\">\npackage main\n\nfunc main() {}\n\n</file>"}]}`)
	rows := src.transcript([]client.HistoryEntry{{EntryID: "attached", Message: preview, Truncated: true}}, liveActivity{})
	if len(rows) != 1 {
		t.Fatalf("expected one user message, got %d", len(rows))
	}
	w := httptest.NewRecorder()
	render(w, "message", rows[0])
	for _, want := range []string{"<strong>Review this</strong>", "<figcaption>main.go</figcaption>", ">package</span>", "Show full content"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("preview missing %q", want)
		}
	}
	expanded, err := src.expand(full, client.EntryContentRequest{EntryID: "attached"}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	render(w, "content-expanded", expanded)
	for _, want := range []string{"<strong>Review this</strong>", "<figcaption>main.go</figcaption>", ">func</span>"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("expanded message missing %q", want)
		}
	}
}

func TestUserMessageRestoresAtReferences(t *testing.T) {
	src := contentSource{"worker", "session"}
	msg := sdk.Message{Role: "user", Content: []ai.ContentBlock{
		{Type: ai.ContentBlockText, Text: `look at <file name="main.go">[attached]</file> and <directory name="/src/web">` + "\n" + `</directory>`},
		{Type: ai.ContentBlockText, Text: "<file name=\"main.go\">\npackage main\n</file>"},
	}}
	got := src.userMessage("e", msg, false)
	if want := "look at `@main.go` and `@/src/web`"; got.Text != want {
		t.Fatalf("Text = %q, want %q", got.Text, want)
	}
	if html := string(renderMarkdown(got.Text)); !strings.Contains(html, "<code>@main.go</code>") {
		t.Fatalf("rendered %q", html)
	}
	if copied := got.CopyText(); !strings.HasPrefix(copied, "look at @main.go and @/src/web\n\n<file") {
		t.Fatalf("CopyText = %q", copied)
	}
	if len(got.Attachments) != 1 || got.Attachments[0].Name != "main.go" {
		t.Fatalf("Attachments = %+v", got.Attachments)
	}
}
