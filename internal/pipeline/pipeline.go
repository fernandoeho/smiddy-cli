// Package pipeline runs a spec through the Smiddy phases.
//
// The state file, spec status, gates and approvals are handled here, not by
// Claude, so a phase only counts as done when the checks say so.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fernandoeho/smiddy-cli/internal/agent"
	"github.com/fernandoeho/smiddy-cli/internal/project"
)

// Runner runs one spec.
type Runner struct {
	Project *project.Project
	Spec    *project.Spec
	Model   agent.Model
	// Knowledge is nil when no knowledge base is configured or reachable.
	Knowledge *agent.KnowledgeBase
	// Ask puts a question from Claude to the user. It is nil when nobody can answer.
	Ask func(question string) (string, error)
	// Continue asks whether to go on to the next phase.
	Continue func(next string) (bool, error)
	Printf   func(format string, args ...any)
	Usage    agent.Usage
}

// ErrBlocked means the pipeline stopped and needs a person.
var ErrBlocked = errors.New("blocked")

// ErrPaused means the user chose to stop between phases.
var ErrPaused = errors.New("paused")

const (
	maxRejections = 5
	blockedFile   = "blocked.md"
)

// Run continues from the saved state until the spec is done or something needs a person.
func (r *Runner) Run(ctx context.Context) error {
	if err := r.recover(); err != nil {
		return err
	}
	rounds := 0
	for !r.Spec.Done() {
		phase := r.Spec.State.Pipeline.CurrentPhaseName
		if phase != "requirements" && phase != "design" && strings.TrimSpace(r.Project.Config.TestCommand) == "" {
			return errors.New("set test_command in .smiddy/config.yml first; the Build, Review and Docs phases use it to check the work")
		}
		if err := r.runPhase(ctx, phase); err != nil {
			return err
		}
		if phase == "review" && r.reworking() {
			if rounds++; rounds >= r.Project.Config.MaxIterations {
				return fmt.Errorf("%w: the review still requests changes after %d rounds. See %s", ErrBlocked, rounds, r.Spec.Path(project.ReviewFile))
			}
			r.Printf("Review requested changes. Going back to build.\n")
			continue
		}
		if r.Spec.Done() {
			break
		}
		next := r.Spec.State.Pipeline.CurrentPhaseName
		ok, err := r.Continue(next)
		if err != nil {
			return err
		}
		if !ok {
			return ErrPaused
		}
	}
	return nil
}

// reworking reports whether Build is resolving a review that requested changes.
func (r *Runner) reworking() bool {
	state := &r.Spec.State
	return state.Phases.Review.Status == project.Blocked && state.Pipeline.CurrentPhaseName == "build"
}

// recover turns a state left by an interrupted or blocked run into one a phase can start from.
// It follows the same rules as the framework's resume prompt.
func (r *Runner) recover() error {
	state := &r.Spec.State
	if r.Spec.Done() || r.reworking() {
		return nil
	}
	for _, name := range project.PhaseNames {
		if state.Phase(name).Status == project.Blocked {
			state.Phase(name).Status = project.InProgress
			state.Phase(name).CompletedAt = nil
			state.SetCurrent(name)
			return r.Spec.Save()
		}
	}
	current := state.Pipeline.CurrentPhaseName
	if status := state.Phase(current).Status; status == project.Done || status == project.Skipped {
		state.SetCurrent(r.next(current))
		return r.Spec.Save()
	}
	return nil
}

func (r *Runner) next(phase string) string {
	i := slices.Index(project.PhaseNames, phase) + 1
	for r.Spec.State.Phase(project.PhaseNames[i]).Status == project.Skipped {
		i++
	}
	return project.PhaseNames[i]
}

func (r *Runner) previous(phase string) string {
	i := slices.Index(project.PhaseNames, phase) - 1
	for i > 0 && r.Spec.State.Phase(project.PhaseNames[i]).Status == project.Skipped {
		i--
	}
	if i < 0 {
		return ""
	}
	return project.PhaseNames[i]
}

// exitGate is the gate that a finished phase has to pass.
func (r *Runner) exitGate(phase string) string {
	switch phase {
	case "requirements":
		if r.Spec.State.Workflow == project.BugFix {
			return "requirements-to-build"
		}
		return "requirements-to-design"
	case "design":
		return "design-to-build"
	case "build":
		return "build-to-review"
	case "review":
		return "review-to-docs"
	}
	return ""
}

