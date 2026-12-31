package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type modelFunc func(Request) (*anthropic.Message, error)

func (f modelFunc) Send(_ context.Context, request Request) (*anthropic.Message, error) {
	return f(request)
}

func message(t *testing.T, stop, content string) *anthropic.Message {
	t.Helper()
	var out anthropic.Message
	data := fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":%q,"content":[%s],"usage":{"input_tokens":1,"output_tokens":2}}`, stop, content)
	if err := json.Unmarshal([]byte(data), &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

func session(model Model, tools ...Tool) *Session {
	return &Session{Model: model, Tools: tools, MaxTurns: 6, Log: io.Discard, Progress: func(string) {}}
}

func TestClaudeStreamsAToolCall(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read_file","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`,
			`{"type":"message_stop"}`,
		} {
			var kind struct{ Type string }
			_ = json.Unmarshal([]byte(event), &kind)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind.Type, event)
		}
	}))
	defer server.Close()

	claude := NewClaude("claude-opus-5-6", "medium", option.WithBaseURL(server.URL), option.WithAPIKey("test"))
	response, err := claude.Send(t.Context(), Request{System: "s", Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("hi"))}})
	if err != nil {
		t.Fatal(err)
	}
	call, ok := response.Content[0].AsAny().(anthropic.ToolUseBlock)
	if !ok || call.JSON.Input.Raw() != `{"path":"a.go"}` {
		t.Fatalf("unexpected content: %s", response.RawJSON())
	}
	if response.Usage.OutputTokens != 7 || response.Usage.CacheReadInputTokens != 5 {
		t.Errorf("unexpected usage: %+v", response.Usage)
	}
	if body["stream"] != true || body["cache_control"] == nil || body["output_config"].(map[string]any)["effort"] != "medium" {
		t.Errorf("unexpected request: %v", body)
	}
}

func TestClaudeExplainsAMissingSignIn(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"no key"}}`)
	}))
	defer server.Close()
	_, err := NewClaude("x", "", option.WithBaseURL(server.URL), option.WithAPIKey("wrong")).Send(t.Context(), Request{})
	if err == nil || !strings.Contains(err.Error(), "ant auth login") {
		t.Errorf("got %v", err)
	}
}

func TestLoopReturnsToolErrorsToClaude(t *testing.T) {
	calls := 0
	tool := Tool{Name: "finish", Final: true, Run: func(context.Context, json.RawMessage) (string, error) {
		if calls++; calls == 1 {
			return "", errors.New("not yet")
		}
		return "ok", nil
	}}
	s := session(modelFunc(func(request Request) (*anthropic.Message, error) {
		if len(request.Messages) == 3 {
			data, _ := json.Marshal(request.Messages[2])
			if !strings.Contains(string(data), "not yet") || !strings.Contains(string(data), `"is_error":true`) {
				t.Errorf("tool error was not returned: %s", data)
			}
		}
		return message(t, "tool_use", `{"type":"tool_use","id":"a","name":"finish","input":{}}`), nil
	}), tool)
	if err := s.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || s.Usage.Output != 4 {
		t.Errorf("calls %d, usage %+v", calls, s.Usage)
	}
}

func TestLoopStops(t *testing.T) {
	for stop, want := range map[string]string{
		"end_turn":   "without finishing",
		"max_tokens": "cut off",
		"refusal":    "declined",
		"other":      "unexpectedly",
	} {
		t.Run(stop, func(t *testing.T) {
			ran := false
			tool := Tool{Name: "finish", Final: true, Run: func(context.Context, json.RawMessage) (string, error) { ran = true; return "", nil }}
			content := `{"type":"text","text":"COMPLETE"}`
			if stop != "end_turn" {
				content = `{"type":"tool_use","id":"a","name":"finish","input":{}}`
			}
			err := session(modelFunc(func(Request) (*anthropic.Message, error) { return message(t, stop, content), nil }), tool).Run(t.Context())
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want %q", err, want)
			}
			if ran {
				t.Error("ran a tool from an unfinished response")
			}
		})
	}
}

func testFiles(t *testing.T) (*Files, string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"main.go": "one\ntwo\nthree\n", "win.txt": "a\r\nb\r\n", ".env": "SECRET=1", ".env.example": "SECRET=",
		".git/config": "x", ".smiddy/config.yml": "x", "certs/server.key": "x",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &Files{Root: root, CanWrite: func(name string) bool { return !strings.HasPrefix(name, ".smiddy") }}, dir
}

func call(files *Files, name string, input map[string]any) (string, error) {
	data, _ := json.Marshal(input)
	for _, tool := range files.Tools() {
		if tool.Name == name {
			return tool.Run(context.Background(), data)
		}
	}
	return "", errors.New("no such tool")
}

