package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
)

// GateFailures runs the framework's gate checker and returns the failed checks.
// Using the framework's own script keeps one definition of each gate.
func (p *Project) GateFailures(ctx context.Context, spec *Spec, gate string) ([]string, error) {
	python, err := findPython(ctx)
	if err != nil {
		return nil, err
	}
	args := append(python[1:], p.Path("tools", "gates", "check_gate.py"), spec.Dir, "--gate", gate, "--json")
	output, runErr := exec.CommandContext(ctx, python[0], args...).Output()

	var result struct {
		Error   string
		Passed  bool
		Results []struct {
			Passed  bool
			Message string
		}
	}
	if err := json.Unmarshal(output, &result); err != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			return nil, fmt.Errorf("gate checker failed: %w: %s", runErr, exit.Stderr)
		}
		return nil, fmt.Errorf("gate checker failed: %w", errors.Join(runErr, err))
	}
	if result.Error != "" {
		return nil, fmt.Errorf("gate checker: %s", result.Error)
	}
	var failures []string
	for _, check := range result.Results {
		if !check.Passed {
			failures = append(failures, check.Message)
		}
	}
	if !result.Passed && len(failures) == 0 {
		return nil, errors.New("gate checker reported a failure without details")
	}
	return failures, nil
}

func findPython(ctx context.Context) ([]string, error) {
	for _, command := range [][]string{{"python3"}, {"python"}, {"py", "-3"}} {
		args := append(command[1:len(command):len(command)], "-c", "import sys; sys.exit(sys.version_info < (3, 10))")
		if exec.CommandContext(ctx, command[0], args...).Run() == nil {
			return command, nil
		}
	}
	return nil, errors.New("the gate checks need Python 3.10 or newer on your PATH")
}
