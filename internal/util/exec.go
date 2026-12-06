package util

import (
	"context"
	"os/exec"
)

// CommandContext is exec.CommandContext with console-hiding applied on
// Windows, so a GUI build (-H windowsgui) never flashes a console window for
// its subprocesses. All subprocess spawns in this codebase must go through it.
//
//nolint:gosec // G204: configured executables and arguments run directly, without a shell.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	hideConsole(cmd)
	return cmd
}
