package misc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// GenerateRandomState generates a cryptographically secure random state parameter
// for OAuth2 flows to prevent CSRF attacks.
//
// Returns:
//   - string: A hexadecimal encoded random state string
//   - error: An error if the random generation fails, nil otherwise
func GenerateRandomState() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

// OAuthCallback captures the parsed OAuth callback parameters.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type OAuthCallback struct {
	Code             string
	State            string
	Error            string
	ErrorDescription string
}

// AsyncPrompt runs an interactive prompt without blocking OAuth callback handling.
func AsyncPrompt(prompt func(string) (string, error), message string) (<-chan string, <-chan error) {
	input := make(chan string, 1)
	promptErrors := make(chan error, 1)
	go func() {
		value, err := prompt(message)
		if err != nil {
			promptErrors <- err
			return
		}
		input <- value
	}()
	return input, promptErrors
}

// ErrOAuthCallbackTimeout indicates that neither callback source completed in time.
var ErrOAuthCallbackTimeout = errors.New("timeout waiting for OAuth callback")

// WaitForOAuthCallback waits for a browser redirect or a manually pasted callback URL.
func WaitForOAuthCallback(
	ctx context.Context,
	provider string,
	prompt func(string) (string, error),
	results <-chan *OAuthCallback,
	callbackErrors <-chan error,
) (*OAuthCallback, error) {
	timeout := time.NewTimer(5 * time.Minute)
	defer timeout.Stop()
	var promptDelay <-chan time.Time
	if prompt != nil {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		promptDelay = timer.C
	}
	var manualInput <-chan string
	var manualErrors <-chan error
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, ErrOAuthCallbackTimeout
		case result := <-results:
			return result, ctx.Err()
		case err := <-callbackErrors:
			return nil, err
		case <-promptDelay:
			promptDelay = nil
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case result := <-results:
				return result, ctx.Err()
			case err := <-callbackErrors:
				return nil, err
			default:
			}
			manualInput, manualErrors = AsyncPrompt(
				prompt,
				fmt.Sprintf("Paste the %s callback URL (or press Enter to keep waiting): ", provider),
			)
		case input := <-manualInput:
			manualInput = nil
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			parsed, err := ParseOAuthCallback(input)
			if parsed != nil || err != nil {
				return parsed, err
			}
		case err := <-manualErrors:
			return nil, err
		}
	}
}

// ParseOAuthCallback extracts OAuth parameters from a callback URL.
// It returns nil when the input is empty.
func ParseOAuthCallback(input string) (*OAuthCallback, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, nil
	}

	candidate := trimmed
	// noinspection HttpUrlsUsage
	if !strings.Contains(candidate, "://") {
		if strings.HasPrefix(candidate, "?") {
			candidate = "http://localhost" + candidate
		} else if strings.ContainsAny(candidate, "/?#") || strings.Contains(candidate, ":") {
			candidate = "http://" + candidate
		} else if strings.Contains(candidate, "=") {
			candidate = "http://localhost/?" + candidate
		} else {
			return nil, fmt.Errorf("invalid callback URL")
		}
	}

	parsedURL, err := url.Parse(candidate)
	if err != nil {
		return nil, err
	}

	query := parsedURL.Query()
	code := strings.TrimSpace(query.Get("code"))
	state := strings.TrimSpace(query.Get("state"))
	errCode := strings.TrimSpace(query.Get("error"))
	errDesc := strings.TrimSpace(query.Get("error_description"))

	if parsedURL.Fragment != "" {
		if fragQuery, errFrag := url.ParseQuery(parsedURL.Fragment); errFrag == nil {
			if code == "" {
				code = strings.TrimSpace(fragQuery.Get("code"))
			}
			if state == "" {
				state = strings.TrimSpace(fragQuery.Get("state"))
			}
			if errCode == "" {
				errCode = strings.TrimSpace(fragQuery.Get("error"))
			}
			if errDesc == "" {
				errDesc = strings.TrimSpace(fragQuery.Get("error_description"))
			}
		}
	}

	if code != "" && state == "" && strings.Contains(code, "#") {
		parts := strings.SplitN(code, "#", 2)
		code = parts[0]
		state = parts[1]
	}

	if errCode == "" && errDesc != "" {
		errCode = errDesc
		errDesc = ""
	}

	if code == "" && errCode == "" {
		return nil, fmt.Errorf("callback URL missing code")
	}

	return &OAuthCallback{
		Code:             code,
		State:            state,
		Error:            errCode,
		ErrorDescription: errDesc,
	}, nil
}
