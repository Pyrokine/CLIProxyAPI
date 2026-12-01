package auth

import "errors"

// ErrRefreshDeferred indicates a refresh postponed before sending the credential.
var ErrRefreshDeferred = errors.New("refresh postponed before sending the grant")
