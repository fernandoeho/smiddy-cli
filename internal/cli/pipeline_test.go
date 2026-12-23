package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/fernandoeho/smiddy-cli/internal/agent"
	"github.com/fernandoeho/smiddy-cli/internal/pipeline"
	"github.com/fernandoeho/smiddy-cli/internal/project"
)

// These tests use the real framework, because its prompts, templates and gate
// checker are the contract the CLI depends on.
func framework(t *testing.T) string {
	t.Helper()
	path, set := os.LookupEnv("SMIDDY_FRAMEWORK")
	if !set {
		path = filepath.Join("..", "..", "..", "smiddy")
	}
	if _, err := os.Stat(filepath.Join(path, "tools", "gates", "check_gate.py")); err != nil {
		if set {
			t.Fatalf("SMIDDY_FRAMEWORK: %v", err)
		}
		t.Skip("needs the framework: check out fernandoeho/smiddy next to this repository, or set SMIDDY_FRAMEWORK")
	}
	return path
}

type step struct {
	tool  string
	input map[string]any
}

// script plays back tool calls per phase. Each phase run takes the next entry.
type script struct {
	t       *testing.T
	phases  map[string][][]step
	prompts []string
	current []step
}

func (s *script) Send(_ context.Context, request agent.Request) (*anthropic.Message, error) {
	if len(request.Messages) == 1 {
		prompt := request.Messages[0].OfUser.Content[0].OfText.Text
		s.prompts = append(s.prompts, prompt)
		phase := strings.Fields(prompt)[2]
		if len(s.phases[phase]) == 0 {
			return nil, fmt.Errorf("unexpected %s phase", phase)
		}
		s.current, s.phases[phase] = s.phases[phase][0], s.phases[phase][1:]
	}
	if len(s.current) == 0 {
		last, _ := json.Marshal(request.Messages[len(request.Messages)-1])
		return nil, fmt.Errorf("script ended, last result: %s", last)
	}
	next := s.current[0]
	s.current = s.current[1:]
	offered := false
	for _, tool := range request.Tools {
		offered = offered || tool.OfTool.Name == next.tool
	}
	if !offered {
		return nil, fmt.Errorf("tool %s is not offered in this phase", next.tool)
	}
	input, _ := json.Marshal(next.input)
	var message anthropic.Message
	err := json.Unmarshal(fmt.Appendf(nil, `{"id":"m","type":"message","role":"assistant","model":"x","stop_reason":"tool_use",
		"content":[{"type":"tool_use","id":"t","name":%q,"input":%s}],"usage":{"input_tokens":1000000,"output_tokens":0}}`, next.tool, input), &message)
	return &message, err
}

type fixture struct {
	*testing.T
	dir    string
	spec   *project.Spec
	runner *pipeline.Runner
	script *script
}

func setup(t *testing.T, bug bool) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := install(framework(t), dir, false, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	p, err := project.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.Config.TestCommand = "test -f fixed.txt"
	if runtime.GOOS == "windows" {
		p.Config.TestCommand = "if exist fixed.txt (exit 0) else (exit 1)"
	}
	spec, err := p.NewSpec("CSV Export!", "Let users export rows.", bug)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{T: t, dir: dir, spec: spec, script: &script{t: t, phases: map[string][][]step{}}}
	f.runner = &pipeline.Runner{Project: p, Spec: spec, Model: f.script, Printf: t.Logf,
		Continue: func(string) (bool, error) { return true, nil }}
	return f
}

func (f *fixture) phase(name string, steps ...step) {
	f.script.phases[name] = append(f.script.phases[name], steps)
}

func (f *fixture) edit(old, new string) step {
	return step{"edit_file", map[string]any{"path": ".smiddy/specs/" + f.spec.Name + "/" + f.spec.State.Spec, "old_text": old, "new_text": new}}
}

func (f *fixture) reload() project.State {
	f.Helper()
	spec, err := f.runner.Project.Spec(f.spec.Name)
	if err != nil {
		f.Fatal(err)
	}
	return spec.State
}

func (f *fixture) read(name string) string {
	f.Helper()
	data, err := os.ReadFile(f.spec.Path(name))
	if err != nil {
		f.Fatal(err)
	}
	return string(data)
}

