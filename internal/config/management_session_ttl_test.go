package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagementSessionTTLYAML(t *testing.T) {
	const field = "remote-management.session-ttl-seconds"
	for _, tc := range []struct {
		name, source string
		want         time.Duration
		invalid      bool
	}{
		{name: "omitted", source: "port: 8080\n"},
		{name: "zero", source: "remote-management: {session-ttl-seconds: 0}\n"},
		{name: "positive", source: "remote-management: {session-ttl-seconds: 45}\n", want: 45 * time.Second},
		{
			name: "maximum", source: "remote-management: {session-ttl-seconds: 9223372036}\n",
			want: 9223372036 * time.Second,
		},
		{
			name:   "merged",
			source: "defaults: &defaults {session-ttl-seconds: 60}\nremote-management: {<<: *defaults}\n",
			want:   time.Minute,
		},
		{name: "negative", source: "remote-management: {session-ttl-seconds: -1}\n", invalid: true},
		{name: "fraction", source: "remote-management: {session-ttl-seconds: 0.5}\n", invalid: true},
		{name: "string", source: "remote-management: {session-ttl-seconds: '1'}\n", invalid: true},
		{name: "null", source: "remote-management: {session-ttl-seconds: null}\n", invalid: true},
		{name: "duration overflow", source: "remote-management: {session-ttl-seconds: 9223372037}\n", invalid: true},
		{
			name: "integer overflow", source: "remote-management: {session-ttl-seconds: 18446744073709551616}\n",
			invalid: true,
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadConfig(path)
				if tc.invalid {
					if err == nil || !strings.Contains(err.Error(), field) {
						t.Fatalf("invalid session TTL accepted or misreported: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := cfg.ManagementSessionTTL(); got != tc.want {
					t.Fatalf("session TTL = %s, want %s", got, tc.want)
				}
			},
		)
	}
}
