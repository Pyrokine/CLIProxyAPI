package logging

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
)

const (
	clientClosedRequestStatus = 499
	maxResponseLogErrors      = 32
)

type responseDiagnostic string

func (e responseDiagnostic) Error() string { return string(e) }

// NewResponseDiagnostic marks a local failure for request logging without assigning an HTTP status.
func NewResponseDiagnostic(err error) *interfaces.ErrorMessage {
	if err == nil {
		return nil
	}
	if text := strings.Clone(SafeDiagnosticForLog(err.Error())); text != "" {
		return &interfaces.ErrorMessage{Error: responseDiagnostic(text)}
	}
	return nil
}

type capturedAPIError struct {
	status int
	body   string
}

type responseLogErrors struct {
	upstream    []capturedAPIError
	diagnostics []string
	failed      bool
	omitted     bool
}

func isErrorLogStatus(status int) bool {
	return status >= http.StatusBadRequest && status != clientClosedRequestStatus
}

func captureResponseLogErrors(entries []*interfaces.ErrorMessage) responseLogErrors {
	var captured responseLogErrors
	remaining := maxMaskedPayloadBytes
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if diagnostic, ok := errors.AsType[responseDiagnostic](entry.Error); ok {
			switch len(captured.diagnostics) {
			case maxResponseLogErrors:
				captured.diagnostics = append(captured.diagnostics, "[local diagnostics truncated]")
			default:
				if len(captured.diagnostics) < maxResponseLogErrors {
					captured.diagnostics = append(captured.diagnostics, string(diagnostic))
				}
			}
			continue
		}
		captured.failed = captured.failed || isErrorLogStatus(entry.StatusCode)
		if len(captured.upstream) == maxResponseLogErrors {
			captured.omitted = true
			continue
		}
		item := capturedAPIError{status: entry.StatusCode}
		if entry.Error != nil {
			text := entry.Error.Error()
			if len(text) > remaining {
				item.body = string(truncatedFileBodySourceLog)
			} else {
				remaining -= len(text)
				item.body = strings.Clone(text)
			}
		}
		captured.upstream = append(captured.upstream, item)
	}
	return captured
}

func (e responseLogErrors) writeAPIErrorResponses(w io.Writer) error {
	for _, item := range e.upstream {
		if _, err := fmt.Fprintf(w, "=== API ERROR RESPONSE ===\nHTTP Status: %d\n", item.status); err != nil {
			return err
		}
		if err := writeMaskedPayload(w, []byte(item.body)); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n\n"); err != nil {
			return err
		}
	}
	if e.omitted {
		_, err := io.WriteString(w, "=== API ERROR RESPONSE ===\n[additional API errors omitted]\n\n")
		return err
	}
	return nil
}