func write(path string) step {
	return step{"write_file", map[string]any{"path": path, "content": "x"}}
}

var complete = step{"complete_phase", map[string]any{"summary": "ok"}}

func review(decision, blocking string, criteria ...string) step {
	report := "## Review Report: Export\n\n**Decision:** " + decision + "\n\n### Acceptance Criteria Status\n| AC | Status | Notes |\n|---|---|---|\n"
	for _, criterion := range criteria {
		report += "| " + criterion + " | Satisfied | |\n"
	}
	report += "\n### Blocking Issues\n" + blocking + "\n\n### Non-Blocking Issues\nNone\n\n### Standards Candidates\nNone\n"
	return step{"submit_review", map[string]any{"decision": decision, "report": report}}
}

func (f *fixture) requirements() []step {
	return []step{
		f.edit("_One paragraph. What user pain or system gap does this address? Why now?_", "Users retype rows."),
		f.edit("- [ ] Goal 1\n- [ ] Goal 2", "- [ ] Export works"),
		f.edit("- Non-goal 1 — _why it is out of scope_", "- PDF, nobody asked"),
		f.edit("_Add one block per story._", "As a user, I want to export, so that I can share.\n\nAs an admin, I want a log, so that I can audit."),
		f.edit("| AC-1 | |", "| AC-1 | Exports all rows |"),
		f.edit("| AC-2 | |", "| AC-2 | Logs each export |"),
		f.edit("- Technical:", "- Technical: CSV"),
		complete,
	}
}

func (f *fixture) design() []step {
	return []step{
		f.edit("### Affected Components\n", "Stream rows.\n\n### Affected Components\n"),
		f.edit("| | add / modify / delete | |", "| exporter | add | |"),
		f.edit("_Describe new or changed public APIs, event schemas, or data contracts._", "`export(rows) -> bytes`"),
		complete,
	}
}

func TestFeatureWithRework(t *testing.T) {
	f := setup(t, false)
	f.phase("requirements", f.requirements()...)
	f.phase("design", append([]step{write("main.go")}, f.design()...)...) // the write must be refused
	f.phase("build", complete, write("fixed.txt"), complete)              // the first attempt fails the tests
	f.phase("review", review("Changes required", "- INCOMPLETE: no log"))
	f.phase("build", write("log.txt"), complete)
	f.phase("review", review("Approved", "- still broken", "AC-1", "AC-2"), review("Approved", "None", "AC-1", "AC-2"))
	f.phase("docs", write("README.md"), complete)

	if err := f.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	state := f.reload()
	for _, name := range project.PhaseNames {
		if state.Phase(name).Status != project.Done {
			t.Errorf("%s is %s", name, state.Phase(name).Status)
		}
	}
	if !strings.Contains(f.read(f.spec.State.Spec), "**Status:** Done") {
		t.Error("spec status was not updated")
	}
	if !strings.Contains(f.read("review-1.md"), "no log") || !strings.Contains(f.read("review.md"), "**Decision:** Approved") {
		t.Error("reviews were not kept")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "main.go")); err == nil {
		t.Error("design wrote source code")
	}
	if !strings.Contains(f.script.prompts[0], "Let users export rows.") || !strings.Contains(f.script.prompts[4], "This is rework") {
		t.Error("a prompt is missing its context")
	}
	records, err := pipeline.LoadUsage(f.runner.Project, f.spec.Name)
	if err != nil || len(records) != 7 {
		t.Errorf("%d usage records, %v", len(records), err)
	}
	if cost, ok := f.runner.Usage.Cost("claude-opus-5-6"); !ok || cost <= 0 {
		t.Errorf("cost %f %v", cost, ok)
	}
}

