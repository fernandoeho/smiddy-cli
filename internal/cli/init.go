package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fernandoeho/smiddy-cli/internal/project"
)

const frameworkURL = "https://github.com/fernandoeho/smiddy.git"

var frameworkDirs = []string{"context", "specs", "prompts", "docs", "governance", "tools"}

func initCommand() *cobra.Command {
	var source, ref string
	var upgrade bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Install the Smiddy framework into this folder",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if source == "" {
				temp, err := os.MkdirTemp("", "smiddy-")
				if err != nil {
					return err
				}
				defer os.RemoveAll(temp)
				clone := exec.CommandContext(cmd.Context(), "git", "clone", "--quiet", "--depth", "1", "--branch", ref, "--", frameworkURL, temp)
				clone.Stderr = os.Stderr
				if err := clone.Run(); err != nil {
					return fmt.Errorf("could not download the framework: %w", err)
				}
				source = temp
			}
			if err := install(source, ".", upgrade, cmd.Printf); err != nil {
				return err
			}
			cmd.Println("\nNext: set test_command in .smiddy/config.yml, then run `smiddy setup`.")
			return nil
		},
	}
	cmd.SetOut(os.Stdout)
	cmd.Flags().StringVar(&source, "source", "", "copy the framework from a local checkout instead of downloading it")
	cmd.Flags().StringVar(&ref, "ref", "main", "branch or tag of the framework to download")
	cmd.Flags().BoolVar(&upgrade, "upgrade", false, "replace prompts, gates, templates, docs and tools; keep your context, specs and governance files")
	cmd.MarkFlagsMutuallyExclusive("source", "ref")
	return cmd
}

// ownedByFramework reports files that projects are not expected to edit.
func ownedByFramework(name string) bool {
	for _, prefix := range []string{"prompts/", "docs/", "tools/", "governance/gates/", "specs/_template"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func install(source, target string, upgrade bool, printf func(string, ...any)) error {
	if _, err := os.Stat(filepath.Join(source, "tools", "gates", "check_gate.py")); err != nil {
		return errors.New("this version of the framework has no gate checker (tools/gates/check_gate.py); the CLI needs one that does")
	}
	copied, kept := 0, 0
	put := func(name string, data []byte) error {
		path := filepath.Join(target, project.Dir, filepath.FromSlash(name))
		if _, err := os.Stat(path); err == nil && !(upgrade && ownedByFramework(name)) {
			kept++
			return nil
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		copied++
		return os.WriteFile(path, data, 0o644)
	}
	files := os.DirFS(source)
	for _, dir := range frameworkDirs {
		err := fs.WalkDir(files, dir, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "__pycache__" {
					return fs.SkipDir
				}
				return nil
			}
			data, err := fs.ReadFile(files, name)
			if err != nil {
				return err
			}
			return put(name, data)
		})
		if err != nil {
			return err
		}
	}
	if err := put("config.yml", []byte(project.DefaultConfig)); err != nil {
		return err
	}
	printf("Installed %d files in %s, kept %d existing\n", copied, project.Dir, kept)
	return nil
}
