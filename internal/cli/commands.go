package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fernandoeho/smiddy-cli/internal/agent"
	"github.com/fernandoeho/smiddy-cli/internal/pipeline"
	"github.com/fernandoeho/smiddy-cli/internal/project"
	"github.com/fernandoeho/smiddy-cli/internal/ui"
)

func setupCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Describe your product (writes .smiddy/context/product.md)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := open()
			if err != nil {
				return err
			}
			path := p.Path("context", "product.md")
			current, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			// This hint is only there while the framework's template is unedited.
			if err == nil && !force && !strings.Contains(string(current), "_One or two sentences. What does this product do") {
				return fmt.Errorf("%s is already filled in. Edit it directly, or use --force to replace it", path)
			}
			prompt := newPrompter(cmd)
			var out strings.Builder
			out.WriteString("# Product Context\n")
			for _, section := range []struct{ heading, question string }{
				{"What This Product Is", "What does the product do? (one or two sentences)"},
				{"Problem Being Solved", "What problem does it solve, and for whom?"},
				{"Target Users", "Who uses it, and what do they need?"},
				{"What This Product Is Not", "What should it never do?"},
				{"Definition of Done (Product Level)", "What must be true before you ship a release?"},
			} {
				answer, err := prompt.ask(section.question)
				if err != nil {
					return err
				}
				if answer == "" {
					answer = "Not decided yet."
				}
				fmt.Fprintf(&out, "\n## %s\n\n%s\n", section.heading, answer)
			}
			if err := os.WriteFile(path, []byte(out.String()), 0o644); err != nil {
				return err
			}
			fmt.Println("\nSaved. Next: smiddy new \"<feature name>\" --request \"<what you want>\"")
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "replace a product.md that is already filled in")
	return cmd
}

func newCommand() *cobra.Command {
	var request, requestFile string
	var bug bool
	cmd := &cobra.Command{
		Use:   "new <name>",
		Short: "Create a spec for a feature or a bug",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := open()
			if err != nil {
				return err
			}
			if requestFile != "" {
				data, err := os.ReadFile(requestFile)
				if err != nil {
					return err
				}
				request = string(data)
			}
			spec, err := p.NewSpec(args[0], request, bug)
			if err != nil {
				return err
			}
			fmt.Printf("Created %s\nNext: smiddy run\n", spec.File())
			return nil
		},
	}
	cmd.Flags().StringVarP(&request, "request", "r", "", "what you want, in your own words")
	cmd.Flags().StringVarP(&requestFile, "request-file", "f", "", "read the request from a file")
	cmd.Flags().BoolVar(&bug, "bug", false, "use the shorter bug-fix workflow")
	cmd.MarkFlagsMutuallyExclusive("request", "request-file")
	return cmd
}

// pick returns the named spec, or the only unfinished one.
func pick(p *project.Project, name string) (*project.Spec, error) {
	if name != "" {
		return p.Spec(filepath.Base(filepath.Clean(name)))
	}
	specs, err := p.Specs()
	if err != nil {
		return nil, err
	}
	var open []*project.Spec
	var names []string
	for _, spec := range specs {
		if !spec.Done() {
			open = append(open, spec)
			names = append(names, spec.Name)
		}
	}
	switch len(open) {
	case 0:
		return nil, errors.New("no unfinished specs. Create one with `smiddy new`")
	case 1:
		return open[0], nil
	}
	return nil, fmt.Errorf("several specs are unfinished; choose one with `smiddy run <spec>`:\n  %s", strings.Join(names, "\n  "))
}

func runCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "run [spec]",
		Short: "Run a spec through the pipeline, continuing where it stopped",
		Long: "Runs the remaining phases of a spec. Between phases you are asked whether to go on, unless you pass --yes.\n\n" +
			"Claude can change files in this project, and test_command runs the code it writes. Work on a Git branch.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := open()
			if err != nil {
				return err
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			spec, err := pick(p, name)
			if err != nil {
				return err
			}
			if spec.Done() {
				fmt.Println(spec.Name, "is already done.")
				return nil
			}
			prompt := newPrompter(cmd)
			runner := &pipeline.Runner{
				Project:  p,
				Spec:     spec,
				Model:    agent.NewClaude(p.Config.Model, p.Config.Effort),
				Continue: func(next string) (bool, error) { return prompt.confirm("Continue to " + next + "?") },
				Printf:   func(format string, args ...any) { fmt.Printf(format, args...) },
			}
			if yes {
				runner.Continue = func(string) (bool, error) { return true, nil }
			}
			if interactive() {
				runner.Ask = prompt.ask
			}
			if kb := p.Config.KnowledgeBase; kb.URL != "" {
				if token := os.Getenv(kb.TokenEnv); token == "" {
					ui.Warn("Knowledge base skipped: %s is not set\n", kb.TokenEnv)
				} else if connection, err := agent.ConnectKnowledgeBase(cmd.Context(), kb.URL, token, kb.Brains); err != nil {
					ui.Warn("Knowledge base skipped: %v\n", err)
				} else {
					defer connection.Close()
					runner.Knowledge = connection
				}
			}
			ui.Bold("%s\n", spec.Name)
			err = runner.Run(cmd.Context())
			fmt.Printf("\nThis run: %s%s\n", runner.Usage, costText(runner.Usage, p.Config.Model))
			if err == nil {
				ui.Success("Done. Review the changes with `git diff`.\n")
			}
			return err
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask between phases")
	return cmd
}

func costText(usage agent.Usage, model string) string {
	if cost, ok := usage.Cost(model); ok {
		return fmt.Sprintf(" (about $%.2f at list prices)", cost)
	}
	return " (no price known for " + model + ")"
}

func statusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show every spec, its phase and what it has cost",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := open()
			if err != nil {
				return err
			}
			specs, err := p.Specs()
			if err != nil {
				return err
			}
			if len(specs) == 0 {
				fmt.Println("No specs yet. Create one with `smiddy new`.")
			}
			for _, spec := range specs {
				phase := spec.State.Pipeline.CurrentPhaseName
				state := phase + " " + strings.ReplaceAll(spec.State.Phase(phase).Status, "_", " ")
				if spec.Done() {
					state = "done"
				}
				records, err := pipeline.LoadUsage(p, spec.Name)
				if err != nil {
					return err
				}
				var cost float64
				unknown := false
				for _, record := range records {
					amount, ok := record.Usage.Cost(record.Model)
					cost += amount
					unknown = unknown || !ok
				}
				fmt.Printf("%s  %s", spec.Name, state)
				if len(records) > 0 {
					fmt.Printf("  about $%.2f", cost)
				}
				if unknown {
					fmt.Print(" plus runs with no known price")
				}
				fmt.Println()
			}
			return nil
		},
	}
}

func cleanCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Delete the run transcripts of finished specs",
		Long:  "Deletes the transcripts in .smiddy/runs for specs that are done. Specs, reviews and usage totals are kept.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := open()
			if err != nil {
				return err
			}
			specs, err := p.Specs()
			if err != nil {
				return err
			}
			var files []string
			for _, spec := range specs {
				if spec.Done() {
					matches, err := filepath.Glob(filepath.Join(p.Path("runs", spec.Name), "*.md"))
					if err != nil {
						return err
					}
					files = append(files, matches...)
				}
			}
			if len(files) == 0 {
				fmt.Println("Nothing to clean.")
				return nil
			}
			if !yes {
				ok, err := newPrompter(cmd).confirm(fmt.Sprintf("Delete %d transcripts of finished specs?", len(files)))
				if err != nil || !ok {
					return err
				}
			}
			for _, file := range files {
				if err := os.Remove(file); err != nil {
					return err
				}
			}
			fmt.Printf("Deleted %d transcripts.\n", len(files))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	return cmd
}
