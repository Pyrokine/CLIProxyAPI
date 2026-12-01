package main

import (
	"strings"
	"testing"
)

func TestProviderLoginFlagsEnableLoginMode(t *testing.T) {
	tests := []struct {
		name  string
		flags loginFlags
	}{
		{name: "xAI", flags: loginFlags{xaiLogin: true}},
		{name: "Devin", flags: loginFlags{devinLogin: true}},
		{name: "GitHub Copilot", flags: loginFlags{copilotLogin: true}},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				if !test.flags.isLoginMode() {
					t.Fatalf("%s login flag did not enable login mode", test.name)
				}
			},
		)
	}
}

func TestLoginProxyOption(t *testing.T) {
	const proxy = "socks5h://proxy.example.test:1080"
	const invalid = "https://name:fixture-only@proxy.example.test:99999"
	tests := []struct {
		name         string
		flags        loginFlags
		otherCommand bool
		wantError    string
	}{
		{name: "ordinary startup unchanged"},
		{name: "existing login without proxy", flags: loginFlags{login: true}},
		{name: "Codex callback", flags: loginFlags{codexLogin: true, proxyURL: proxy}},
		{name: "Codex device", flags: loginFlags{codexDeviceLogin: true, proxyURL: proxy}},
		{name: "Claude", flags: loginFlags{claudeLogin: true, proxyURL: proxy}},
		{name: "Antigravity", flags: loginFlags{antigravityLogin: true, proxyURL: proxy}},
		{name: "early mode has priority", flags: loginFlags{antigravityLogin: true, iflowLogin: true, proxyURL: proxy}},
		{name: "Kimi", flags: loginFlags{kimiLogin: true, proxyURL: proxy}},
		{name: "Kimi.ai", flags: loginFlags{kimiAILogin: true, proxyURL: proxy}},
		{name: "Meta", flags: loginFlags{metaLogin: true, proxyURL: proxy}},
		{name: "xAI", flags: loginFlags{xaiLogin: true, proxyURL: proxy}},
		{name: "Devin", flags: loginFlags{devinLogin: true, proxyURL: proxy}},
		{name: "Copilot", flags: loginFlags{copilotLogin: true, proxyURL: proxy}},
		{name: "missing login", flags: loginFlags{proxyURL: proxy}, wantError: "compatible OAuth login command"},
		{
			name: "earlier unsupported login", flags: loginFlags{qwenLogin: true, xaiLogin: true, proxyURL: proxy},
			wantError: "compatible OAuth login command",
		},
		{
			name: "config or plugin command", flags: loginFlags{claudeLogin: true, proxyURL: proxy}, otherCommand: true,
			wantError: "compatible OAuth login command",
		},
		{
			name: "invalid URL", flags: loginFlags{claudeLogin: true, proxyURL: invalid},
			wantError: "valid http, https, socks5 or socks5h",
		},
		{
			name: "explicit direct", flags: loginFlags{claudeLogin: true, proxyURL: "direct"},
			wantError: "valid http, https, socks5 or socks5h",
		},
		{
			name: "explicit none", flags: loginFlags{claudeLogin: true, proxyURL: "none"},
			wantError: "valid http, https, socks5 or socks5h",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				err := test.flags.validateProxy(test.otherCommand)
				if test.wantError == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("validation error = %v; want %q", err, test.wantError)
				}
				if strings.Contains(err.Error(), "fixture-only") {
					t.Fatal("validation error contains the proxy password")
				}
			},
		)
	}
}
