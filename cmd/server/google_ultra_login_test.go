package main

import (
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestGoogleUltraLoginDispatch(t *testing.T) {
	flags := &loginFlags{googleUltraLogin: true, proxyURL: "http://127.0.0.1:10000"}
	if !flags.isLoginMode() || flags.validateProxy(false) != nil || !flags.supportsLoginProxy() {
		t.Fatal("Google AI Ultra login flag bypassed login mode or proxy validation")
	}
	flags.proxyURL = ""
	if !runLoginMode(&config.Config{}, flags) {
		t.Fatal("unconfigured login fell through to server startup")
	}
}
