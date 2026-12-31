package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	testTimeout   = 10 * time.Minute
	maxTestOutput = 30_000
)

// RunTests runs the user's test command. A failing suite is a result, not an error.
func RunTests(ctx context.Context, dir, command string, secrets []string) (passed bool, output string, err error) {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	cmd := shell(ctx, command)
	cmd.Dir = dir
	// The tests run code Claude just wrote, so it must not see our credentials.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.ContainsFunc(secrets, func(secret string) bool { return strings.EqualFold(secret, name) })
	})
	cmd.WaitDelay = 5 * time.Second
	data, err := cmd.CombinedOutput()
	output = strings.ToValidUTF8(string(data), "?")
	if len(output) > maxTestOutput {
		// Failures are usually summarised at the end.
		output = "(start of output left out)\n" + strings.ToValidUTF8(output[len(output)-maxTestOutput:], "")
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return false, output + fmt.Sprintf("\nStopped after %s", testTimeout), nil
	}
	if err == nil {
		return true, output, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && ctx.Err() == nil {
		return false, output + "\n" + exit.Error(), nil
	}
	return false, output, err
}