func (r *Runner) runPhase(ctx context.Context, phase string) (err error) {
	state := r.Spec.State.Phase(phase)
	rework := phase == "build" && r.reworking()
	if state.Status == project.Pending {
		today := project.Today()
		state.StartedAt = &today
	}
	state.Status = project.InProgress
	if err := r.Spec.Save(); err != nil {
		return err
	}
	if phase == "review" {
		if err := r.archiveReview(); err != nil {
			return err
		}
	}

	system, err := r.systemPrompt(phase)
	if err != nil {
		return err
	}
	prompt, err := r.phasePrompt(phase, rework)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(r.Project.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	log, err := r.openLog(phase)
	if err != nil {
		return err
	}
	defer log.Close()

	r.Printf("\n%s\n", strings.ToUpper(phase))
	session := &agent.Session{
		Model:    r.Model,
		System:   system,
		Prompt:   prompt,
		Tools:    r.tools(phase, root),
		MaxTurns: r.Project.Config.MaxTurns,
		Log:      log,
		Progress: func(line string) { r.Printf("  %s\n", line) },
	}
	err = session.Run(ctx)
	r.Usage.Add(session.Usage)
	return errors.Join(err, r.recordUsage(phase, session.Usage))
}

// archiveReview keeps earlier reviews as review-1.md, review-2.md and so on.
func (r *Runner) archiveReview() error {
	current := r.Spec.Path(project.ReviewFile)
	if _, err := os.Stat(current); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for n := 1; ; n++ {
		archived := r.Spec.Path(fmt.Sprintf("review-%d.md", n))
		if _, err := os.Stat(archived); errors.Is(err, os.ErrNotExist) {
			return os.Rename(current, archived)
		} else if err != nil {
			return err
		}
	}
}

func (r *Runner) tools(phase string, root *os.Root) []agent.Tool {
	files := &agent.Files{Root: root}
	if phase != "review" {
		files.CanWrite = r.canWrite(phase)
	}
	tools := files.Tools()
	if phase == "build" || phase == "review" || phase == "docs" {
		tools = append(tools, agent.Tool{
			Name:        "run_tests",
			Description: "Run the project's test command (" + r.Project.Config.TestCommand + ") and return its output.",
			Properties:  map[string]any{},
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				passed, output, err := r.runTests(ctx)
				if err != nil {
					return "", err
				}
				if passed {
					return "PASSED\n" + output, nil
				}
				return "FAILED\n" + output, nil
			},
		})
	}
	if r.Ask != nil {
		tools = append(tools, agent.Tool{
			Name:        "ask_user",
			Description: "Ask the user a question and wait for the answer. Ask only what you cannot find out yourself, and group related questions.",
			Properties:  map[string]any{"question": agent.Text("The question.")},
			Required:    []string{"question"},
			Run: func(_ context.Context, input json.RawMessage) (string, error) {
				var in struct{ Question string }
				if err := agent.Decode(input, &in); err != nil {
					return "", err
				}
				return r.Ask(in.Question)
			},
		})
	}
	if r.Knowledge != nil && phase != "build" && phase != "review" {
		tools = append(tools, r.Knowledge.Tools(phase == "docs" && r.Project.Config.KnowledgeBase.ProposeNotes)...)
	}
	if phase == "review" {
		tools = append(tools, r.submitReview())
	} else {
		tools = append(tools, r.completePhase(phase))
	}
	return append(tools, r.reportBlocked(phase))
}

