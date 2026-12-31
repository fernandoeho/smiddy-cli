package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

const (
	maxReadBytes = 200_000
	maxEntries   = 1000
	maxMatches   = 200
)

// Files gives Claude access to the project directory and nothing outside it.
type Files struct {
	Root *os.Root
	// CanWrite decides which project files the current phase may change.
	// It receives a clean, lower-case, slash-separated path.
	CanWrite func(name string) bool
}

var shortName = regexp.MustCompile(`~[0-9]`)

// clean turns a path from Claude into one relative to the project.
// os.Root already blocks escapes, including through symlinks. This also rejects
// Windows spellings that would reach a protected file under another name.
func clean(name string) (string, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	if name == "" {
		name = "."
	}
	if path.IsAbs(name) || strings.ContainsAny(name, ":\x00") {
		return "", fmt.Errorf("%q must be a path relative to the project root", name)
	}
	name = path.Clean(name)
	if name == ".." || strings.HasPrefix(name, "../") {
		return "", fmt.Errorf("%q is outside the project", name)
	}
	if name != "." {
		for part := range strings.SplitSeq(name, "/") {
			if strings.TrimRight(part, ". ") != part || (runtime.GOOS == "windows" && shortName.MatchString(part)) {
				return "", fmt.Errorf("%q is not an allowed file name", name)
			}
		}
	}
	return name, nil
}

// hidden reports files Claude never sees, because their contents would be sent to the API.
func hidden(name string) bool {
	name = strings.ToLower(name)
	for part := range strings.SplitSeq(name, "/") {
		if part == ".git" {
			return true
		}
	}
	base := path.Base(name)
	switch {
	case strings.HasSuffix(base, ".example"), strings.HasSuffix(base, ".sample"), strings.HasSuffix(base, ".template"):
		return false
	case base == ".env", strings.HasPrefix(base, ".env."), strings.HasPrefix(base, "id_rsa"), strings.HasPrefix(base, "id_ed25519"):
		return true
	}
	ext := path.Ext(base)
	return ext == ".pem" || ext == ".key" || ext == ".pfx" || ext == ".p12"
}

func skipDir(name string) bool {
	switch path.Base(name) {
	case "node_modules", ".venv", "__pycache__":
		return true
	}
	return strings.EqualFold(name, ".smiddy/runs")
}

func (f *Files) readable(name string) (string, error) {
	name, err := clean(name)
	if err != nil {
		return "", err
	}
	if hidden(name) {
		return "", fmt.Errorf("%s is off limits: it may hold secrets or Git internals", name)
	}
	return name, nil
}

func (f *Files) writable(name string) (string, error) {
	name, err := f.readable(name)
	if err != nil {
		return "", err
	}
	if name == "." || !f.CanWrite(strings.ToLower(name)) {
		return "", fmt.Errorf("this phase may not change %s", name)
	}
	return name, nil
}

func (f *Files) walk(dir string, visit func(name string) error) error {
	return fs.WalkDir(f.Root.FS(), dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			if name == dir {
				return err
			}
			return nil // an unreadable subfolder should not end the listing
		}
		if entry.IsDir() {
			if name != dir && (hidden(name) || skipDir(name)) {
				return fs.SkipDir
			}
			return nil
		}
		if hidden(name) || !entry.Type().IsRegular() {
			return nil
		}
		return visit(name)
	})
}

var errLimit = errors.New("limit reached")

func (f *Files) list(_ context.Context, input json.RawMessage) (string, error) {
	var in struct{ Path string }
	if err := Decode(input, &in); err != nil {
		return "", err
	}
	dir, err := f.readable(in.Path)
	if err != nil {
		return "", err
	}
	var names []string
	err = f.walk(dir, func(name string) error {
		if len(names) == maxEntries {
			return errLimit
		}
		names = append(names, name)
		return nil
	})
	if errors.Is(err, errLimit) {
		names = append(names, fmt.Sprintf("(stopped at %d files; list a subfolder)", maxEntries))
	} else if err != nil {
		return "", err
	}
	return strings.Join(names, "\n"), nil
}

func (f *Files) read(_ context.Context, input json.RawMessage) (string, error) {
	var in struct {
		Path   string
		Offset int
		Limit  int
	}
	if err := Decode(input, &in); err != nil {
		return "", err
	}
	name, err := f.readable(in.Path)
	if err != nil {
		return "", err
	}
	data, err := f.Root.ReadFile(name)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s is not a text file", name)
	}
	if in.Offset <= 1 && in.Limit <= 0 && len(data) <= maxReadBytes {
		return string(data), nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	start := max(in.Offset, 1) - 1
	if start >= len(lines) {
		return "", fmt.Errorf("%s has only %d lines", name, len(lines))
	}
	end := len(lines)
	if in.Limit > 0 {
		end = min(start+in.Limit, end)
	}
	var out strings.Builder
	next := start
	for ; next < end && out.Len()+len(lines[next]) <= maxReadBytes; next++ {
		out.WriteString(lines[next])
	}
	if next == start {
		return "", fmt.Errorf("line %d of %s is too long to read", start+1, name)
	}
	if next < len(lines) {
		fmt.Fprintf(&out, "\n(lines %d-%d of %d; continue with offset %d)", start+1, next, len(lines), next+1)
	}
	return out.String(), nil
}

