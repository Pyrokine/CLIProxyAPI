package tui

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// Tab identifiers
const (
	tabDashboard = iota
	tabConfig
	tabAuthFiles
	tabAPIKeys
	tabOAuth
	tabUsage
	tabLogs
)

// app is the root bubbletea model that contains all tab sub-models.
type app struct {
	activeTab int
	tabs      []string

	standalone  bool
	logsEnabled bool

	authenticated  bool
	authInput      textinput.Model
	authError      string
	authConnecting bool
	exitError      error

	dashboard dashboardModel
	config    configTabModel
	auth      authTabModel
	keys      keysTabModel
	oauth     oauthTabModel
	usage     usageTabModel
	logs      logsTabModel

	client *Client

	width  int
	height int
	ready  bool

	// Track which tabs have been initialized (fetched data)
	initialized [7]bool
}

type authConnectMsg struct {
	cfg map[string]any
	err error
}

// newApp creates the root TUI application model.
func newApp(client *Client, secretKey string, hook *LogHook) app {
	standalone := hook != nil
	authRequired := !standalone
	ti := textinput.New()
	ti.CharLimit = 512
	ti.EchoMode = textinput.EchoPassword
	ti.EchoCharacter = '*'
	ti.SetValue(strings.TrimSpace(secretKey))
	ti.Focus()

	app := app{
		activeTab:     tabDashboard,
		standalone:    standalone,
		logsEnabled:   true,
		authenticated: !authRequired,
		authInput:     ti,
		dashboard:     newDashboardModel(client),
		config:        newConfigTabModel(client),
		auth:          newAuthTabModel(client),
		keys:          newKeysTabModel(client),
		oauth:         newOAuthTabModel(client),
		usage:         newUsageTabModel(client),
		logs:          newLogsTabModel(client, hook),
		client:        client,
		initialized: [7]bool{
			tabDashboard: true,
			tabLogs:      true,
		},
	}

	app.refreshTabs()
	if authRequired {
		app.initialized = [7]bool{}
	}
	app.setAuthInputPrompt()
	return app
}

func (a *app) Init() tea.Cmd {
	if !a.authenticated {
		return textinput.Blink
	}
	cmds := []tea.Cmd{a.dashboard.init()}
	if a.logsEnabled {
		cmds = append(cmds, a.logs.init())
	}
	return tea.Batch(cmds...)
}

