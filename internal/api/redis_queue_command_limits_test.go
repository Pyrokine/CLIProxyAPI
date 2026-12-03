package api

import (
	"bufio"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/redisqueue"
)

func TestRESPCommandBudgetCountsWireBytes(t *testing.T) {
	const command = "*3\r\n$4\r\nLPOP\r\n+usage\r\n:1\r\n"
	reader := bufio.NewReaderSize(strings.NewReader(command+command), 16)
	for range 2 {
		args, err := readRESPArray(reader, len(command))
		if err != nil || !slices.Equal(args, []string{"LPOP", "usage", "1"}) {
			t.Fatalf("command at byte limit = %v, %v", args, err)
		}
	}
	for _, limit := range []int{len("*3\r\n$4\r\nLPOP\r"), len(command) - 1} {
		reader.Reset(strings.NewReader(command))
		if _, err := readRESPArray(reader, limit); !errors.Is(err, errRedisCommandTooLarge) {
			t.Fatalf("command at byte limit %d returned %v, want byte budget error", limit, err)
		}
	}
}

type timeoutRESPReadFixture struct {
	net.Conn
	reader   *strings.Reader
	deadline time.Time
}

func (c *timeoutRESPReadFixture) SetReadDeadline(deadline time.Time) error {
	c.deadline = deadline
	return nil
}

func (c *timeoutRESPReadFixture) Read(p []byte) (int, error) {
	if c.deadline.IsZero() {
		return c.reader.Read(p[:1])
	}
	time.Sleep(time.Until(c.deadline))
	return 0, os.ErrDeadlineExceeded
}

func TestRESPCommandReadDeadlineOnTransportTimeout(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			conn := &timeoutRESPReadFixture{reader: strings.NewReader("*1\r\n$4\r\nPING\r\n")}
			start := time.Now()
			_, err := readRedisCommand(conn, bufio.NewReader(conn))
			if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != redisCommandReadTimeout {
				t.Fatalf("command read returned %v after %s", err, time.Since(start))
			}
		},
	)
}

func TestRESPCommandLimitsKeepAuthAndSubscriptionIdle(t *testing.T) {
	const password = "redis-command-fixture"
	t.Setenv("MANAGEMENT_PASSWORD", password)
	queue := redisqueue.NewQueue()
	server := newTestServerWithOptions(t, WithUsageQueue(queue))
	queue.SetEnabled(true)
	t.Cleanup(queue.Close)
	t.Cleanup(server.quotaScheduler.Stop)

	synctest.Test(
		t, func(t *testing.T) {
			client, transport := net.Pipe()
			defer func() {
				_ = transport.Close()
				_ = client.Close()
			}()
			conn := &redisTestConn{Conn: transport, remoteAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.routeMuxConnection(conn, nil)
			}()
			send := func(args ...string) {
				t.Helper()
				if err := writeTestRESPCommand(client, args...); err != nil {
					t.Fatalf("write %s command: %v", args[0], err)
				}
			}
			reader := bufio.NewReader(client)
			send("LPOP", "usage")
			if msg, err := readTestRESPError(reader); err != nil || msg != redisNoAuthMessage {
				t.Fatalf("unauthenticated reply = %q, %v", msg, err)
			}
			send("AUTH", "default", password)
			if msg, err := readTestRESPSimpleString(reader); err != nil || msg != "OK" {
				t.Fatalf("AUTH reply = %q, %v", msg, err)
			}
			queue.Enqueue([]byte("usage fixture"))
			send("LPOP", "usage")
			if msg, err := readTestRESPBulkString(reader); err != nil || string(msg) != "usage fixture" {
				t.Fatalf("authenticated LPOP reply = %q, %v", msg, err)
			}
			send("SUBSCRIBE", "usage")
			if err := readTestRESPSubscribe(reader, "usage"); err != nil {
				t.Fatalf("subscribe reply: %v", err)
			}
			notice, err := readRESPArrayOfBulkStrings(reader)
			if err != nil || len(notice) != 3 || string(notice[0]) != "message" || string(notice[1]) != "usage" ||
				string(notice[2]) != `{"support_refresh":true}` {
				t.Fatalf("subscription initial message = %q, %v", notice, err)
			}
			time.Sleep(2 * redisCommandReadTimeout)
			send("PING", "idle fixture")
			pong, err := readRESPArrayOfBulkStrings(reader)
			if err != nil || len(pong) != 2 || string(pong[0]) != "pong" || string(pong[1]) != "idle fixture" {
				t.Fatalf("subscription PING reply = %q, %v", pong, err)
			}
			send("QUIT")
			if msg, err := readTestRESPSimpleString(reader); err != nil || msg != "OK" {
				t.Fatalf("subscription QUIT reply = %q, %v", msg, err)
			}
			<-done
		},
	)
}