func (r *Runner) runTests(ctx context.Context) (bool, string, error) {
	return agent.RunTests(ctx, r.Project.Root, r.Project.Config.TestCommand,
		[]string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", r.Project.Config.KnowledgeBase.TokenEnv})
}

// canWrite limits each phase to the files it is responsible for.
func (r *Runner) canWrite(phase string) func(string) bool {
	spec := strings.ToLower(fmt.Sprintf("%s/specs/%s/%s", project.Dir, r.Spec.Name, r.Spec.State.Spec))
	var folders []string
	switch phase {
	case "design":
		folders = []string{".smiddy/governance/decisions/", ".smiddy/context/architecture.md"}
	case "docs":
		folders = []string{".smiddy/governance/decisions/", ".smiddy/governance/standards/", ".smiddy/context/architecture.md"}
	}
	return func(name string) bool {
		if name == spec {
			return true
		}
		if name == project.Dir || strings.HasPrefix(name, project.Dir+"/") {
			return slices.ContainsFunc(folders, func(folder string) bool { return strings.HasPrefix(name, folder) })
		}
		return phase == "build" || phase == "docs"
	}
}

// limited lets Claude correct a rejected result a few times, then ends the phase.
func (r *Runner) limited(phase string, run func(context.Context, json.RawMessage) (string, error)) func(context.Context, json.RawMessage) (string, error) {
	rejections := 0
	return func(ctx context.Context, input json.RawMessage) (string, error) {
		output, err := run(ctx, input)
		var stop *agent.StopError
		if err == nil || errors.As(err, &stop) {
			return output, err
		}
		if rejections++; rejections < maxRejections {
			return output, err
		}
		return "", &agent.StopError{Err: r.block(phase, err.Error())}
	}
}

func (r *Runner) completePhase(phase string) agent.Tool {
	return agent.Tool{
		Name: "complete_phase",
		Description: "Finish this phase. The tests and the mechanical gate checks run first; if any fail, " +
			"you get the list and the phase stays open so you can fix them.",
		Properties: map[string]any{"summary": agent.Text("What you produced, in a few sentences, for the user.")},
		Required:   []string{"summary"},
		Final:      true,
		Run: r.limited(phase, func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct{ Summary string }
			if err := agent.Decode(input, &in); err != nil {
				return "", err
			}
			if phase == "build" || phase == "docs" {
				passed, output, err := r.runTests(ctx)
				if err != nil {
					return "", &agent.StopError{Err: fmt.Errorf("could not run the tests: %w", err)}
				}
				if !passed {
					return "", fmt.Errorf("the tests fail:\n%s", output)
				}
			}
			status := map[string]string{"requirements": "Draft", "design": "In Review", "build": "In Review", "docs": "Done"}[phase]
			if err := r.Spec.SetStatus(status); err != nil {
				return "", err
			}
			if err := r.checkGate(ctx, phase); err != nil {
				return "", err
			}
			if err := r.finish(phase); err != nil {
				return "", &agent.StopError{Err: err}
			}
			r.Printf("\n%s\n", in.Summary)
			return "Phase complete", nil
		}),
	}
}

func (r *Runner) checkGate(ctx context.Context, phase string) error {
	gate := r.exitGate(phase)
	if gate == "" {
		return nil
	}
	failures, err := r.Project.GateFailures(ctx, r.Spec, gate)
	if err != nil {
		return &agent.StopError{Err: err}
	}
	if len(failures) > 0 {
		return fmt.Errorf("the gate %s fails:\n- %s", gate, strings.Join(failures, "\n- "))
	}
	return nil
}