func (a *app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width = msg.Width
		a.height = msg.Height
		a.ready = true
		if a.width > 0 {
			a.authInput.SetWidth(a.width - 6)
		}
		contentH := max(a.height-4, 1) // tab bar + status bar
		contentW := a.width
		a.dashboard.setSize(contentW, contentH)
		a.config.setSize(contentW, contentH)
		a.auth.setSize(contentW, contentH)
		a.keys.setSize(contentW, contentH)
		a.oauth.setSize(contentW, contentH)
		a.usage.setSize(contentW, contentH)
		a.logs.setSize(contentW, contentH)
		return a, nil

	case authConnectMsg:
		a.authConnecting = false
		if msg.err != nil {
			detail := msg.err.Error()
			if reply, ok := errors.AsType[*managementHTTPError](msg.err); ok {
				switch reply.code {
				case http.StatusNotFound, http.StatusMethodNotAllowed:
					a.exitError = errors.New(t("auth_gate_management_unavailable"))
					return a, tea.Quit
				case http.StatusUnauthorized:
					detail = t("auth_gate_bad_password")
				case http.StatusForbidden:
					detail = t("auth_gate_access_denied")
				default:
					detail = fmt.Sprintf("HTTP %d", reply.code)
				}
			}
			a.authError = fmt.Sprintf(t("auth_gate_connect_fail"), detail)
			return a, nil
		}
		a.authError = ""
		a.authenticated = true
		a.oauth.setProviders(msg.cfg)
		a.logsEnabled = a.standalone || isLogsEnabledFromConfig(msg.cfg)
		a.refreshTabs()
		a.initialized = [7]bool{}
		a.initialized[tabDashboard] = true
		cmds := []tea.Cmd{a.dashboard.init()}
		if a.logsEnabled {
			a.initialized[tabLogs] = true
			cmds = append(cmds, a.logs.init())
		}
		return a, tea.Batch(cmds...)

	case configUpdateMsg:
		var cmdLogs tea.Cmd
		if !a.standalone && msg.err == nil && msg.path == "logging-to-file" {
			logsEnabledConfig, okConfig := msg.value.(bool)
			if okConfig {
				logsEnabledBefore := a.logsEnabled
				a.logsEnabled = logsEnabledConfig
				if logsEnabledBefore != a.logsEnabled {
					a.refreshTabs()
				}
				if !a.logsEnabled {
					a.initialized[tabLogs] = false
				}
				if !logsEnabledBefore && a.logsEnabled {
					a.initialized[tabLogs] = true
					cmdLogs = a.logs.init()
				}
			}
		}

		var cmdConfig tea.Cmd
		a.config, cmdConfig = a.config.update(msg)
		if cmdConfig != nil && cmdLogs != nil {
			return a, tea.Batch(cmdConfig, cmdLogs)
		}
		if cmdConfig != nil {
			return a, cmdConfig
		}
		return a, cmdLogs

	case tea.KeyPressMsg:
		if !a.authenticated {
			switch msg.String() {
			case "ctrl+c", "q":
				return a, tea.Quit
			case "L":
				toggleLocale()
				a.refreshTabs()
				a.setAuthInputPrompt()
				return a, nil
			case "enter":
				if a.authConnecting {
					return a, nil
				}
				password := strings.TrimSpace(a.authInput.Value())
				if password == "" {
					a.authError = t("auth_gate_password_required")
					return a, nil
				}
				a.authError = ""
				a.authConnecting = true
				return a, a.connectWithPassword(password)
			default:
				var cmd tea.Cmd
				a.authInput, cmd = a.authInput.Update(msg)
				return a, cmd
			}
		}

		switch msg.String() {
		case "ctrl+c":
			return a, tea.Quit
		case "q":
			// Only quit if not in logs tab (where 'q' might be useful)
			if !a.logsEnabled || a.activeTab != tabLogs {
				return a, tea.Quit
			}
		case "L":
			toggleLocale()
			a.refreshTabs()
			return a.broadcastToAllTabs(localeChangedMsg{})
		case "tab":
			if len(a.tabs) == 0 {
				return a, nil
			}
			prevTab := a.activeTab
			a.activeTab = (a.activeTab + 1) % len(a.tabs)
			return a, a.initTabIfNeeded(prevTab)
		case "shift+tab":
			if len(a.tabs) == 0 {
				return a, nil
			}
			prevTab := a.activeTab
			a.activeTab = (a.activeTab - 1 + len(a.tabs)) % len(a.tabs)
			return a, a.initTabIfNeeded(prevTab)
		}
	}

	if !a.authenticated {
		var cmd tea.Cmd
		a.authInput, cmd = a.authInput.Update(msg)
		return a, cmd
	}

	// 异步结果始终交给所属标签，保留切换标签期间完成的请求
	switch data := msg.(type) {
	case dashboardDataMsg:
		a.oauth.setProviders(data.config)
		var cmd tea.Cmd
		a.dashboard, cmd = a.dashboard.update(msg)
		return a, cmd
	case configDataMsg:
		a.oauth.setProviders(data.config)
		var cmd tea.Cmd
		a.config, cmd = a.config.update(msg)
		return a, cmd
	case authFilesMsg, authActionMsg:
		var cmd tea.Cmd
		a.auth, cmd = a.auth.update(msg)
		return a, cmd
	case keysDataMsg, keyActionMsg:
		var cmd tea.Cmd
		a.keys, cmd = a.keys.update(msg)
		return a, cmd
	case oauthStartMsg, oauthPollMsg, oauthCallbackSubmitMsg, oauthCancelMsg:
		var cmd tea.Cmd
		a.oauth, cmd = a.oauth.update(msg)
		return a, cmd
	case usageDataMsg:
		var cmd tea.Cmd
		a.usage, cmd = a.usage.update(msg)
		return a, cmd
	case logsPollMsg, logsTickMsg, logLineMsg:
		if !a.logsEnabled {
			return a, nil
		}
		var cmd tea.Cmd
		a.logs, cmd = a.logs.update(msg)
		return a, cmd
	}

	// Route msg to active tab
	var cmd tea.Cmd
	switch a.activeTab {
	case tabDashboard:
		a.dashboard, cmd = a.dashboard.update(msg)
	case tabConfig:
		a.config, cmd = a.config.update(msg)
	case tabAuthFiles:
		a.auth, cmd = a.auth.update(msg)
	case tabAPIKeys:
		a.keys, cmd = a.keys.update(msg)
	case tabOAuth:
		a.oauth, cmd = a.oauth.update(msg)
	case tabUsage:
		a.usage, cmd = a.usage.update(msg)
	case tabLogs:
		a.logs, cmd = a.logs.update(msg)
	}

	return a, cmd
}

