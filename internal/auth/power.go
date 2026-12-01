package auth

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

type macOSRefreshReadinessKey struct{}

// WithMacOSRefreshReadiness enables a pre-send check for background OAuth renewal.
// A nil reader selects the platform probe, which is only installed on macOS.
func WithMacOSRefreshReadiness(ctx context.Context, readState func(context.Context) ([]byte, error)) context.Context {
	if readState == nil {
		readState = readMacOSSystemState
		if readState == nil {
			return ctx
		}
	}
	return context.WithValue(
		ctx, macOSRefreshReadinessKey{}, func(ctx context.Context) error {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			state, err := readState(probeCtx)
			if errContext := ctx.Err(); errContext != nil {
				return errContext
			}
			if err == nil {
				err = probeCtx.Err()
			}
			if err != nil {
				return fmt.Errorf("%w: macOS power state unavailable: %w", ErrRefreshDeferred, err)
			}
			for line := range strings.SplitSeq(string(state), "\n") {
				capabilities, ok := strings.CutPrefix(strings.TrimSpace(line), "Current System Capabilities are:")
				if !ok {
					continue
				}
				fields := strings.Fields(capabilities)
				if slices.Contains(fields, "Graphics") && slices.Contains(fields, "Network") {
					return nil
				}
				return fmt.Errorf("%w: macOS Graphics or Network is unavailable", ErrRefreshDeferred)
			}
			return fmt.Errorf("%w: pmset did not report system capabilities", ErrRefreshDeferred)
		},
	)
}

// MacOSRefreshReadiness returns the pre-send check attached to this refresh, if any.
func MacOSRefreshReadiness(ctx context.Context) func(context.Context) error {
	check, _ := ctx.Value(macOSRefreshReadinessKey{}).(func(context.Context) error)
	return check
}