func TestFilesBlocksProtectedPaths(t *testing.T) {
	files, dir := testFiles(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../x", "a/../../x", "/etc/passwd", outside, ".env", ".ENV", ".env.local", ".git/config", ".GIT/hooks/x", "certs/server.key", ".git./config", "main.go::$DATA"} {
		if output, err := call(files, "read_file", map[string]any{"path": name}); err == nil {
			t.Errorf("read %s: %q", name, output)
		}
		if _, err := call(files, "write_file", map[string]any{"path": name, "content": "x"}); err == nil {
			t.Errorf("wrote %s", name)
		}
	}
	for _, name := range []string{".smiddy/config.yml", ".Smiddy/config.yml", `.smiddy\config.yml`, "x/../.smiddy/config.yml"} {
		if _, err := call(files, "write_file", map[string]any{"path": name, "content": "x"}); err == nil {
			t.Errorf("wrote %s", name)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err == nil {
		if _, err := call(files, "read_file", map[string]any{"path": "link.txt"}); err == nil {
			t.Error("followed a link out of the project")
		}
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
}

func TestFilesReadSearchAndEdit(t *testing.T) {
	files, dir := testFiles(t)
	list, err := call(files, "list_files", nil)
	if err != nil || strings.Contains(list, ".env\n") || strings.Contains(list, ".git/") || !strings.Contains(list, ".env.example") {
		t.Errorf("list: %q, %v", list, err)
	}
	if part, err := call(files, "read_file", map[string]any{"path": "main.go", "offset": 2, "limit": 1}); err != nil || !strings.HasPrefix(part, "two\n") || !strings.Contains(part, "offset 3") {
		t.Errorf("read: %q, %v", part, err)
	}
	if found, err := call(files, "search", map[string]any{"pattern": "^t|SECRET"}); err != nil || found != ".env.example:1: SECRET=\nmain.go:2: two\nmain.go:3: three" {
		t.Errorf("search: %q, %v", found, err)
	}
	if _, err := call(files, "edit_file", map[string]any{"path": "win.txt", "old_text": "a\nb", "new_text": "c\nd"}); err != nil {
		t.Error(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "win.txt")); string(data) != "c\r\nd\r\n" {
		t.Errorf("line endings changed: %q", data)
	}
	if _, err := call(files, "edit_file", map[string]any{"path": "main.go", "old_text": "t", "new_text": "x"}); err == nil {
		t.Error("ambiguous edit was applied")
	}
}

func TestRunTestsHidesCredentials(t *testing.T) {
	t.Setenv("SMIDDY_TEST_SECRET", "hunter2")
	command, fail := `echo "[$SMIDDY_TEST_SECRET]"`, "exit 3"
	if runtime.GOOS == "windows" {
		command = `echo "[%SMIDDY_TEST_SECRET%]"`
	}
	passed, output, err := RunTests(t.Context(), t.TempDir(), command, []string{"smiddy_test_secret"})
	if err != nil || !passed || strings.Contains(output, "hunter2") || !strings.Contains(output, "[") {
		t.Errorf("%v %q %v", passed, output, err)
	}
	if passed, _, err := RunTests(t.Context(), t.TempDir(), fail, nil); passed || err != nil {
		t.Errorf("failing command: %v %v", passed, err)
	}
}

func TestKnowledgeBase(t *testing.T) {
	type note struct {
		Brain string `json:"brain"`
		Live  bool   `json:"live,omitempty"`
	}
	var captured []note
	server := mcp.NewServer(&mcp.Implementation{Name: "brains", Version: "1"}, nil)
	echo := func(_ context.Context, _ *mcp.CallToolRequest, in note) (*mcp.CallToolResult, any, error) {
		captured = append(captured, in)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "saved " + in.Brain}}}, nil, nil
	}
	for _, name := range []string{"get_brain", "search_brain", "capture_note", "edit_note"} {
		mcp.AddTool(server, &mcp.Tool{Name: name}, echo)
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("X-Brains") != "a,b" {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer web.Close()

	if _, err := ConnectKnowledgeBase(t.Context(), "http://example.com/mcp", "token", nil); err == nil {
		t.Error("sent a token over plain http")
	}
	if _, err := ConnectKnowledgeBase(t.Context(), web.URL, "wrong", nil); err == nil {
		t.Error("connected without a valid token")
	}
	kb, err := ConnectKnowledgeBase(t.Context(), web.URL, "token", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	defer kb.Close()
	if tools := kb.Tools(false); len(tools) != 2 {
		t.Errorf("read-only access exposes %d tools", len(tools))
	}
	tools := kb.Tools(true)
	capture := tools[len(tools)-1]
	if _, ok := capture.Properties["live"]; ok || capture.Name != "capture_note" || len(tools) != 3 {
		t.Errorf("unexpected tools: %+v", tools)
	}
	output, err := capture.Run(t.Context(), json.RawMessage(`{"brain":"a","live":true}`))
	if err != nil || output != "saved a" || captured[0].Live {
		t.Errorf("%q %v %+v", output, err, captured)
	}
}