// localeChangedMsg is broadcast to all tabs when the user toggles locale.
type localeChangedMsg struct{}

func (a *app) refreshTabs() {
	names := tabNames()
	if a.logsEnabled {
		a.tabs = names
	} else {
		filtered := make([]string, 0, len(names)-1)
		for idx, name := range names {
			if idx == tabLogs {
				continue
			}
			filtered = append(filtered, name)
		}
		a.tabs = filtered
	}

	if len(a.tabs) == 0 {
		a.activeTab = tabDashboard
		return
	}
	if a.activeTab >= len(a.tabs) {
		a.activeTab = len(a.tabs) - 1
	}
}

func (a *app) initTabIfNeeded(_ int) tea.Cmd {
	if a.initialized[a.activeTab] {
		return nil
	}
	a.initialized[a.activeTab] = true
	switch a.activeTab {
	case tabDashboard:
		return a.dashboard.init()
	case tabConfig:
		return a.config.init()
	case tabAuthFiles:
		return a.auth.init()
	case tabAPIKeys:
		return a.keys.init()
	case tabOAuth:
		return a.oauth.init()
	case tabUsage:
		return a.usage.init()
	case tabLogs:
		if !a.logsEnabled {
			return nil
		}
		return a.logs.init()
	}
	return nil
}

func (a *app) View() tea.View {
	if !a.authenticated {
		return tea.View{Content: a.renderAuthView(), AltScreen: true}
	}

	if !a.ready {
		return tea.View{Content: t("initializing_tui"), AltScreen: true}
	}

	var sb strings.Builder

	// Tab bar
	sb.WriteString(a.renderTabBar())
	sb.WriteString("\n")

	// Content
	switch a.activeTab {
	case tabDashboard:
		sb.WriteString(a.dashboard.view())
	case tabConfig:
		sb.WriteString(a.config.view())
	case tabAuthFiles:
		sb.WriteString(a.auth.view())
	case tabAPIKeys:
		sb.WriteString(a.keys.view())
	case tabOAuth:
		sb.WriteString(a.oauth.view())
	case tabUsage:
		sb.WriteString(a.usage.view())
	case tabLogs:
		if a.logsEnabled {
			sb.WriteString(a.logs.view())
		}
	}

	// Status bar
	sb.WriteString("\n")
	sb.WriteString(a.renderStatusBar())

	return tea.View{Content: sb.String(), AltScreen: true}
}

