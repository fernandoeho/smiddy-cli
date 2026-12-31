// Package project reads and writes the .smiddy folder: configuration, specs and pipeline state.
package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	Dir        = ".smiddy"
	StateFile  = ".pipeline-state.yml"
	ReviewFile = "review.md"
	// RequestFile holds the raw request that Phase 01 turns into a spec.
	RequestFile = "request.md"

	NewFeature = "new-feature"
	BugFix     = "bug-fix"
)

// Project is a directory with the Smiddy framework installed.
type Project struct {
	Root   string
	Config Config
}

type Config struct {
	Model  string `yaml:"model"`
	Effort string `yaml:"effort"`
	// TestCommand runs in the system shell from the project root.
	TestCommand string `yaml:"test_command"`
	// MaxIterations bounds the build and review rounds in one run.
	MaxIterations int `yaml:"max_iterations"`
	// MaxTurns bounds the model calls in one phase.
	MaxTurns      int           `yaml:"max_turns"`
	KnowledgeBase KnowledgeBase `yaml:"knowledge_base"`
}

type KnowledgeBase struct {
	URL          string   `yaml:"url"`
	TokenEnv     string   `yaml:"token_env"`
	Brains       []string `yaml:"brains"`
	ProposeNotes bool     `yaml:"propose_notes"`
}

const DefaultConfig = `# Smiddy CLI settings. Safe to commit: never put keys or tokens in this file.

model: claude-opus-5-6
effort: medium # low, medium, high, xhigh or max. Leave empty for models without effort support

# Runs in your shell from the project root, e.g. "go test ./..." or "npm test".
# Required before the Build phase.
test_command: ""

max_iterations: 5 # build and review rounds per run
max_turns: 100 # model calls per phase

# Optional: a BrainHub server to look up past decisions in.
knowledge_base:
  url: "" # e.g. https://brains.example.com/mcp
  token_env: BRAIN_TOKEN # environment variable that holds the token
  brains: []
  propose_notes: false # let the Docs phase submit draft notes for human review
`

// Open finds the project that contains dir and loads its configuration.
func Open(dir string) (*Project, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for {
		if info, err := os.Stat(filepath.Join(root, Dir, "prompts", "phases")); err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			return nil, errors.New("no Smiddy project found here. Run `smiddy init` first")
		}
		root = parent
	}
	config, err := loadConfig(filepath.Join(root, Dir, "config.yml"))
	if err != nil {
		return nil, err
	}
	return &Project{Root: root, Config: config}, nil
}

func loadConfig(path string) (Config, error) {
	var config Config
	if err := yaml.Unmarshal([]byte(DefaultConfig), &config); err != nil {
		return config, err
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	defer file.Close()
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("%s: %w", path, err)
	}
	if config.MaxIterations < 1 || config.MaxTurns < 1 {
		return config, fmt.Errorf("%s: max_iterations and max_turns must be 1 or more", path)
	}
	return config, nil
}

// Path returns an absolute path inside .smiddy.
func (p *Project) Path(parts ...string) string {
	return filepath.Join(append([]string{p.Root, Dir}, parts...)...)
}

// Spec is one spec folder and its pipeline state.
type Spec struct {
	Name  string
	Dir   string
	State State
}

type State struct {
	Spec     string   `yaml:"spec"`
	Workflow string   `yaml:"workflow"`
	Created  string   `yaml:"created"`
	Updated  string   `yaml:"updated"`
	Pipeline Pipeline `yaml:"pipeline"`
	Phases   Phases   `yaml:"phases"`
}

type Pipeline struct {
	CurrentPhase     int    `yaml:"current_phase"`
	CurrentPhaseName string `yaml:"current_phase_name"`
}

type Phases struct {
	Requirements PhaseState `yaml:"requirements"`
	Design       PhaseState `yaml:"design"`
	Build        PhaseState `yaml:"build"`
	Review       PhaseState `yaml:"review"`
	Docs         PhaseState `yaml:"docs"`
}

type PhaseState struct {
	Status      string  `yaml:"status"`
	StartedAt   *string `yaml:"started_at"`
	CompletedAt *string `yaml:"completed_at"`
	GatePassed  *bool   `yaml:"gate_passed"`
}

const (
	Pending    = "pending"
	InProgress = "in_progress"
	Done       = "done"
	Blocked    = "blocked"
	Skipped    = "skipped"
)

// PhaseNames lists the phases in order. Phase numbers start at 1.
var PhaseNames = []string{"requirements", "design", "build", "review", "docs"}

func (s *State) Phase(name string) *PhaseState {
	switch name {
	case "requirements":
		return &s.Phases.Requirements
	case "design":
		return &s.Phases.Design
	case "build":
		return &s.Phases.Build
	case "review":
		return &s.Phases.Review
	case "docs":
		return &s.Phases.Docs
	}
	panic("unknown phase " + name)
}

func (s *State) SetCurrent(name string) {
	s.Pipeline.CurrentPhase = slices.Index(PhaseNames, name) + 1
	s.Pipeline.CurrentPhaseName = name
}

