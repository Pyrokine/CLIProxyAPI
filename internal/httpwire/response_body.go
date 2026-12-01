package httpwire

import (
	"errors"
	"fmt"
	"io"
)

// ReadResponseBodyAndClose reads the entire body and closes it, reporting errors from both operations.
func ReadResponseBodyAndClose(body io.ReadCloser) ([]byte, error) {
	if body == nil {
		return nil, errors.New("response body is nil")
	}
	raw, errRead := io.ReadAll(body)
	errClose := body.Close()
	var responseErrors []error
	if errRead != nil {
		responseErrors = append(responseErrors, fmt.Errorf("read response body: %w", errRead))
	}
	if errClose != nil {
		responseErrors = append(responseErrors, fmt.Errorf("close response body: %w", errClose))
	}
	if len(responseErrors) != 0 {
		return nil, errors.Join(responseErrors...)
	}
	return raw, nil
}
