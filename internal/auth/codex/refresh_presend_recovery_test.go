package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

type failingRefreshWriteConn struct {
	net.Conn
	bytes int
}

func (c failingRefreshWriteConn) Write(p []byte) (int, error) {
	n, _ := c.Conn.Write(p[:c.bytes])
	return n, io.ErrUnexpectedEOF
}

func TestCodexRefreshRequestClassifiesOnlyZeroWireWrites(t *testing.T) {
	for _, bytesWritten := range []int{0, 1} {
		t.Run(
			fmt.Sprint(bytesWritten), func(t *testing.T) {
				transport := &http.Transport{
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						client, server := net.Pipe()
						t.Cleanup(func() { _ = server.Close() })
						go func() { _, _ = io.Copy(io.Discard, server) }()
						return failingRefreshWriteConn{Conn: client, bytes: bytesWritten}, nil
					},
				}
				client := NewAuth(nil, &http.Client{Transport: transport})
				req, err := http.NewRequestWithContext(
					t.Context(),
					http.MethodPost,
					"http://issuer.invalid/token",
					strings.NewReader("synthetic"),
				)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = client.sendRefresh(req); IsRefreshPreSendError(err) != (bytesWritten == 0) ||
					IsRefreshOutcomeUnknown(err) != (bytesWritten > 0) {
					t.Fatalf("wrote %d bytes: %v", bytesWritten, err)
				}
			},
		)
	}
}

func TestCodexFileClaimCancellationDoesNotDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ctx = WithRefreshJournal(ctx, FileRefreshJournal{Dir: t.TempDir()})
	_, err := journalRefresh(
		ctx, "client", "synthetic", func() (*TokenData, error) {
			t.Fatal("refresh attempted without a durable claim")
			return nil, nil
		}, func(*TokenData) (string, string) { return "", "" },
	)
	if !errors.Is(err, context.Canceled) || !IsRefreshPreSendError(err) {
		t.Fatalf("claim error = %v", err)
	}
}