func TestBugFixSkipsDesign(t *testing.T) {
	f := setup(t, true)
	f.phase("requirements",
		f.edit("_Who is affected, how badly, and since when (if known)?_", "Exports lose a row."),
		f.edit("_Numbered steps, starting from a known state. Include the version or commit and any relevant configuration._", "1. Export 3 rows"),
		f.edit("_What should happen._", "3 rows"),
		f.edit("_What happens instead. Include the exact error text, without secrets or personal data._", "2 rows"),
		f.edit("| AC-1 | |", "| AC-1 | Exports all rows |"),
		complete)
	f.phase("build",
		write("fixed.txt"),
		complete, // refused: no root cause yet
		f.edit("_Filled in during Phase 03. Why it happens, with the file and function. Not a restatement of the symptom._", "Off by one in export()"),
		f.edit("_Filled in during Phase 03. The test's name and location, and confirmation that it failed before the fix._", "test_export_all"),
		complete)
	f.phase("review", review("Approved", "None", "AC-1"))
	f.phase("docs", complete)
	if err := f.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state := f.reload(); state.Phases.Design.Status != project.Skipped || state.Phases.Docs.Status != project.Done {
		t.Errorf("unexpected state: %+v", state.Phases)
	}
}

func TestBlockedPhaseResumesWithTheReason(t *testing.T) {
	f := setup(t, false)
	f.phase("requirements", f.requirements()...)
	f.phase("design", step{"report_blocked", map[string]any{"reason": "AC-1 is vague", "previous_phase_is_cause": true}})
	if err := f.runner.Run(t.Context()); !errors.Is(err, pipeline.ErrBlocked) {
		t.Fatalf("got %v", err)
	}
	if state := f.reload(); state.Phases.Requirements.Status != project.Blocked || *state.Phases.Requirements.GatePassed {
		t.Errorf("unexpected state: %+v", state.Phases)
	}

	f.phase("requirements", complete)
	f.phase("design", f.design()...)
	f.runner.Continue = func(next string) (bool, error) { return next == "design", nil }
	if err := f.runner.Run(t.Context()); !errors.Is(err, pipeline.ErrPaused) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(f.script.prompts[2], "AC-1 is vague") || strings.Contains(f.script.prompts[3], "AC-1 is vague") {
		t.Error("the reason should reach the phase that fixes it, and only that one")
	}
	if state := f.reload(); state.Pipeline.CurrentPhaseName != "build" || state.Phases.Build.Status != project.Pending {
		t.Errorf("unexpected state: %+v", state)
	}
}

func TestStopsAfterRepeatedFailures(t *testing.T) {
	f := setup(t, false)
	f.phase("requirements", complete, complete, complete, complete, complete, complete)
	if err := f.runner.Run(t.Context()); !errors.Is(err, pipeline.ErrBlocked) || !strings.Contains(err.Error(), "Problem Statement") {
		t.Fatalf("got %v", err)
	}
}

func TestReviewRoundsAreLimited(t *testing.T) {
	f := setup(t, false)
	f.runner.Project.Config.MaxIterations = 2
	f.phase("requirements", f.requirements()...)
	f.phase("design", f.design()...)
	for range 2 {
		f.phase("build", write("fixed.txt"), complete)
		f.phase("review", review("Changes required", "- no"))
	}
	if err := f.runner.Run(t.Context()); !errors.Is(err, pipeline.ErrBlocked) || !strings.Contains(err.Error(), "2 rounds") {
		t.Fatalf("got %v", err)
	}
}

func TestBuildNeedsATestCommand(t *testing.T) {
	f := setup(t, false)
	f.runner.Project.Config.TestCommand = ""
	f.phase("requirements", f.requirements()...)
	f.phase("design", f.design()...)
	if err := f.runner.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "test_command") {
		t.Fatalf("got %v", err)
	}
}

func TestUpgradeKeepsProjectFiles(t *testing.T) {
	source, dir := framework(t), t.TempDir()
	quiet := func(string, ...any) {}
	if err := install(source, dir, false, quiet); err != nil {
		t.Fatal(err)
	}
	mine := []string{"context/product.md", "governance/decisions/index.yml", "config.yml"}
	theirs := []string{"prompts/phases/02-design.md", "specs/_template.md", "governance/gates/design-to-build.md"}
	for _, name := range append(mine, theirs...) {
		if err := os.WriteFile(filepath.Join(dir, project.Dir, name), []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := install(source, dir, true, quiet); err != nil {
		t.Fatal(err)
	}
	check := func(names []string, kept bool) {
		for _, name := range names {
			data, err := os.ReadFile(filepath.Join(dir, project.Dir, name))
			if err != nil || (string(data) == "mine") != kept {
				t.Errorf("%s: kept %v, want %v (%v)", name, !kept, kept, err)
			}
		}
	}
	check(mine, true)
	check(theirs, false)
}
