package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTLSHandshakeTimeoutYAML(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
		want time.Duration
		bad  bool
	}{
		{name: "omitted", yaml: "port: 8080\n"},
		{name: "zero", yaml: "tls-handshake-timeout-seconds: 0\n"},
		{name: "positive", yaml: "tls-handshake-timeout-seconds: 3\n", want: 3 * time.Second},
		{name: "maximum", yaml: "tls-handshake-timeout-seconds: 9223372036\n", want: 9223372036 * time.Second},
		{
			name: "merged", yaml: "defaults: &defaults\n  tls-handshake-timeout-seconds: 2\n<<: *defaults\n",
			want: 2 * time.Second,
		},
		{name: "negative", yaml: "tls-handshake-timeout-seconds: -1\n", bad: true},
		{name: "fractional", yaml: "tls-handshake-timeout-seconds: 1.5\n", bad: true},
		{name: "string", yaml: "tls-handshake-timeout-seconds: '1'\n", bad: true},
		{name: "null", yaml: "tls-handshake-timeout-seconds: null\n", bad: true},
		{name: "duration overflow", yaml: "tls-handshake-timeout-seconds: 9223372037\n", bad: true},
		{name: "integer overflow", yaml: "tls-handshake-timeout-seconds: 18446744073709551616\n", bad: true},
		{
			name: "merged invalid", yaml: "defaults: &defaults\n  tls-handshake-timeout-seconds: 2.5\n<<: *defaults\n",
			bad: true,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(test.yaml), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadConfig(path)
				if test.bad {
					if err == nil || !strings.Contains(err.Error(), "tls-handshake-timeout-seconds") {
						t.Fatalf("invalid TLS handshake timeout accepted or misreported: %v", err)
					}
					return
				}
				if err != nil || cfg.TLSHandshakeTimeout() != test.want {
					t.Fatalf(
						"TLS handshake timeout = %s, want %s, error = %v", cfg.TLSHandshakeTimeout(), test.want, err,
					)
				}
			},
		)
	}
}