func (f *Files) search(ctx context.Context, input json.RawMessage) (string, error) {
	var in struct{ Pattern, Path string }
	if err := Decode(input, &in); err != nil {
		return "", err
	}
	pattern, err := regexp.Compile(in.Pattern)
	if err != nil {
		return "", err
	}
	dir, err := f.readable(in.Path)
	if err != nil {
		return "", err
	}
	var matches []string
	err = f.walk(dir, func(name string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		data, err := f.Root.ReadFile(name)
		if err != nil || len(data) > 2_000_000 || !utf8.Valid(data) {
			return nil // binary, generated or unreadable
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(nil, len(data)+1)
		for number := 1; scanner.Scan(); number++ {
			if line := scanner.Text(); pattern.MatchString(line) {
				if len(matches) == maxMatches {
					return errLimit
				}
				if runes := []rune(line); len(runes) > 300 {
					line = string(runes[:300]) + "..."
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", name, number, line))
			}
		}
		return nil
	})
	if errors.Is(err, errLimit) {
		matches = append(matches, fmt.Sprintf("(stopped at %d matches; narrow the pattern)", maxMatches))
	} else if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "No matches", nil
	}
	return strings.Join(matches, "\n"), nil
}

func (f *Files) write(_ context.Context, input json.RawMessage) (string, error) {
	var in struct{ Path, Content string }
	if err := Decode(input, &in); err != nil {
		return "", err
	}
	name, err := f.writable(in.Path)
	if err != nil {
		return "", err
	}
	if err := f.Root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return "", err
	}
	if err := f.Root.WriteFile(name, []byte(in.Content), 0o644); err != nil {
		return "", err
	}
	return "Wrote " + name, nil
}

func (f *Files) edit(_ context.Context, input json.RawMessage) (string, error) {
	var in struct {
		Path string
		Old  string `json:"old_text"`
		New  string `json:"new_text"`
	}
	if err := Decode(input, &in); err != nil {
		return "", err
	}
	name, err := f.writable(in.Path)
	if err != nil {
		return "", err
	}
	data, err := f.Root.ReadFile(name)
	if err != nil {
		return "", err
	}
	text := string(data)
	// Claude writes \n even when the file uses Windows line endings.
	if strings.Contains(text, "\r\n") && !strings.Contains(in.Old, "\r\n") {
		in.Old = strings.ReplaceAll(in.Old, "\n", "\r\n")
		in.New = strings.ReplaceAll(strings.ReplaceAll(in.New, "\r\n", "\n"), "\n", "\r\n")
	}
	if in.Old == "" {
		return "", errors.New("old_text is empty; use write_file to create or replace a file")
	}
	if count := strings.Count(text, in.Old); count != 1 {
		return "", fmt.Errorf("old_text must match exactly once, but it matches %d times", count)
	}
	if err := f.Root.WriteFile(name, []byte(strings.Replace(text, in.Old, in.New, 1)), 0o644); err != nil {
		return "", err
	}
	return "Edited " + name, nil
}

// Tools returns the file tools. A nil CanWrite leaves out the ones that write.
func (f *Files) Tools() []Tool {
	tools := []Tool{
		{
			Name:        "list_files",
			Description: "List the files under a project folder, including subfolders.",
			Properties:  map[string]any{"path": Text("Folder relative to the project root. Default: the whole project.")},
			Run:         f.list,
		},
		{
			Name:        "read_file",
			Description: "Read a text file. Long files are returned in parts; continue with offset.",
			Properties: map[string]any{
				"path":   Text("File relative to the project root."),
				"offset": map[string]any{"type": "integer", "description": "First line to read, starting at 1."},
				"limit":  map[string]any{"type": "integer", "description": "Number of lines to read."},
			},
			Required: []string{"path"},
			Run:      f.read,
		},
		{
			Name:        "search",
			Description: "Search file contents with an RE2 regular expression. Returns file:line: text.",
			Properties: map[string]any{
				"pattern": Text("RE2 regular expression, matched line by line."),
				"path":    Text("Folder to search. Default: the whole project."),
			},
			Required: []string{"pattern"},
			Run:      f.search,
		},
	}
	if f.CanWrite == nil {
		return tools
	}
	return append(tools,
		Tool{
			Name:        "write_file",
			Description: "Create a file or replace all of its contents. Prefer edit_file for changes to an existing file.",
			Properties:  map[string]any{"path": Text("File relative to the project root."), "content": Text("The complete new contents.")},
			Required:    []string{"path", "content"},
			Run:         f.write,
		},
		Tool{
			Name:        "edit_file",
			Description: "Replace one exact passage in an existing file. Read the file first.",
			Properties: map[string]any{
				"path":     Text("File relative to the project root."),
				"old_text": Text("The text to replace, copied exactly. It must occur once."),
				"new_text": Text("The text to put in its place."),
			},
			Required: []string{"path", "old_text", "new_text"},
			Run:      f.edit,
		})
}
