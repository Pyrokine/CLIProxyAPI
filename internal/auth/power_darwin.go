//go:build darwin && !ios

package auth

import (
	"context"
	"os/exec"
)

func readMacOSSystemState(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "/usr/bin/pmset", "-g", "systemstate").Output()
}