func (a *app) renderAuthView() string {
	var sb strings.Builder

	sb.WriteString(titleStyle.Render(t("auth_gate_title")))
	sb.WriteString("\n")
	sb.WriteString(helpStyle.Render(t("auth_gate_help")))
	sb.WriteString("\n\n")
	if a.authConnecting {
		sb.WriteString(warningStyle.Render(t("auth_gate_connecting")))
		sb.WriteString("\n\n")
	}
	if strings.TrimSpace(a.authError) != "" {
		sb.WriteString(errorStyle.Render(a.authError))
		sb.WriteString("\n\n")
	}
	sb.WriteString(a.authInput.View())
	sb.WriteString("\n")
	sb.WriteString(helpStyle.Render(t("auth_gate_enter")))
	return sb.String()
}

func (a *app) renderTabBar() string {
	var tabs []string
	for i, name := range a.tabs {
		if i == a.activeTab {
			tabs = append(tabs, tabActiveStyle.Render(name))
		} else {
			tabs = append(tabs, tabInactiveStyle.Render(name))
		}
	}
	tabBar := lipgloss.JoinHorizontal(lipgloss.Top, tabs...)
	return tabBarStyle.Width(a.width).Render(tabBar)
}

func (a *app) renderStatusBar() string {
	left := strings.TrimRight(t("status_left"), " ")
	right := strings.TrimRight(t("status_right"), " ")

	width := max(a.width, 1)

	// statusBarStyle has left/right padding(1), so content area is width-2.
	contentWidth := max(width-2, 0)

	if lipgloss.Width(left) > contentWidth {
		left = fitStringWidth(left, contentWidth)
		right = ""
	}

	remaining := max(contentWidth-lipgloss.Width(left), 0)
	if lipgloss.Width(right) > remaining {
		right = fitStringWidth(right, remaining)
	}

	gap := max(contentWidth-lipgloss.Width(left)-lipgloss.Width(right), 0)
	return statusBarStyle.Width(width).Render(left + strings.Repeat(" ", gap) + right)
}

func fitStringWidth(text string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if lipgloss.Width(text) <= maxWidth {
		return text
	}

	out := ""
	for _, r := range text {
		next := out + string(r)
		if lipgloss.Width(next) > maxWidth {
			break
		}
		out = next
	}
	return out
}

func isLogsEnabledFromConfig(cfg map[string]any) bool {
	if cfg == nil {
		return true
	}
	value, ok := cfg["logging-to-file"]
	if !ok {
		return true
	}
	enabled, ok := value.(bool)
	if !ok {
		return true
	}
	return enabled
}

func (a *app) setAuthInputPrompt() {
	if a == nil {
		return
	}
	a.authInput.Prompt = fmt.Sprintf("  %s: ", t("auth_gate_password"))
}

func (a *app) connectWithPassword(password string) tea.Cmd {
	return func() tea.Msg {
		a.client.SetSecretKey(password)
		cfg, errGetConfig := a.client.GetConfig()
		return authConnectMsg{cfg: cfg, err: errGetConfig}
	}
}

// Run starts the TUI application.
// output specifies where bubbletea renders. If nil, defaults to os.Stdout.
func Run(client *Client, secretKey string, hook *LogHook, output io.Writer) error {
	if client == nil {
		return fmt.Errorf("TUI client is nil")
	}
	if output == nil {
		output = os.Stdout
	}
	app := new(newApp(client, secretKey, hook))
	p := tea.NewProgram(app, tea.WithOutput(output))
	if _, err := p.Run(); err != nil {
		return err
	}
	return app.exitError
}

func (a *app) broadcastToAllTabs(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	var cmd tea.Cmd

	a.dashboard, cmd = a.dashboard.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.config, cmd = a.config.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.auth, cmd = a.auth.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.keys, cmd = a.keys.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.oauth, cmd = a.oauth.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.usage, cmd = a.usage.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	a.logs, cmd = a.logs.update(msg)
	if cmd != nil {
		cmds = append(cmds, cmd)
	}

	return a, tea.Batch(cmds...)
}
