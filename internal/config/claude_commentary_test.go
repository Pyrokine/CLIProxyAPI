package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeCodexCommentaryConfig(t *testing.T) {
	for name, fixture := range map[string]struct {
		yaml    string
		visible bool
	}{
		"absent": {yaml: "client:\n  codex:\n    enable-apply-patch: true\n"},
		"enabled": {
			yaml:    "client:\n  codex:\n    enable-apply-patch: true\n  claude:\n    show-codex-commentary: true\n",
			visible: true,
		},
	} {
		t.Run(
			name, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "fixture.yaml")
				if err := os.WriteFile(file, []byte(fixture.yaml), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadConfig(file)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Client.Claude.ShowCodexCommentary != fixture.visible || !cfg.Client.Codex.EnableApplyPatch {
					t.Fatalf("unexpected client config: %+v", cfg.Client)
				}
			},
		)
	}
}
