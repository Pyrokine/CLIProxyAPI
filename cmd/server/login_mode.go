package main

import (
	"errors"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/cmd"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
)

// loginFlags groups all login-related command-line flags.
type loginFlags struct {
	vertexImport       string
	vertexImportPrefix string
	projectID          string
	login              bool
	codexLogin         bool
	codexDeviceLogin   bool
	claudeLogin        bool
	qwenLogin          bool
	iflowLogin         bool
	iflowCookie        bool
	antigravityLogin   bool
	googleUltraLogin   bool
	kimiLogin          bool
	kimiAILogin        bool
	metaLogin          bool
	xaiLogin           bool
	devinLogin         bool
	copilotLogin       bool
	noBrowser          bool
	oauthCallbackPort  int
	proxyURL           string
}

func (f *loginFlags) validateProxy(otherCommand bool) error {
	if strings.TrimSpace(f.proxyURL) == "" {
		return nil
	}
	if !otherCommand && f.supportsLoginProxy() {
		if proxyutil.ValidRequestProxy(f.proxyURL) {
			return nil
		}
		return errors.New("-login-proxy requires a valid http, https, socks5 or socks5h proxy URL")
	}
	return errors.New("-login-proxy requires a compatible OAuth login command")
}

func (f *loginFlags) supportsLoginProxy() bool {
	// 以实际派发顺序判断多个登录参数同时出现时选中的入口
	switch {
	case f.vertexImport != "", f.login:
		return false
	case f.antigravityLogin, f.googleUltraLogin, f.codexLogin, f.codexDeviceLogin, f.claudeLogin:
		return true
	case f.qwenLogin, f.iflowLogin, f.iflowCookie:
		return false
	default:
		return f.kimiLogin || f.kimiAILogin || f.metaLogin || f.xaiLogin || f.devinLogin || f.copilotLogin
	}
}

// isLoginMode returns true when any login-related flag is set.
func (f *loginFlags) isLoginMode() bool {
	return f.vertexImport != "" ||
		f.login || f.googleUltraLogin || f.codexLogin || f.codexDeviceLogin || f.claudeLogin ||
		f.qwenLogin || f.iflowLogin || f.iflowCookie || f.antigravityLogin || f.kimiLogin || f.kimiAILogin ||
		f.metaLogin || f.xaiLogin || f.devinLogin || f.copilotLogin
}

// runLoginMode dispatches to the appropriate login command.
// Returns true if a login mode was handled, false if none matched.
func runLoginMode(cfg *config.Config, flags *loginFlags) bool {
	if !flags.isLoginMode() {
		return false
	}

	options := &cmd.LoginOptions{
		NoBrowser:    flags.noBrowser,
		CallbackPort: flags.oauthCallbackPort,
		ProxyURL:     flags.proxyURL,
	}

	switch {
	case flags.vertexImport != "":
		cmd.DoVertexImport(cfg, flags.vertexImport, flags.vertexImportPrefix)
	case flags.login:
		cmd.DoLogin(cfg, flags.projectID, options)
	case flags.antigravityLogin:
		cmd.DoAntigravityLogin(cfg, options)
	case flags.googleUltraLogin:
		cmd.DoGoogleUltraLogin(cfg, options)
	case flags.codexLogin:
		cmd.DoCodexLogin(cfg, options)
	case flags.codexDeviceLogin:
		cmd.DoCodexDeviceLogin(cfg, options)
	case flags.claudeLogin:
		cmd.DoClaudeLogin(cfg, options)
	case flags.qwenLogin:
		cmd.DoQwenLogin(cfg, options)
	case flags.iflowLogin:
		cmd.DoIFlowLogin(cfg, options)
	case flags.iflowCookie:
		cmd.DoIFlowCookieAuth(cfg, options)
	case flags.kimiLogin:
		cmd.DoKimiLogin(cfg, options, "kimi")
	case flags.kimiAILogin:
		cmd.DoKimiLogin(cfg, options, "kimi-ai")
	case flags.metaLogin:
		cmd.DoMetaLogin(cfg, options)
	case flags.xaiLogin:
		cmd.DoXAILogin(cfg, options)
	case flags.devinLogin:
		cmd.DoDevinLogin(cfg, options)
	case flags.copilotLogin:
		cmd.DoCopilotLogin(cfg, options)
	}

	return true
}