func (s *State) validate() error {
	n := s.Pipeline.CurrentPhase
	if n < 1 || n > len(PhaseNames) || PhaseNames[n-1] != s.Pipeline.CurrentPhaseName {
		return fmt.Errorf("current_phase %d does not match current_phase_name %q", n, s.Pipeline.CurrentPhaseName)
	}
	if s.Workflow != NewFeature && s.Workflow != BugFix {
		return fmt.Errorf("unknown workflow %q", s.Workflow)
	}
	if s.Spec != filepath.Base(s.Spec) || s.Spec == "." || strings.ContainsAny(s.Spec, `/\`) {
		return fmt.Errorf("spec %q is not a file name", s.Spec)
	}
	for _, name := range PhaseNames {
		if !slices.Contains([]string{Pending, InProgress, Done, Blocked, Skipped}, s.Phase(name).Status) {
			return fmt.Errorf("phase %s has unknown status %q", name, s.Phase(name).Status)
		}
	}
	return nil
}

func Today() string { return time.Now().Format(time.DateOnly) }

func (s *Spec) File() string            { return filepath.Join(s.Dir, s.State.Spec) }
func (s *Spec) Path(name string) string { return filepath.Join(s.Dir, name) }
func (s *Spec) Done() bool              { return s.State.Phases.Docs.Status == Done }

// Save writes the state through a temp file, so an interruption cannot truncate it.
func (s *Spec) Save() error {
	s.State.Updated = Today()
	data, err := yaml.Marshal(s.State)
	if err != nil {
		return err
	}
	temp := s.Path(StateFile + ".tmp")
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, s.Path(StateFile))
}

var statusLine = regexp.MustCompile(`(?m)^\*\*Status:\*\*[^\r\n]*`)
var updatedLine = regexp.MustCompile(`(?m)^\*\*Last updated:\*\*[^\r\n]*`)

// SetStatus updates the status and date lines in the spec itself.
func (s *Spec) SetStatus(status string) error {
	data, err := os.ReadFile(s.File())
	if err != nil {
		return err
	}
	if !statusLine.Match(data) {
		return fmt.Errorf("%s has no **Status:** line", s.File())
	}
	data = statusLine.ReplaceAllLiteral(data, []byte("**Status:** "+status))
	data = updatedLine.ReplaceAllLiteral(data, []byte("**Last updated:** "+Today()))
	return os.WriteFile(s.File(), data, 0o644)
}

// Specs returns every spec folder with a state file, oldest first.
func (p *Project) Specs() ([]*Spec, error) {
	entries, err := os.ReadDir(p.Path("specs"))
	if err != nil {
		return nil, err
	}
	var specs []*Spec
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		spec, err := p.Spec(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func (p *Project) Spec(name string) (*Spec, error) {
	if name != filepath.Base(name) || name == "." || name == ".." {
		return nil, fmt.Errorf("%q is not a spec name; use the folder name under .smiddy/specs", name)
	}
	spec := &Spec{Name: name, Dir: p.Path("specs", name)}
	data, err := os.ReadFile(spec.Path(StateFile))
	if err != nil {
		return nil, err
	}
	spec.State.Workflow = NewFeature // state files from Smiddy 0.2 have no workflow
	if err := yaml.Unmarshal(data, &spec.State); err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Path(StateFile), err)
	}
	if err := spec.State.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Path(StateFile), err)
	}
	return spec, nil
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// NewSpec creates a spec folder from the framework's template.
func (p *Project) NewSpec(title, request string, bug bool) (*Spec, error) {
	slug := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if slug == "" {
		return nil, errors.New("the name needs at least one letter or digit (a-z, 0-9)")
	}
	template, workflow := "_template.md", NewFeature
	if bug {
		template, workflow = "_template-bug-fix.md", BugFix
	}
	data, err := os.ReadFile(p.Path("specs", template))
	if err != nil {
		return nil, err
	}
	heading := regexp.MustCompile(`(?m)^# (Spec|Bug): \[[^\]\r\n]*\]`)
	text := heading.ReplaceAllStringFunc(string(data), func(match string) string {
		return match[:strings.Index(match, "[")] + title
	})
	text = strings.Replace(text, "**Created:** [YYYY-MM-DD]", "**Created:** "+Today(), 1)

	name := Today() + "-" + slug
	spec := &Spec{Name: name, Dir: p.Path("specs", name)}
	if err := os.Mkdir(spec.Dir, 0o755); err != nil {
		return nil, err
	}
	spec.State = State{Spec: name + ".md", Workflow: workflow, Created: Today()}
	for _, phase := range PhaseNames {
		spec.State.Phase(phase).Status = Pending
	}
	if bug {
		spec.State.Phases.Design.Status = Skipped
	}
	spec.State.SetCurrent("requirements")
	if err := os.WriteFile(spec.File(), []byte(text), 0o644); err != nil {
		return nil, err
	}
	if err := spec.SetStatus("Draft"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(request) != "" {
		if err := os.WriteFile(spec.Path(RequestFile), []byte(request), 0o644); err != nil {
			return nil, err
		}
	}
	return spec, spec.Save()
}
