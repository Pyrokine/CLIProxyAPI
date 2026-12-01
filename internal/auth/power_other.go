//go:build !darwin || ios

package auth

import "context"

var readMacOSSystemState func(context.Context) ([]byte, error)
