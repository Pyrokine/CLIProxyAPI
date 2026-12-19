package cmd

import (
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/constant"
)

func DoGoogleUltraLogin(cfg *config.Config, options *LoginOptions) {
	_, savedPath, err := doLogin(cfg, options, constant.GoogleUltra, nil)
	if err != nil {
		handleOAuthError(err, "Google AI Ultra")
		return
	}
	printLoginSuccess(savedPath, "Google AI Ultra")
}
