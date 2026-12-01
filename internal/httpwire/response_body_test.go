package httpwire

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type failingResponseBody struct {
	readErr, closeErr error
	closed            bool
}

func (b *failingResponseBody) Read([]byte) (int, error) { return 0, b.readErr }

func (b *failingResponseBody) Close() error {
	b.closed = true
	return b.closeErr
}

func TestReadResponseBodyAndClose(t *testing.T) {
	const want = "fixture response"
	if got, err := ReadResponseBodyAndClose(io.NopCloser(strings.NewReader(want))); err != nil || string(got) != want {
		t.Fatalf("response = %q, %v; want %q", got, err, want)
	}
	body := &failingResponseBody{readErr: errors.New("read failure"), closeErr: errors.New("close failure")}
	if got, err := ReadResponseBodyAndClose(body); !body.closed || got != nil ||
		!errors.Is(err, body.readErr) || !errors.Is(err, body.closeErr) {
		t.Fatalf("response = %q, %v; closed=%t; want both errors and no response", got, err, body.closed)
	}
}
