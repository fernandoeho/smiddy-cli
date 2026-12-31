// Package cli defines the smiddy commands.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/fernandoeho/smiddy-cli/internal/pipeline"
	"github.com/fernandoeho/smiddy-cli/internal/project"
	"github.com/fernandoeho/smiddy-cli/internal/ui"
)

// version is set by the release build.
var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

// Execute runs the command line and returns the exit code.
func Execute() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // a second Ctrl+C ends the program even if it is waiting for input
	}()
	err := newRoot().ExecuteContext(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, pipeline.ErrPaused):
		fmt.Println("Paused. Run `smiddy run` to continue.")
		return 0
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "Interrupted. Run `smiddy run` to continue.")
		return 130
	}
	ui.Error("Error: %v\n", err)
	return 1
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "smiddy",
		Short:         "Run the Smiddy pipeline with Claude",
		Long:          "Smiddy takes a request through requirements, design, build, review and docs, and checks a gate between each phase.",
		Version:       buildVersion(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(initCommand(), setupCommand(), newCommand(), runCommand(), statusCommand(), cleanCommand())
	return root
}

func open() (*project.Project, error) {
	return project.Open(".")
}

// prompter reads answers from the terminal.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
}

func newPrompter(cmd *cobra.Command) *prompter {
	return &prompter{in: bufio.NewReader(cmd.InOrStdin()), out: cmd.OutOrStdout()}
}

func (p *prompter) ask(question string) (string, error) {
	fmt.Fprintf(p.out, "\n%s\n> ", question)
	answer, err := p.in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && answer != "") {
		return "", err
	}
	return strings.TrimSpace(answer), nil
}

// confirm treats a closed input as no.
func (p *prompter) confirm(question string) (bool, error) {
	answer, err := p.ask(question + " [y/N]")
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	answer = strings.ToLower(answer)
	return answer == "y" || answer == "yes", err
}

func interactive() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