func (r *Runner) finish(phase string) error {
	state := r.Spec.State.Phase(phase)
	today, passed := project.Today(), true
	state.Status, state.CompletedAt = project.Done, &today
	if r.exitGate(phase) != "" {
		state.GatePassed = &passed
	}
	if phase == "build" && r.Spec.State.Phases.Review.Status == project.Blocked {
		r.Spec.State.Phases.Review = project.PhaseState{Status: project.Pending}
	}
	if phase != "docs" {
		r.Spec.State.SetCurrent(r.next(phase))
	}
	if err := os.Remove(r.runDir(blockedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return r.Spec.Save()
}

const (
	approved        = "Approved"
	approvedMinor   = "Approved with minor changes"
	changesRequired = "Changes required"
)

func (r *Runner) submitReview() agent.Tool {
	return agent.Tool{
		Name:        "submit_review",
		Description: "Submit the finished review report. This saves review.md and ends the phase.",
		Properties: map[string]any{
			"decision": map[string]any{"type": "string", "enum": []string{approved, approvedMinor, changesRequired}},
			"report":   agent.Text("The complete report in Markdown, following the template in the phase prompt, including its **Decision:** line."),
		},
		Required: []string{"decision", "report"},
		Final:    true,
		Run: r.limited("review", func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct{ Decision, Report string }
			if err := agent.Decode(input, &in); err != nil {
				return "", err
			}
			if !slices.Contains([]string{approved, approvedMinor, changesRequired}, in.Decision) {
				return "", fmt.Errorf("unknown decision %q", in.Decision)
			}
			if !slices.Contains(strings.Split(strings.ReplaceAll(in.Report, "\r\n", "\n"), "\n"), "**Decision:** "+in.Decision) {
				return "", fmt.Errorf("the report needs the line `**Decision:** %s`", in.Decision)
			}
			path := r.Spec.Path(project.ReviewFile)
			if err := os.WriteFile(path, []byte(in.Report), 0o644); err != nil {
				return "", &agent.StopError{Err: err}
			}
			if in.Decision == changesRequired {
				state := &r.Spec.State
				state.Phases.Review.Status = project.Blocked
				state.Phases.Build.Status = project.InProgress
				state.Phases.Build.CompletedAt = nil
				state.SetCurrent("build")
				if err := r.Spec.Save(); err != nil {
					return "", &agent.StopError{Err: err}
				}
				return "Review saved", nil
			}
			err := r.Spec.SetStatus("Approved")
			if err == nil {
				err = r.checkGate(ctx, "review")
			}
			if err == nil {
				err = r.finish("review")
			}
			if err != nil {
				// A rejected report must not be mistaken for a real review later.
				return "", errors.Join(err, r.Spec.SetStatus("In Review"), os.Remove(path))
			}
			r.Printf("\nReview: %s\n", in.Decision)
			return "Review saved", nil
		}),
	}
}

func (r *Runner) reportBlocked(phase string) agent.Tool {
	return agent.Tool{
		Name:        "report_blocked",
		Description: "Stop because the phase cannot be finished without a person, or because the previous phase's output does not pass the entry gate.",
		Properties: map[string]any{
			"reason":                  agent.Text("What is missing or wrong, specific enough to act on."),
			"previous_phase_is_cause": map[string]any{"type": "boolean", "description": "True if the previous phase has to be redone or completed."},
		},
		Required: []string{"reason", "previous_phase_is_cause"},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Reason   string
				Previous bool `json:"previous_phase_is_cause"`
			}
			if err := agent.Decode(input, &in); err != nil {
				return "", err
			}
			target := phase
			if previous := r.previous(phase); in.Previous && previous != "" {
				target = previous
				failed := false
				r.Spec.State.Phase(previous).GatePassed = &failed
				r.Spec.State.Phase(phase).Status = project.Pending
			}
			return "", &agent.StopError{Err: r.block(target, in.Reason)}
		},
	}
}

// block records why a phase stopped, so the next run can start from the reason.
func (r *Runner) block(phase, reason string) error {
	r.Spec.State.Phase(phase).Status = project.Blocked
	if phase == "review" {
		// Blocked review with Build as current phase means rework, so stay on review here.
		r.Spec.State.SetCurrent("review")
	}
	if err := errors.Join(os.WriteFile(r.runDir(blockedFile), []byte(reason), 0o644), r.Spec.Save()); err != nil {
		return err
	}
	return fmt.Errorf("%w in %s: %s", ErrBlocked, phase, reason)
}

func (r *Runner) runDir(name string) string {
	return r.Project.Path("runs", r.Spec.Name, name)
}

func (r *Runner) openLog(phase string) (io.WriteCloser, error) {
	if err := os.MkdirAll(r.runDir(""), 0o755); err != nil {
		return nil, err
	}
	// Transcripts can quote any project file, so keep them out of Git.
	if err := os.WriteFile(r.Project.Path("runs", ".gitignore"), []byte("*\n"), 0o644); err != nil {
		return nil, err
	}
	return os.Create(r.runDir(time.Now().Format("20060102-150405") + "-" + phase + ".md"))
}

// UsageRecord is one line of usage.jsonl.
type UsageRecord struct {
	Time  time.Time   `json:"time"`
	Phase string      `json:"phase"`
	Model string      `json:"model"`
	Usage agent.Usage `json:"usage"`
}

func (r *Runner) recordUsage(phase string, usage agent.Usage) error {
	file, err := os.OpenFile(r.runDir("usage.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewEncoder(file).Encode(UsageRecord{time.Now().UTC(), phase, r.Project.Config.Model, usage})
}

// LoadUsage reads what every run of a spec has used.
func LoadUsage(p *project.Project, spec string) ([]UsageRecord, error) {
	file, err := os.Open(filepath.Join(p.Path("runs", spec), "usage.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var records []UsageRecord
	for decoder := json.NewDecoder(file); ; {
		var record UsageRecord
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return records, nil
		} else if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
}
