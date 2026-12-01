package cmd

import (
	"context"
	"fmt"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoCopilotLogin 使用 GitHub 设备授权并通过当前凭证存储保存结果
func DoCopilotLogin(cfg *config.Config, options *LoginOptions) {
	opts := &sdkAuth.LoginOptions{}
	if options != nil {
		opts.NoBrowser = options.NoBrowser
		opts.ProxyURL = options.ProxyURL
	}
	_, path, err := newAuthManager().Login(context.Background(), copilot.Provider, cfg, opts)
	if err != nil {
		log.Errorf("GitHub Copilot authentication failed: %v", err)
		return
	}
	if path != "" {
		fmt.Printf("Authentication saved to %s\n", path)
	}
	fmt.Println("GitHub Copilot authentication successful")
}
