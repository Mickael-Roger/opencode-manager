package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mickael-menu/opencode-manager/internal/agent"
	"github.com/mickael-menu/opencode-manager/internal/config"
	"github.com/mickael-menu/opencode-manager/internal/module"
	"github.com/mickael-menu/opencode-manager/internal/runtime"
	"github.com/mickael-menu/opencode-manager/internal/workspace"
)

// appVersion is the build version shown as "Rev" in the header. It is injected
// at release time from the git tag via -ldflags (see .github/workflows/package.yml)
// and stays "dev" for local builds, so it never needs to be edited by hand.
var appVersion = "dev"

// npmPackageName is the published package queried for update checks. It must
// stay in sync with the "name" field in package.json.
const npmPackageName = "@mickaelroger78/opencode-manager"

type model struct {
	cfg                config.Config
	registry           workspace.Registry
	templateRegistry   workspace.TemplateRegistry
	lifecycle          workspace.Lifecycle
	lifecycleErr       string
	workspaces         []workspace.Summary
	statuses           map[string]workspace.Status
	statusRecency      map[string]uint64
	statusSequence     uint64
	workspacePos       int
	selectedWorkspaces map[string]bool
	width              int
	height             int
	runtimeName        string
	runtimeError       string
	loadError          string
	message            string
	quitConfirmation   bool
	errorTitle         string
	errorMessage       string

	// baseImageReady gates the whole dashboard: until the managed base image
	// finishes building (baseImageReadyMsg), the UI shows a blocking overlay and
	// ignores every key except quit, so a workspace can't be created against a
	// base image that does not exist yet. baseImageErr holds the build failure,
	// if any, so the overlay can surface it instead of spinning forever.
	baseImageReady       bool
	baseImageErr         string
	compatibilityWarning string
	// baseSpinnerFrame advances on baseSpinnerTickMsg to animate the building
	// indicator; it only ticks while the base image is still being built.
	baseSpinnerFrame int

	command       string
	commandMode   bool
	busTarget     *workspace.Summary
	busGroup      string
	filter        string
	filterMode    bool
	createMode    bool
	createName    string
	confirmDelete bool
	dialogFocus   int // 0 = OK/primary button, 1 = Cancel
	showHelp      bool
	showDescribe  bool
	showLogs      bool
	logLines      []logLine
	logScroll     int
	logFollow     bool
	logLoading    bool
	logDirty      bool
	logError      string
	logWorkspace  string
	logCancel     context.CancelFunc
	logEvents     <-chan tea.Msg
	tokens        map[string]tokenState

	// templates page (the ":templates" view; see templates.go). templatesMode
	// swaps the workspace table for the template list and reroutes key handling.
	templatesMode      bool
	templates          []workspace.Template
	templatePos        int
	templateFilter     string
	templateFilterMode bool

	// template create dialog: collecting a new template's name before opening the
	// module editor against it.
	templateCreateMode bool
	templateCreateName string

	// New Workspace dialog selectors: createDefaultRuntime is always shown;
	// createTemplates are optional templates shown below it.
	// available to optionally seed the workspace, shown as an inline selector under
	// the name field. createTemplatePos == 0 means "no template"; i means
	// createTemplates[i-1]. createFocus tracks which dialog element has focus (see
	// the createFocus* constants).
	createTemplates      []workspace.Template
	createTemplatePos    int
	createDefaultRuntime string
	createFocus          int

	// attach picker dialog (Ctrl+A): choose which agent runtime to attach with.
	// attachPickChoices holds the selected workspace's enabled runtimes and
	// attachPickCursor the highlighted row, preseeded with the default runtime.
	attachPickMode    bool
	attachPickChoices []string
	attachPickCursor  int

	// installing holds workspaces whose module install/uninstall job is still
	// running. Interactive container access (attach/shell) is frozen for these
	// so a user can't reach OpenCode mid-install, before scripts finish and the
	// server has reloaded. Keyed by workspace name; entry added when the job is
	// kicked off and removed when its editApplyMsg arrives.
	installing map[string]bool

	// provisioning holds workspaces whose initial image build + container
	// creation is still running. Until it completes the container does not yet
	// exist, so the runtime reports it as "missing"; this set lets the STATUS
	// column show "creating" instead. Keyed by workspace name; entry added when
	// createWorkspace kicks off provisioning and removed when its
	// provisionWorkspaceMsg arrives.
	provisioning map[string]bool
	updating     map[string]bool
	// recreating tracks workspaces whose container is being removed and started
	// fresh (see recreateSelected), shown as "recreating" in the STATUS column.
	recreating map[string]bool

	// set when the npm registry reports a newer release than appVersion; the
	// header shows an "update available" notice (see checkForUpdate).
	updateLatest string

	// module edit flow (see edit.go)
	editMode            bool
	editEntries         []editEntry
	editPos             int
	editRuntimeChoices  []string
	editRuntimePos      int
	editOriginalRuntime string
	// editTemplateMode makes the module editor act on editTemplate (saving it)
	// instead of a selected workspace's live modules. See editTemplate/applyTemplateEdit.
	editTemplateMode bool
	editTemplate     workspace.Template
	// editCollapsed records which categories are collapsed in the module browser.
	// Categories start collapsed: the browser opens showing only category headers,
	// and the user expands one (enter) to reveal its modules.
	editCollapsed map[string]bool
	// editFilter narrows the module browser to entries whose name, description,
	// category, or instance label match; editFilterMode is true while typing it.
	editFilter      string
	editFilterMode  bool
	catalogErr      string
	editPrompting   bool
	editPromptMod   module.Module
	editPromptRow   int // editEntries index that triggered the prompt flow
	editPromptIdx   int
	editPromptInput string
	editPromptVals  map[string]string
	// selector state for select/multiselect prompts (the active prompt's choices)
	editPromptOptions []string
	editPromptChosen  []bool
	editPromptCursor  int

	// import picker state: choosing which host accounts to import as new
	// instances of a multi-instance module (e.g. existing AWS profiles).
	editImporting       bool
	editImportMod       module.Module
	editImportRow       int // editEntries index of the triggering add row
	editImportOptions   []string
	editImportChosen    []bool
	editImportCursor    int
	editImportManualIdx int // cursor position of the "add manually" action row

	// single-page form state: collecting all of a multi-instance module's
	// prompt values at once for a manually-added entry.
	editFormMode   bool
	editFormMod    module.Module
	editFormRow    int // editEntries index of the triggering add row
	editFormVals   []string
	editFormCursor int
}

// tokenState caches the tokscale token-usage synthesis for one workspace.
type tokenState struct {
	loading bool
	loaded  bool
	err     string
	usage   workspace.TokenUsage
}

// action mirrors a k9s menu entry: a hotkey, the command word typed after ":",
// and a human description shown in the keyboard menu and help.
type action struct {
	Key  string
	Cmd  string
	Desc string
}

var actions = []action{
	{Key: "i", Cmd: "improve", Desc: "Self improvement"},
	{Key: "", Cmd: "attach", Desc: "Attach"},
	{Key: "ctrl+a", Cmd: "attach-pick", Desc: "Attach with…"},
	{Key: "s", Cmd: "shell", Desc: "Shell"},
	{Key: "t", Cmd: "toggle", Desc: "Start/Stop"},
	{Key: "d", Cmd: "describe", Desc: "Describe"},
	{Key: "l", Cmd: "logs", Desc: "Logs"},
	{Key: "e", Cmd: "edit", Desc: "Edit"},
	{Key: "u", Cmd: "update", Desc: "Update"},
	{Key: "r", Cmd: "recreate", Desc: "Recreate"},
	{Key: "c", Cmd: "create", Desc: "Create"},
	{Key: "ctrl-d", Cmd: "delete", Desc: "Delete"},
}

// resourceKind is a view the ":" prompt can switch to, k9s-style: ":" is no
// longer a general command line, only a way to jump between kinds. Right now the
// only kinds are the workspaces and templates pages.
type resourceKind struct {
	name    string
	aliases []string
}

var kinds = []resourceKind{
	{name: "workspaces", aliases: []string{"workspace", "ws"}},
	{name: "templates", aliases: []string{"template", "tmpl"}},
}

// resolveKind matches typed text against a kind's canonical name or an alias and
// returns the canonical name, or "" when nothing matches.
func resolveKind(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	for _, k := range kinds {
		if text == k.name {
			return k.name
		}
		for _, a := range k.aliases {
			if text == a {
				return k.name
			}
		}
	}
	return ""
}

// k9s default ("stock") skin colors.
var (
	colBorder      = lipgloss.Color("#1e90ff") // dodgerblue
	colBorderFocus = lipgloss.Color("#87cefa") // lightskyblue
	colTitle       = lipgloss.Color("#00ffff") // aqua
	colCounter     = lipgloss.Color("#ffefd5") // papayawhip
	colFilter      = lipgloss.Color("#2e8b57") // seagreen
	colMenuKey     = lipgloss.Color("#1e90ff") // dodgerblue
	colMenuText    = lipgloss.Color("#ffffff") // white
	colInfoKey     = lipgloss.Color("#ffa500") // orange
	colInfoVal     = lipgloss.Color("#ffffff") // white
	colLogo        = lipgloss.Color("#ffa500") // orange
	colBody        = lipgloss.Color("#5f9ea0") // cadetblue
	colHeader      = lipgloss.Color("#ffffff") // white
	colCursorFg    = lipgloss.Color("#000000") // black
	colCursorBg    = lipgloss.Color("#00ffff") // aqua
	colError       = lipgloss.Color("#ff5f5f") // red
	colRunning     = lipgloss.Color("#5fff87") // green
	colStopped     = lipgloss.Color("#ffaf00") // orange
	colStarting    = lipgloss.Color("#ffd75f") // yellow
	colMuted       = lipgloss.Color("#5f9ea0") // cadetblue/gray
)

var (
	infoKeyStyle   = lipgloss.NewStyle().Foreground(colInfoKey)
	infoValStyle   = lipgloss.NewStyle().Foreground(colInfoVal)
	menuKeyStyle   = lipgloss.NewStyle().Foreground(colMenuKey)
	menuTextStyle  = lipgloss.NewStyle().Foreground(colMenuText)
	logoStyle      = lipgloss.NewStyle().Foreground(colLogo).Bold(true)
	titleStyle     = lipgloss.NewStyle().Foreground(colTitle)
	counterStyle   = lipgloss.NewStyle().Foreground(colCounter)
	headerStyle    = lipgloss.NewStyle().Foreground(colHeader).Bold(true)
	updateStyle    = lipgloss.NewStyle().Foreground(colStarting).Bold(true)
	bodyStyle      = lipgloss.NewStyle().Foreground(colBody)
	mutedStyle     = lipgloss.NewStyle().Foreground(colMuted)
	errorStyle     = lipgloss.NewStyle().Foreground(colError)
	cursorStyle    = lipgloss.NewStyle().Foreground(colCursorFg).Background(colCursorBg).Bold(true)
	selectionStyle = lipgloss.NewStyle().Foreground(colCursorFg).Background(colRunning).Bold(true)
	crumbStyle     = lipgloss.NewStyle().Foreground(colCursorFg).Background(colCursorBg).Bold(true).Padding(0, 1)
	filterStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(colFilter).Bold(true).Padding(0, 1)
	promptStyle    = lipgloss.NewStyle().Foreground(colTitle)
	borderStyle    = lipgloss.NewStyle().Foreground(colBorder)

	// module editor
	editCategoryStyle = lipgloss.NewStyle().Foreground(colFilter).Bold(true)
	editGroupStyle    = lipgloss.NewStyle().Foreground(colTitle).Bold(true)
	editAddStyle      = lipgloss.NewStyle().Foreground(colInfoKey)

	// k9s dialog ("Dialog") skin.
	dialogText      = lipgloss.NewStyle().Foreground(colBody)                                                                       // cadetblue
	dialogLabel     = lipgloss.NewStyle().Foreground(colMenuText).Bold(true)                                                        // white
	dialogButton    = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(lipgloss.Color("#483d8b")).Padding(0, 2) // darkslateblue
	dialogButtonHot = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(colBorder).Bold(true).Padding(0, 2)      // dodgerblue focus
	dialogButtonOff = lipgloss.NewStyle().Foreground(lipgloss.Color("#777777")).Background(lipgloss.Color("#333333")).Padding(0, 2) // disabled/greyed

	// Confirm-delete buttons: a destructive OK (red) versus a safe Cancel (green),
	// so the two read as clearly different and the dangerous choice stands out. The
	// focused button is the bright, bold variant; the unfocused one is dimmed.
	dialogButtonDanger    = lipgloss.NewStyle().Foreground(lipgloss.Color("#ffffff")).Background(lipgloss.Color("#5f0000")).Padding(0, 2) // dim red
	dialogButtonDangerHot = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(colError).Bold(true).Padding(0, 2)       // bright red focus
	dialogButtonSafe      = lipgloss.NewStyle().Foreground(lipgloss.Color("#cccccc")).Background(lipgloss.Color("#2f4f4f")).Padding(0, 2) // dim slate
	dialogButtonSafeHot   = lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(colRunning).Bold(true).Padding(0, 2)     // bright green focus
)

var logoLines = []string{
	" ██████╗  ██████╗███╗   ███╗",
	"██╔═══██╗██╔════╝████╗ ████║",
	"██║   ██║██║     ██╔████╔██║",
	"██║   ██║██║     ██║╚██╔╝██║",
	"╚██████╔╝╚██████╗██║ ╚═╝ ██║",
	" ╚═════╝  ╚═════╝╚═╝     ╚═╝",
}

type workspaceListMsg struct {
	workspaces []workspace.Summary
	err        error
}

type runtimeStatusMsg struct {
	name string
	err  error
}

type statusListMsg struct {
	statuses []workspace.Status
}

type lifecycleActionMsg struct {
	action string
	name   string
	err    error
}

type provisionWorkspaceMsg struct {
	name string
	err  error
}

type updateActionMsg struct {
	name string
	err  error
}

type baseImageReadyMsg struct {
	err error
}

type attachReadyMsg struct {
	noun string // "Attach" or "Shell"
	name string
	cmd  tea.Cmd
	err  error
}

type tokenUsageMsg struct {
	name  string
	usage workspace.TokenUsage
	err   error
}

type sessionLogMsg struct {
	name  string
	lines []logLine
	err   error
}

type logLineKind uint8

const (
	logSpacer logLineKind = iota
	logUser
	logAssistant
	logReasoning
	logTool
	logToolOutput
	logPanel
	logPanelMuted
	logDiffAdded
	logDiffRemoved
	logTodo
	logError
)

type logLine struct {
	text   string
	kind   logLineKind
	source string
}

type sessionLogEventMsg struct{ name string }

type sessionLogEventErrorMsg struct {
	name string
	err  error
}

// updateAvailableMsg is emitted by checkForUpdate when the npm registry
// advertises a release newer than the running appVersion.
type updateAvailableMsg struct {
	latest string
}

type quitConfirmationExpiredMsg struct{}

const quitConfirmationMessage = "If you really want to quit, press Ctrl-C again."

func quitConfirmationCmd() tea.Cmd {
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg {
		return quitConfirmationExpiredMsg{}
	})
}

// tickMsg drives periodic refresh of container/activity statuses so the
// dashboard reflects opencode activity without any user interaction.
type tickMsg time.Time

const refreshInterval = 2 * time.Second

func tickCmd() tea.Cmd {
	return tea.Tick(refreshInterval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// baseSpinnerTickMsg drives the base-image building animation. It runs on its
// own fast interval (the 2s refresh tick is far too slow to look alive) and
// only while the image is still being built.
type baseSpinnerTickMsg time.Time

const baseSpinnerInterval = 110 * time.Millisecond

func baseSpinnerCmd() tea.Cmd {
	return tea.Tick(baseSpinnerInterval, func(t time.Time) tea.Msg {
		return baseSpinnerTickMsg(t)
	})
}

// bellCmd rings the terminal bell. It writes to stderr so it does not corrupt
// the alt-screen buffer rendered on stdout.
func bellCmd() tea.Cmd {
	return func() tea.Msg {
		fmt.Fprint(os.Stderr, "\a")
		return nil
	}
}

func Run(cfg config.Config) error {
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return errors.New("opencode-manager must be run from an interactive terminal")
	}

	slog.Info("starting TUI", "runtime", cfg.Runtime)

	program := tea.NewProgram(
		newModel(cfg),
		tea.WithInput(os.Stdin),
		tea.WithOutput(os.Stdout),
		tea.WithAltScreen(),
	)
	_, err := program.Run()
	return err
}

func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	if err != nil {
		return false
	}

	return info.Mode()&os.ModeCharDevice != 0
}

func newModel(cfg config.Config) model {
	lifecycle, err := workspace.NewLifecycle(cfg)
	lifecycleErr := ""
	if err != nil {
		slog.Error("failed to initialize workspace lifecycle", "error", err)
		lifecycleErr = err.Error()
	}

	return model{
		cfg:                  cfg,
		registry:             workspace.NewRegistry(cfg),
		templateRegistry:     workspace.NewTemplateRegistry(cfg),
		lifecycle:            lifecycle,
		lifecycleErr:         lifecycleErr,
		statuses:             map[string]workspace.Status{},
		statusRecency:        map[string]uint64{},
		tokens:               map[string]tokenState{},
		installing:           map[string]bool{},
		provisioning:         map[string]bool{},
		updating:             map[string]bool{},
		selectedWorkspaces:   map[string]bool{},
		width:                100,
		height:               30,
		message:              "Creating the base image...",
		compatibilityWarning: config.BaseImageCompatibilityWarning(appVersion, cfg.BaseImage.Name),
	}
}

// reloadLifecycleConfig picks up edits to the global config before an operation
// that may replace a container. Container specs include global settings such as
// extraMounts, so retaining the startup snapshot would otherwise hide changes.
func (m model) reloadLifecycleConfig() (model, error) {
	cfg, err := config.Load("")
	if err != nil {
		return m, err
	}
	lifecycle, err := workspace.NewLifecycle(cfg)
	if err != nil {
		return m, err
	}
	m.cfg = cfg
	m.registry = workspace.NewRegistry(cfg)
	m.templateRegistry = workspace.NewTemplateRegistry(cfg)
	m.lifecycle = lifecycle
	m.lifecycleErr = ""
	m.compatibilityWarning = config.BaseImageCompatibilityWarning(appVersion, cfg.BaseImage.Name)
	return m, nil
}

func (m model) Init() tea.Cmd {
	return tea.Batch(m.loadWorkspaces, m.checkRuntime, m.ensureBaseImage, checkForUpdate, tickCmd(), baseSpinnerCmd())
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case quitConfirmationExpiredMsg:
		m.quitConfirmation = false
		if m.message == quitConfirmationMessage {
			m.message = ""
		}
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			if m.quitConfirmation {
				return m, tea.Quit
			}
			m.quitConfirmation = true
			m.message = quitConfirmationMessage
			return m, quitConfirmationCmd()
		}
		return m.updateKey(msg)
	case workspaceListMsg:
		if msg.err != nil {
			slog.Error("failed to load workspaces", "error", msg.err)
			m.loadError = msg.err.Error()
			m.showError("Load Workspaces", fmt.Sprintf("Failed to load workspaces: %v", msg.err))
			m.workspaces = nil
			return m, nil
		}

		m.loadError = ""
		selectedName := m.selectedWorkspaceName()
		m.workspaces = msg.workspaces
		m.pruneWorkspaceStatusState()
		m.orderWorkspaces(selectedName)
		return m, m.loadStatuses
	case runtimeStatusMsg:
		m.runtimeName = msg.name
		if msg.err != nil {
			slog.Warn("container runtime unavailable", "runtime", msg.name, "error", msg.err)
			m.runtimeError = msg.err.Error()
		} else {
			m.runtimeError = ""
		}
	case statusListMsg:
		next := make(map[string]workspace.Status, len(msg.statuses))
		ring := false
		var cmds []tea.Cmd
		for _, status := range msg.statuses {
			name := status.Workspace.Manifest.Name
			if status.CheckPending {
				// A failed observation is not a workspace state transition. Keep
				// the last snapshot without bells, reordering, or token refreshes.
				// Without a snapshot the row stays in its initial "checking" state.
				if prev, ok := m.statuses[name]; ok {
					prev.Workspace = status.Workspace
					next[name] = prev
				}
				continue
			}
			if prev, ok := m.statuses[name]; ok && statusChanged(prev, status) {
				if m.statusRecency == nil {
					m.statusRecency = map[string]uint64{}
				}
				m.statusSequence++
				m.statusRecency[name] = m.statusSequence
			}
			// Ring the bell when a workspace newly starts needing a human
			// (blocked on an approval prompt).
			if status.Activity == workspace.ActivityWaiting {
				if prev, ok := m.statuses[name]; !ok || prev.Activity != workspace.ActivityWaiting {
					ring = true
				}
			}
			next[name] = status

			// Refresh token usage via tokscale at launch (the first time we see the
			// container running) and whenever a workspace finishes a working turn
			// (working -> anything else), so the TOKENS column stays current without
			// running tokscale on every 2s tick. The last-known totals are kept when
			// the container stops, so the column still shows a value while idle.
			if status.Container == runtime.StatusRunning {
				prev, hadPrev := m.statuses[name]
				startedRunning := !hadPrev || prev.Container != runtime.StatusRunning
				finishedWorking := hadPrev && prev.Activity == workspace.ActivityWorking && status.Activity != workspace.ActivityWorking
				st, tracked := m.tokens[name]
				if !(tracked && st.loading) && (startedRunning || finishedWorking || !st.loaded) {
					m.tokens[name] = tokenState{loading: true}
					cmds = append(cmds, m.fetchTokenUsage(status.Workspace))
				}
			}
		}
		m.statuses = next
		m.orderWorkspaces(m.selectedWorkspaceName())
		if ring {
			cmds = append(cmds, bellCmd())
		}
		if len(cmds) > 0 {
			return m, tea.Batch(cmds...)
		}
	case tickMsg:
		return m, tea.Batch(m.loadStatuses, tickCmd())
	case baseSpinnerTickMsg:
		// Stop animating (and stop rescheduling) once the build settles either
		// way; the overlay disappears on success and freezes on error.
		if m.baseImageReady || m.baseImageErr != "" {
			return m, nil
		}
		m.baseSpinnerFrame++
		return m, baseSpinnerCmd()
	case lifecycleActionMsg:
		if msg.action == "Recreate" {
			delete(m.recreating, msg.name)
		}
		if msg.err != nil {
			slog.Error("lifecycle action failed", "action", msg.action, "workspace", msg.name, "error", msg.err)
			m.showError(msg.action, fmt.Sprintf("%s failed for %s: %v", msg.action, msg.name, msg.err))
			return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
		}
		slog.Info("lifecycle action completed", "action", msg.action, "workspace", msg.name)
		m.message = fmt.Sprintf("%s completed for %s.", msg.action, msg.name)
		return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
	case provisionWorkspaceMsg:
		delete(m.provisioning, msg.name)
		if msg.err != nil {
			slog.Error("workspace provisioning failed", "workspace", msg.name, "error", msg.err)
			m.showError("Create Workspace", fmt.Sprintf("Create runtime provisioning failed for %s: %v", msg.name, msg.err))
			return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
		}
		slog.Info("workspace provisioned", "workspace", msg.name)
		m.message = fmt.Sprintf("Created workspace %s — container is up and running.", msg.name)
		return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
	case updateActionMsg:
		delete(m.updating, msg.name)
		if msg.err != nil {
			slog.Error("base image update failed", "workspace", msg.name, "error", msg.err)
			m.showError("Update Base Image", fmt.Sprintf("Update failed for %s: %v", msg.name, msg.err))
			return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
		}
		slog.Info("workspace base image updated", "workspace", msg.name)
		m.message = fmt.Sprintf("Updated the base image for %s.", msg.name)
		return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
	case editApplyMsg:
		delete(m.installing, msg.name)
		if msg.err != nil {
			slog.Error("workspace edit failed", "workspace", msg.name, "error", msg.err)
			m.showError("Edit Workspace", fmt.Sprintf("Workspace edit failed for %s: %v", msg.name, msg.err))
			return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
		}
		slog.Info("workspace edit completed", "workspace", msg.name, "summary", msg.summary)
		m.message = fmt.Sprintf("Workspace updated for %s: %s.", msg.name, msg.summary)
		return m, tea.Batch(m.loadWorkspaces, m.loadStatuses)
	case baseImageReadyMsg:
		if msg.err != nil {
			slog.Error("base image creation failed", "error", msg.err)
			m.baseImageErr = msg.err.Error()
			m.message = fmt.Sprintf("Base image creation failed: %v", msg.err)
			return m, nil
		}
		slog.Info("base image ready")
		m.baseImageReady = true
		m.baseImageErr = ""
		m.message = "Base image ready. Press : for commands, / to filter, ? for help."
		if m.compatibilityWarning != "" {
			m.message = m.compatibilityWarning
		}
		return m, nil
	case attachReadyMsg:
		if msg.err != nil {
			slog.Error("session start failed", "kind", msg.noun, "workspace", msg.name, "error", msg.err)
			m.showError(msg.noun, fmt.Sprintf("%s failed for %s: %v", msg.noun, msg.name, msg.err))
			return m, m.loadStatuses
		}
		slog.Info("session started", "kind", msg.noun, "workspace", msg.name)
		m.message = fmt.Sprintf("%s session started for %s.", msg.noun, msg.name)
		return m, msg.cmd
	case workspace.AttachResultMsg:
		switch {
		case msg.StillRunning:
			// Detached (Ctrl-C from OpenCode, Ctrl-Q from Claude Code); the
			// attach client may exit non-zero but the container keeps running,
			// so this is not a failure.
			slog.Debug("detached from workspace, container still running")
			m.message = "Detached. Container still running in the background."
		case msg.Err != nil:
			slog.Error("attach session failed", "error", msg.Err)
			m.showError("Attach Session", fmt.Sprintf("Attach session failed: %v", msg.Err))
		default:
			slog.Debug("attach session closed, container stopped")
			m.message = "Attach session closed; container stopped."
		}
		return m, m.loadStatuses
	case workspace.ShellResultMsg:
		switch {
		case msg.StillRunning && msg.Completed:
			slog.Debug("shell session closed, container still running")
			m.message = "Shell session closed; container still running."
		case msg.Err != nil:
			slog.Error("shell session failed", "error", msg.Err)
			m.showError("Shell Session", fmt.Sprintf("Shell session failed: %v", msg.Err))
		default:
			slog.Debug("shell session closed")
			m.message = "Shell session closed."
		}
		return m, m.loadStatuses
	case tokenUsageMsg:
		state := tokenState{loaded: true}
		if msg.err != nil {
			slog.Warn("failed to read token usage", "workspace", msg.name, "error", msg.err)
			state.err = msg.err.Error()
		} else {
			state.usage = msg.usage
		}
		m.tokens[msg.name] = state
		return m, nil
	case sessionLogMsg:
		if msg.name != m.logWorkspace {
			return m, nil
		}
		m.logLoading = false
		if msg.err != nil {
			m.logError = msg.err.Error()
			return m, nil
		}
		m.logError = ""
		m.logLines = msg.lines
		m.clampLogScroll()
		if m.logFollow {
			m.scrollLogToEnd()
		}
		if m.showLogs && m.logDirty {
			m.logDirty = false
			if selected, ok := m.selectedWorkspace(); ok {
				m.logLoading = true
				return m, m.fetchSessionLog(selected)
			}
		}
		return m, nil
	case sessionLogEventMsg:
		if !m.showLogs || msg.name != m.logWorkspace {
			return m, nil
		}
		cmds := []tea.Cmd{m.nextSessionLogEvent()}
		if m.logLoading {
			m.logDirty = true
		} else {
			if selected, ok := m.selectedWorkspace(); ok {
				m.logLoading = true
				cmds = append(cmds, m.fetchSessionLog(selected))
			}
		}
		return m, tea.Batch(cmds...)
	case sessionLogEventErrorMsg:
		if m.showLogs && msg.name == m.logWorkspace && msg.err != nil {
			m.logError = msg.err.Error()
		}
		return m, nil
	case updateAvailableMsg:
		slog.Info("update available", "current", appVersion, "latest", msg.latest)
		m.updateLatest = msg.latest
		return m, nil
	}

	return m, nil
}

func (m model) updateKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Until the managed base image exists, the dashboard is frozen behind a
	// blocking overlay: only quitting is allowed so nothing can act on a base
	// image that is still being built (or failed to build).
	if !m.baseImageReady {
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		}
		return m, nil
	}

	if m.errorMessage != "" {
		switch msg.String() {
		case "ctrl+c", "q":
			return m, tea.Quit
		case "esc", "enter":
			m.clearError()
		}
		return m, nil
	}

	if m.confirmDelete {
		return m.updateDeleteConfirmation(msg)
	}
	if m.busTarget != nil {
		return m.updateAgentGroup(msg)
	}
	if m.createMode {
		return m.updateCreate(msg)
	}
	if m.attachPickMode {
		return m.updateAttachPick(msg)
	}
	if m.templateCreateMode {
		return m.updateTemplateCreate(msg)
	}
	if m.commandMode {
		return m.updateCommand(msg)
	}
	if m.filterMode {
		return m.updateFilter(msg)
	}
	if m.templateFilterMode {
		return m.updateTemplateFilter(msg)
	}
	if m.editFormMode {
		return m.updateEditForm(msg)
	}
	if m.editImporting {
		return m.updateEditImport(msg)
	}
	if m.editPrompting {
		return m.updateEditPrompt(msg)
	}
	if m.editFilterMode {
		return m.updateEditFilter(msg)
	}
	if m.editMode {
		return m.updateEdit(msg)
	}
	if m.showDescribe {
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "esc", "q":
			m.showDescribe = false
			m.message = ""
		}
		return m, nil
	}
	if m.showLogs {
		return m.updateLogs(msg)
	}
	if m.showHelp {
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		default:
			m.showHelp = false
		}
		return m, nil
	}
	if m.templatesMode {
		return m.updateTemplates(msg)
	}

	switch msg.String() {
	case "ctrl+c", "q":
		return m, tea.Quit
	case ":":
		m.commandMode = true
		m.command = ""
	case "b":
		if m.cfg.AgentBus.Enabled {
			if ws, ok := m.selectedWorkspace(); ok {
				if m.isRunning(ws.Manifest.Name) {
					m.showError("Agent Bus", "Stop the workspace with t before changing its group.")
					return m, nil
				}
				m.busTarget = &ws
				m.busGroup = ws.Manifest.AgentBus.Group
			}
		}
	case "/":
		m.filterMode = true
	case "?":
		m.showHelp = true
	case "ctrl+d":
		m.requestDelete()
	case " ", "space":
		m.toggleWorkspaceSelection()
	case "esc":
		if m.filter != "" {
			m.filter = ""
			m.clampSelection()
			m.message = "Filter cleared."
		}
	case "up", "k":
		m.moveWorkspace(-1)
	case "down", "j":
		m.moveWorkspace(1)
	case "g", "home":
		m.workspacePos = 0
	case "G", "end":
		m.workspacePos = max(0, len(m.visibleWorkspaces())-1)
	case "ctrl+f", "pgdown":
		m.moveWorkspace(10)
	case "ctrl+b", "pgup":
		m.moveWorkspace(-10)
	case "enter":
		return m.attachSelected()
	default:
		return m.executeShortcut(msg.String())
	}

	return m, nil
}

func (m model) updateAgentGroup(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.busTarget = nil
	case "backspace", "ctrl+h":
		r := []rune(m.busGroup)
		if len(r) > 0 {
			m.busGroup = string(r[:len(r)-1])
		}
	case "ctrl+u":
		m.busGroup = ""
	case "enter":
		ws, group := *m.busTarget, m.busGroup
		m.busTarget = nil
		if m.lifecycleErr != "" {
			m.showError("Agent Bus", m.lifecycleErr)
			return m, nil
		}
		return m, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return lifecycleActionMsg{action: "Agent Bus", name: ws.Manifest.Name, err: m.lifecycle.SetAgentGroup(ctx, ws, group)}
		}
	default:
		m.busGroup += string(msg.Runes)
	}
	return m, nil
}

func (m model) updateDeleteConfirmation(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "tab", "shift+tab", "left", "right", "h", "l":
		m.dialogFocus = (m.dialogFocus + 1) % 2
	case "enter":
		m.confirmDelete = false
		if m.dialogFocus == 0 {
			if m.templatesMode {
				return m.deleteSelectedTemplate()
			}
			return m.deleteSelected()
		}
		m.message = "Delete cancelled."
	case "esc":
		m.confirmDelete = false
		m.message = "Delete cancelled."
	}

	return m, nil
}

func (m model) updateCommand(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.commandMode = false
		m.command = ""
		m.message = "Command cancelled."
	case "enter":
		return m.executeCommand()
	case "tab":
		m.autocompleteCommand()
	case "backspace", "ctrl+h":
		if len(m.command) > 0 {
			m.command = m.command[:len(m.command)-1]
		}
		if m.command == "" {
			m.commandMode = false
		}
	default:
		if len(msg.Runes) > 0 {
			m.command += string(msg.Runes)
		}
	}

	return m, nil
}

func (m model) updateFilter(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.filterMode = false
		m.filter = ""
		m.clampSelection()
	case "enter":
		m.filterMode = false
		m.clampSelection()
	case "backspace", "ctrl+h":
		if len(m.filter) > 0 {
			m.filter = m.filter[:len(m.filter)-1]
		}
		m.clampSelection()
	default:
		if len(msg.Runes) > 0 {
			m.filter += string(msg.Runes)
			m.clampSelection()
		}
	}

	return m, nil
}

// Focusable elements of the New Workspace dialog, in tab order. The template
// element is skipped when no templates exist (see createFocusOrder).
const (
	createFocusName = iota
	createFocusRuntime
	createFocusTemplate
	createFocusOK
	createFocusCancel
)

// createFocusOrder is the cycle of focusable elements for the current dialog
// state: the template selector is included only when templates are available.
func (m model) createFocusOrder() []int {
	if len(m.createTemplates) > 0 {
		return []int{createFocusName, createFocusRuntime, createFocusTemplate, createFocusOK, createFocusCancel}
	}
	return []int{createFocusName, createFocusRuntime, createFocusOK, createFocusCancel}
}

// moveCreateFocus advances the dialog focus by delta (+1 next, -1 previous),
// wrapping around and skipping elements not in the current order.
func (m *model) moveCreateFocus(delta int) {
	order := m.createFocusOrder()
	cur := 0
	for i, f := range order {
		if f == m.createFocus {
			cur = i
			break
		}
	}
	next := (cur + delta + len(order)) % len(order)
	m.createFocus = order[next]
}

// cycleCreateTemplate moves the inline template selection by delta, clamped to
// [0, len(createTemplates)] where 0 is "None".
func (m *model) cycleCreateTemplate(delta int) {
	pos := m.createTemplatePos + delta
	if pos < 0 {
		pos = 0
	}
	if pos > len(m.createTemplates) {
		pos = len(m.createTemplates)
	}
	m.createTemplatePos = pos
}

func (m *model) cycleCreateDefaultRuntime() {
	runtimes := agent.All()
	for i, runtime := range runtimes {
		if runtime.Name() == m.createDefaultRuntime {
			m.createDefaultRuntime = runtimes[(i+1)%len(runtimes)].Name()
			return
		}
	}
	m.createDefaultRuntime = agent.OpenCode
}

func (m model) updateCreate(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		m.cancelCreate()
		return m, nil
	case "tab", "down":
		m.moveCreateFocus(1)
		return m, nil
	case "shift+tab", "up":
		m.moveCreateFocus(-1)
		return m, nil
	case "left":
		switch m.createFocus {
		case createFocusRuntime:
			m.cycleCreateDefaultRuntime()
		case createFocusTemplate:
			m.cycleCreateTemplate(-1)
		}
		return m, nil
	case "right":
		switch m.createFocus {
		case createFocusRuntime:
			m.cycleCreateDefaultRuntime()
		case createFocusTemplate:
			m.cycleCreateTemplate(1)
		}
		return m, nil
	case "enter":
		if m.createFocus == createFocusCancel {
			m.cancelCreate()
			return m, nil
		}
		// Create is disabled while the name is invalid; ignore Enter otherwise.
		if _, ok := m.validateCreateName(); !ok {
			return m, nil
		}
		name := strings.TrimSpace(m.createName)
		tmpl := m.selectedCreateTemplate()
		return m.createWorkspace(name, tmpl, m.createDefaultRuntime)
	case "backspace", "ctrl+h":
		if m.createFocus == createFocusName && len(m.createName) > 0 {
			m.createName = m.createName[:len(m.createName)-1]
		}
		return m, nil
	default:
		// Typing edits the name only while the name field has focus.
		if m.createFocus == createFocusName && len(msg.Runes) > 0 {
			m.createName += string(msg.Runes)
		}
	}

	return m, nil
}

// selectedCreateTemplate returns the template chosen in the dialog, or nil for
// the "None" option.
func (m model) selectedCreateTemplate() *workspace.Template {
	if m.createTemplatePos <= 0 || m.createTemplatePos > len(m.createTemplates) {
		return nil
	}
	tmpl := m.createTemplates[m.createTemplatePos-1]
	return &tmpl
}

// cancelCreate closes the New Workspace dialog and resets its state.
func (m *model) cancelCreate() {
	m.createMode = false
	m.createName = ""
	m.createTemplates = nil
	m.createTemplatePos = 0
	m.createDefaultRuntime = agent.OpenCode
	m.createFocus = createFocusName
	m.message = "Create cancelled."
}

// executeCommand handles the ":" prompt. k9s-style, it only switches the visible
// kind (workspaces/templates); it is not a general command line. "q"/"quit" are
// kept because they are muscle memory in k9s.
func (m model) executeCommand() (tea.Model, tea.Cmd) {
	command := strings.TrimSpace(m.command)
	m.commandMode = false
	m.command = ""

	switch strings.ToLower(command) {
	case "":
		return m, nil
	case "q", "quit":
		return m, tea.Quit
	}

	switch resolveKind(command) {
	case "workspaces":
		return m.showWorkspaces()
	case "templates":
		return m.showTemplates()
	default:
		m.message = fmt.Sprintf("No such view %q. Available: workspaces, templates.", command)
		return m, nil
	}
}

// validateCreateName checks the in-progress workspace name entered in the
// create dialog. It returns a short human reason and whether the name is
// acceptable; an empty reason with ok=false means simply "too short / empty"
// (no error to show yet, just a disabled OK button). A name is valid when it
// has at least one character, contains only letters (accents included), digits,
// '-' or '_', and is not already used by another workspace.
func (m model) validateCreateName() (string, bool) {
	name := strings.TrimSpace(m.createName)
	if name == "" {
		return "", false
	}

	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			continue
		}
		return "Use only letters, digits, '-' or '_'.", false
	}

	for _, ws := range m.workspaces {
		if strings.EqualFold(ws.Manifest.Name, name) {
			return "That name is already taken.", false
		}
	}

	return "", true
}

func (m model) createWorkspace(name string, tmpl *workspace.Template, defaultRuntime string) (tea.Model, tea.Cmd) {
	if name == "" {
		m.showError("Create Workspace", "Workspace name is required.")
		return m, nil
	}

	result, err := m.registry.CreateWithOptions(name, workspace.CreateOptions{DefaultRuntime: defaultRuntime})
	if err != nil {
		slog.Error("failed to create workspace", "name", name, "error", err)
		m.showError("Create Workspace", fmt.Sprintf("Create failed: %v", err))
		return m, nil
	}

	// Applying a template seeds the new workspace's manifest with its modules so
	// reconcile (run during provisioning's EnsureStarted) installs them on first
	// start — no per-module install call is needed here.
	if tmpl != nil && len(tmpl.Modules) > 0 {
		manifest := result.Manifest
		manifest.Modules = cloneModuleInstances(tmpl.Modules)
		manifest.UpdatedAt = time.Now().UTC()
		if err := workspace.SaveManifest(filepath.Join(result.Path, workspace.ManifestFile), manifest); err != nil {
			slog.Error("failed to apply template to workspace", "name", name, "template", tmpl.Name, "error", err)
			m.showError("Create Workspace", fmt.Sprintf("Created workspace %s but applying template %q failed: %v", result.Manifest.Name, tmpl.Name, err))
			return m, m.loadWorkspaces
		}
		result.Manifest = manifest
	}

	m.createMode = false
	m.createName = ""
	m.createTemplates = nil
	m.createTemplatePos = 0
	m.createDefaultRuntime = agent.OpenCode
	m.createFocus = createFocusName
	if tmpl != nil && len(tmpl.Modules) > 0 {
		m.message = fmt.Sprintf("Created workspace %s from template %q. Building image, starting container, installing modules...", result.Manifest.Name, tmpl.Name)
	} else {
		m.message = fmt.Sprintf("Created workspace %s. Building image and starting container...", result.Manifest.Name)
	}
	m.provisioning[result.Manifest.Name] = true
	created := workspace.Summary{Manifest: result.Manifest, Path: result.Path}
	return m, tea.Batch(m.loadWorkspaces, m.provisionWorkspace(created))
}

// cloneModuleInstances returns a deep-enough copy of a template's modules so the
// new workspace manifest does not share the template's value maps in memory.
func cloneModuleInstances(src []workspace.ModuleInstance) []workspace.ModuleInstance {
	out := make([]workspace.ModuleInstance, len(src))
	for i, inst := range src {
		out[i] = inst
		if inst.Values != nil {
			values := make(map[string]any, len(inst.Values))
			for k, v := range inst.Values {
				values[k] = v
			}
			out[i].Values = values
		}
	}
	return out
}

func (m model) provisionWorkspace(summary workspace.Summary) tea.Cmd {
	return func() tea.Msg {
		if m.lifecycleErr != "" {
			return provisionWorkspaceMsg{name: summary.Manifest.Name, err: errors.New(m.lifecycleErr)}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		// Provision the image/container and start it so a freshly created
		// workspace is ready to attach to immediately.
		err := m.lifecycle.EnsureStarted(ctx, summary)
		return provisionWorkspaceMsg{name: summary.Manifest.Name, err: err}
	}
}

func (m model) stopSelected() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Stop requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Stop Workspace", "Stop failed: "+m.lifecycleErr)
		return m, nil
	}

	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		if m.recreating[target.Manifest.Name] {
			continue
		}
		workspace := target
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			return lifecycleActionMsg{action: "Stop", name: workspace.Manifest.Name, err: m.lifecycle.Stop(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Wait until container recreation finishes."
		return m, nil
	}
	m.message = "Stopping " + m.actionTargetLabel(targets) + "..."
	return m, tea.Batch(cmds...)
}

func (m model) deleteSelected() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Delete requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Delete Workspace", "Delete failed: "+m.lifecycleErr)
		return m, nil
	}

	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		if m.recreating[target.Manifest.Name] {
			continue
		}
		workspace := target
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			return lifecycleActionMsg{action: "Delete", name: workspace.Manifest.Name, err: m.lifecycle.Delete(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Wait until container recreation finishes."
		return m, nil
	}
	m.message = "Deleting " + m.actionTargetLabel(targets) + "..."
	return m, tea.Batch(cmds...)
}

func (m model) attachSelected() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Attach requires a selected workspace."
		return m, nil
	}
	return m.attachRuntimeSelected(selected.Manifest.EffectiveDefaultRuntime())
}

// openAttachPicker opens the Ctrl+A runtime chooser for the selected workspace,
// listing its enabled runtimes with the default preselected.
func (m model) openAttachPicker() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Attach requires a selected workspace."
		return m, nil
	}
	choices := selected.Manifest.EnabledRuntimeNames()
	if len(choices) == 0 {
		m.message = selected.Manifest.Name + " has no enabled agent runtime."
		return m, nil
	}
	def := selected.Manifest.EffectiveDefaultRuntime()
	cursor := 0
	for i, name := range choices {
		if name == def {
			cursor = i
			break
		}
	}
	m.attachPickMode = true
	m.attachPickChoices = choices
	m.attachPickCursor = cursor
	m.message = "Pick the runtime to attach with. Enter to attach, Esc to cancel."
	return m, nil
}

func (m model) updateAttachPick(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q":
		m.attachPickMode = false
		m.message = ""
	case "up", "k":
		if m.attachPickCursor > 0 {
			m.attachPickCursor--
		}
	case "down", "j":
		if m.attachPickCursor < len(m.attachPickChoices)-1 {
			m.attachPickCursor++
		}
	case "enter":
		if m.attachPickCursor >= len(m.attachPickChoices) {
			m.attachPickMode = false
			return m, nil
		}
		runtimeName := m.attachPickChoices[m.attachPickCursor]
		m.attachPickMode = false
		return m.attachRuntimeSelected(runtimeName)
	}
	return m, nil
}

// runtimeDisplayName resolves a runtime name to its display label, falling back
// to the raw name for unknown runtimes.
func runtimeDisplayName(name string) string {
	provider, err := agent.NewRegistry().Get(name)
	if err != nil {
		return name
	}
	return provider.DisplayName()
}

func (m model) renderAttachPicker() string {
	selected, _ := m.selectedWorkspace()
	def := selected.Manifest.EffectiveDefaultRuntime()

	rows := make([]string, 0, len(m.attachPickChoices))
	for i, name := range m.attachPickChoices {
		suffix := ""
		if name == def {
			suffix = mutedStyle.Render("  (default)")
		}
		label := "  " + runtimeDisplayName(name) + suffix
		if i == m.attachPickCursor {
			label = cursorStyle.Render("› "+runtimeDisplayName(name)) + suffix
		}
		rows = append(rows, label)
	}

	content := lipgloss.JoinVertical(
		lipgloss.Left,
		dialogText.Render("Attach "+selected.Manifest.Name+" with:"),
		"",
		lipgloss.JoinVertical(lipgloss.Left, rows...),
		"",
		mutedStyle.Render("↑/↓ move · Enter attach · Esc cancel"),
	)
	return k9sDialog("Attach", content, colBorder)
}

func (m model) attachRuntimeSelected(runtimeName string) (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Attach requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Attach Workspace", "Attach failed: "+m.lifecycleErr)
		return m, nil
	}
	if m.installing[selected.Manifest.Name] {
		m.message = fmt.Sprintf("Installing modules in %s. Wait until it finishes before attaching.", selected.Manifest.Name)
		return m, nil
	}

	m.message = "Preparing " + selected.Manifest.Name + "..."
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		cmd, err := m.lifecycle.AttachRuntime(ctx, selected, runtimeName)
		return attachReadyMsg{noun: "Attach", name: selected.Manifest.Name, cmd: cmd, err: err}
	}
}

func (m model) shellSelected() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Shell requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Shell Workspace", "Shell failed: "+m.lifecycleErr)
		return m, nil
	}
	if m.installing[selected.Manifest.Name] {
		m.message = fmt.Sprintf("Installing modules in %s. Wait until it finishes before opening a shell.", selected.Manifest.Name)
		return m, nil
	}

	m.message = "Opening shell in " + selected.Manifest.Name + "..."
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		cmd, err := m.lifecycle.Shell(ctx, selected)
		return attachReadyMsg{noun: "Shell", name: selected.Manifest.Name, cmd: cmd, err: err}
	}
}

// toggleStartStop starts a stopped workspace or stops a running one, based on
// the current container status.
func (m model) toggleStartStop() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Start/Stop requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Start/Stop Workspace", "Start/Stop failed: "+m.lifecycleErr)
		return m, nil
	}
	for _, target := range targets {
		if m.statuses[target.Manifest.Name].Container != runtime.StatusRunning {
			var err error
			m, err = m.reloadLifecycleConfig()
			if err != nil {
				m.showError("Start/Stop Workspace", "Start failed: "+err.Error())
				return m, nil
			}
			break
		}
	}
	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		if m.recreating[target.Manifest.Name] {
			continue
		}
		workspace := target
		if m.statuses[workspace.Manifest.Name].Container == runtime.StatusRunning {
			cmds = append(cmds, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				return lifecycleActionMsg{action: "Stop", name: workspace.Manifest.Name, err: m.lifecycle.Stop(ctx, workspace)}
			})
			continue
		}
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			return lifecycleActionMsg{action: "Start", name: workspace.Manifest.Name, err: m.lifecycle.EnsureStarted(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Wait until container recreation finishes."
		return m, nil
	}
	m.message = "Applying start/stop to " + m.actionTargetLabel(targets) + "..."
	return m, tea.Batch(cmds...)
}

func (m model) startSelected() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Start requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Start Workspace", "Start failed: "+m.lifecycleErr)
		return m, nil
	}
	var err error
	m, err = m.reloadLifecycleConfig()
	if err != nil {
		m.showError("Start Workspace", "Start failed: "+err.Error())
		return m, nil
	}

	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		if m.recreating[target.Manifest.Name] {
			continue
		}
		workspace := target
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			return lifecycleActionMsg{action: "Start", name: workspace.Manifest.Name, err: m.lifecycle.EnsureStarted(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Wait until container recreation finishes."
		return m, nil
	}
	m.message = "Starting " + m.actionTargetLabel(targets) + "..."
	return m, tea.Batch(cmds...)
}

// updateSelected refreshes the selected workspace base image. It is gated on
// agent activity because replacing the container would interrupt active work.
func (m model) updateSelected() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Update requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Update Base Image", "Update failed: "+m.lifecycleErr)
		return m, nil
	}

	if m.updating == nil {
		m.updating = map[string]bool{}
	}
	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		name := target.Manifest.Name
		if m.recreating[name] || m.statuses[name].Activity == workspace.ActivityWorking || m.statuses[name].Activity == workspace.ActivityWaiting {
			continue
		}
		m.updating[name] = true
		workspace := target
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			return updateActionMsg{name: workspace.Manifest.Name, err: m.lifecycle.UpdateWorkspaceImage(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Cannot update " + m.actionTargetLabel(targets) + " while tasks are running or containers are being recreated."
		return m, nil
	}
	m.message = "Updating the base image for " + m.actionTargetLabel(targets) + " (this replaces the container)..."
	return m, tea.Batch(cmds...)
}

// recreateSelected removes the selected workspace's container and starts a fresh
// one, keeping the workspace. Like an update it is gated on agent activity
// because removing the container interrupts active work.
func (m model) recreateSelected() (tea.Model, tea.Cmd) {
	targets := m.actionTargetWorkspaces()
	if len(targets) == 0 {
		m.message = "Recreate requires a selected workspace."
		return m, nil
	}
	if m.lifecycleErr != "" {
		m.showError("Recreate Container", "Recreate failed: "+m.lifecycleErr)
		return m, nil
	}
	var err error
	m, err = m.reloadLifecycleConfig()
	if err != nil {
		m.showError("Recreate Container", "Recreate failed: "+err.Error())
		return m, nil
	}

	if m.recreating == nil {
		m.recreating = map[string]bool{}
	}
	cmds := make([]tea.Cmd, 0, len(targets))
	for _, target := range targets {
		name := target.Manifest.Name
		if m.updating[name] || m.recreating[name] || m.statuses[name].Activity == workspace.ActivityWorking || m.statuses[name].Activity == workspace.ActivityWaiting {
			continue
		}
		m.recreating[name] = true
		workspace := target
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			return lifecycleActionMsg{action: "Recreate", name: workspace.Manifest.Name, err: m.lifecycle.RecreateContainer(ctx, workspace)}
		})
	}
	if len(cmds) == 0 {
		m.message = "Cannot recreate " + m.actionTargetLabel(targets) + " while tasks are running or containers are being replaced."
		return m, nil
	}
	m.message = "Recreating the container for " + m.actionTargetLabel(targets) + " (the workspaces are kept)..."
	return m, tea.Batch(cmds...)
}

func (m model) executeCommandName(command string) (tea.Model, tea.Cmd) {
	switch command {
	case "":
		m.message = "No command entered. Press ? for help."
	case "q", "quit":
		return m, tea.Quit
	case "help", "?":
		m.showHelp = true
	case "delete":
		m.requestDelete()
	case "describe":
		return m.describeSelected()
	case "logs":
		return m.showSessionLog()
	case "shell":
		return m.shellSelected()
	case "toggle":
		return m.toggleStartStop()
	case "start":
		return m.startSelected()
	case "stop":
		return m.stopSelected()
	case "attach":
		return m.attachSelected()
	case "attach-pick":
		return m.openAttachPicker()
	case "improve":
		if m.lifecycleErr != "" {
			m.showError("Self improvement", m.lifecycleErr)
			return m, nil
		}
		m.message = "Preparing incremental harness analysis..."
		return m, func() tea.Msg {
			summary, err := m.registry.EnsureImprovement()
			if err != nil {
				return attachReadyMsg{noun: "Self improvement", err: err}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			cmd, err := m.lifecycle.AttachRuntime(ctx, summary, agent.OpenCode)
			return attachReadyMsg{noun: "Self improvement", name: summary.Manifest.Name, cmd: cmd, err: err}
		}
	case "create":
		m.createMode = true
		m.createName = ""
		m.createFocus = createFocusName
		m.createTemplatePos = 0
		m.createDefaultRuntime = agent.OpenCode
		// Load templates so the dialog can offer them as an optional selector under
		// the name. A load failure is non-fatal: the dialog just omits the selector.
		if templates, err := m.templateRegistry.List(); err == nil {
			m.createTemplates = templates
		} else {
			m.createTemplates = nil
			slog.Warn("failed to load templates for create dialog", "error", err)
		}
		m.message = "Enter a workspace name. Tab to pick a template. Enter to create, Esc to cancel."
	case "edit":
		return m.editSelected()
	case "update":
		return m.updateSelected()
	case "recreate":
		return m.recreateSelected()
	default:
		m.message = fmt.Sprintf("Unknown command %q. Press ? for help.", command)
	}

	return m, nil
}

func (m model) executeShortcut(key string) (tea.Model, tea.Cmd) {
	for _, a := range actions {
		if a.Key != "" && key == a.Key {
			return m.executeCommandName(a.Cmd)
		}
	}

	return m, nil
}

func (m *model) autocompleteCommand() {
	matches := m.commandSuggestions()
	if len(matches) == 1 {
		m.command = matches[0]
	}
}

func (m model) View() string {
	width := max(40, m.width)
	height := max(12, m.height)

	header := m.renderHeader(width)
	if m.showLogs {
		header = ""
	}
	headerHeight := lipgloss.Height(header)

	crumbs := m.renderCrumbs()
	prompt := m.renderPrompt(width)
	if m.showLogs {
		crumbs = ""
	}

	// k9s-style: the ":" command prompt is a small box wedged between the top bar
	// and the main view, shrinking the body by its height while it is open.
	commandBox := ""
	commandHeight := 0
	if m.commandMode {
		commandBox = m.renderCommandBox(width)
		commandHeight = lipgloss.Height(commandBox)
	}

	bodyHeight := height - headerHeight - lipgloss.Height(crumbs) - lipgloss.Height(prompt) - commandHeight - 1
	bodyHeight = max(3, bodyHeight)

	var body string
	switch {
	case m.editMode:
		body = m.renderEditPage(width, bodyHeight)
	case m.templatesMode:
		body = m.renderTemplatesPage(width, bodyHeight)
	case m.showDescribe:
		body = m.renderDescribePage(width, bodyHeight)
	case m.showLogs:
		body = m.renderLogPage(width, bodyHeight)
	default:
		body = m.renderTable(width, bodyHeight)
	}

	var view string
	if m.showLogs {
		view = lipgloss.JoinVertical(lipgloss.Left, body, prompt)
	} else if m.commandMode {
		view = lipgloss.JoinVertical(lipgloss.Left, header, commandBox, body, crumbs, prompt)
	} else {
		view = lipgloss.JoinVertical(lipgloss.Left, header, body, crumbs, prompt)
	}

	if m.editPrompting {
		view = overlayCentered(view, m.renderEditPrompt(), width, height)
	}
	if m.editImporting {
		view = overlayCentered(view, m.renderEditImport(), width, height)
	}
	if m.editFormMode {
		view = overlayCentered(view, m.renderEditForm(), width, height)
	}
	if m.createMode {
		view = overlayCentered(view, m.renderCreatePrompt(), width, height)
	}
	if m.attachPickMode {
		view = overlayCentered(view, m.renderAttachPicker(), width, height)
	}
	if m.templateCreateMode {
		view = overlayCentered(view, m.renderTemplateCreatePrompt(), width, height)
	}
	if m.confirmDelete {
		view = overlayCentered(view, m.renderDeleteConfirmation(), width, height)
	}
	if m.showHelp {
		view = overlayCentered(view, m.renderHelp(), width, height)
	}
	if m.errorMessage != "" {
		view = overlayCentered(view, m.renderErrorDialog(), width, height)
	}

	// The base-image gate sits on top of everything: while it is up the rest of
	// the UI is frozen, so it must always win the overlay stack.
	if !m.baseImageReady {
		view = overlayCentered(view, m.renderBaseImageBuilding(), width, height)
	}

	return view
}

// renderBaseImageBuilding is the blocking dialog shown until the managed base
// image is built. It freezes the dashboard so no workspace can be created
// before its base image exists, and surfaces the build error if one occurred.
func (m model) renderBaseImageBuilding() string {
	if m.baseImageErr != "" {
		content := lipgloss.JoinVertical(
			lipgloss.Center,
			errorStyle.Render("Base image creation failed."),
			"",
			dialogText.Render(m.baseImageErr),
			"",
			dialogText.Render("Press ")+dialogLabel.Render("q")+dialogText.Render(" to quit."),
		)
		return k9sDialog("Base Image", content, colError)
	}

	content := lipgloss.JoinVertical(
		lipgloss.Center,
		dialogLabel.Render("Creating the base image…"),
		"",
		snakeBar(m.baseSpinnerFrame, 30, 5),
		"",
		dialogText.Render("Setting up the shared workspace image."),
		dialogText.Render("This can take a minute on first run."),
		"",
		mutedStyle.Render("Please wait — the dashboard is locked until this finishes."),
	)
	return k9sDialog("Base Image", content, colBorder)
}

// snakeBar renders a fixed-width "knight rider" track with a lit segment that
// bounces back and forth, animated by frame. It signals real, ongoing work
// (each frame advances on a base-image build tick) rather than a static spinner.
func snakeBar(frame, width, snake int) string {
	if snake > width {
		snake = width
	}
	travel := width - snake
	if travel <= 0 {
		return titleStyle.Render(strings.Repeat("█", width))
	}

	// A full cycle slides right (travel steps) then back left (travel steps).
	pos := frame % (2 * travel)
	if pos > travel {
		pos = 2*travel - pos
	}

	left := mutedStyle.Render(strings.Repeat("░", pos))
	lit := titleStyle.Render(strings.Repeat("█", snake))
	right := mutedStyle.Render(strings.Repeat("░", travel-pos))
	return left + lit + right
}

func (m model) renderHeader(width int) string {
	info := m.renderInfo()
	menu := m.renderMenu()
	left := lipgloss.JoinHorizontal(lipgloss.Top, info, "    ", menu)

	logo := logoStyle.Render(strings.Join(logoLines, "\n"))
	gap := width - lipgloss.Width(left) - lipgloss.Width(logo)
	if width >= 100 && gap >= 2 {
		spacer := strings.Repeat(" ", gap)
		return lipgloss.JoinHorizontal(lipgloss.Top, left, spacer, logo)
	}

	return left
}

func (m model) renderInfo() string {
	rows := [][2]string{
		{"Context", "opencode-manager"},
		{"Runtime", m.runtimeStatus()},
		{"Root", m.cfg.WorkspaceRoot},
		{"Workspaces", fmt.Sprintf("%d", len(m.workspaces))},
		{"Attention", m.attentionSummary()},
		{"Rev", appVersion},
	}

	keyWidth := 0
	for _, row := range rows {
		if len(row[0]) > keyWidth {
			keyWidth = len(row[0])
		}
	}

	lines := make([]string, len(rows))
	for i, row := range rows {
		key := infoKeyStyle.Render(fit(row[0]+":", keyWidth+1))
		if row[0] == "Rev" && m.updateLatest != "" {
			notice := updateStyle.Render(fmt.Sprintf("  ⬆ update available: %s", m.updateLatest))
			lines[i] = key + " " + infoValStyle.Render(row[1]) + notice
			continue
		}
		valStyle := infoValStyle
		if row[0] == "Attention" {
			valStyle = lipgloss.NewStyle().Foreground(m.attentionColor())
		}
		lines[i] = key + " " + valStyle.Render(row[1])
	}

	return strings.Join(lines, "\n")
}

// attentionSummary describes running workspaces that need the user: those
// blocked on a permission prompt (waiting), plus those that have finished their
// turn and gone idle (sleeping).
func (m model) attentionSummary() string {
	waiting, sleeping := m.attentionCounts()
	if waiting == 0 && sleeping == 0 {
		return "all clear"
	}

	parts := make([]string, 0, 2)
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", waiting))
	}
	if sleeping > 0 {
		parts = append(parts, fmt.Sprintf("%d sleeping", sleeping))
	}
	return strings.Join(parts, ", ")
}

func (m model) attentionColor() lipgloss.Color {
	waiting, sleeping := m.attentionCounts()
	switch {
	case waiting > 0:
		return colStopped
	case sleeping > 0:
		return colMuted
	default:
		return colMuted
	}
}

func (m model) renderMenu() string {
	type entry struct{ key, desc string }
	entries := []entry{
		{":", "Switch view"},
		{"/", "Filter"},
		{"?", "Help"},
		{"↵", "Attach"},
		{"^a", "Attach with…"},
		{"i", "Self improvement"},
		{"s", "Shell"},
		{"t", "Start/Stop"},
		{"d", "Describe"},
		{"l", "Logs"},
		{"e", "Edit"},
		{"u", "Update base image"},
		{"r", "Recreate container"},
		{"Space", "select / unselect workspace"},
		{"c", "Create"},
		{"^d", "Delete"},
		{"q", "Quit"},
	}
	if m.templatesMode {
		// The templates page supports a smaller action set; surface it instead of
		// the workspace actions that do not apply here.
		entries = []entry{
			{":", "Switch view"},
			{"/", "Filter"},
			{"?", "Help"},
			{"↵", "Edit"},
			{"e", "Edit"},
			{"c", "Create"},
			{"^d", "Delete"},
			{"q", "Quit"},
		}
	}

	lines := make([]string, len(entries))
	for i, e := range entries {
		lines[i] = menuKeyStyle.Render(fmt.Sprintf("<%s>", e.key)) + " " + menuTextStyle.Render(e.desc)
	}

	// Keep each column at most maxMenuRows tall; a third column appears when the
	// entries no longer fit two.
	const maxMenuRows = 6
	cols := (len(lines) + maxMenuRows - 1) / maxMenuRows
	perCol := (len(lines) + cols - 1) / cols
	menu := ""
	for start := 0; start < len(lines); start += perCol {
		end := min(start+perCol, len(lines))
		column := lipgloss.JoinVertical(lipgloss.Left, lines[start:end]...)
		if menu == "" {
			menu = column
			continue
		}
		menu = lipgloss.JoinHorizontal(lipgloss.Top, menu, "   ", column)
	}
	return menu
}

func (m model) renderTable(width, height int) string {
	inner := width - 2
	contentWidth := inner - 2
	visible := m.visibleWorkspaces()

	widths := columnWidths(contentWidth)
	headers := []string{"NAME", "STATUS", "ACTIVITY", "RUNTIME", "BASE VER", "TOKENS I/O/C", "CONTAINER", "AGE"}
	if m.cfg.AgentBus.Enabled {
		headers[6] = "AGENT BUS"
	}
	headerCells := make([]string, len(headers))
	for i, h := range headers {
		headerCells[i] = headerStyle.Render(fit(h, widths[i]))
	}
	headerRow := " " + strings.Join(headerCells, "  ") + " "

	bodyRows := make([]string, 0, height-1)
	bodyRows = append(bodyRows, headerRow)

	rowCapacity := height - 1
	switch {
	case m.loadError != "":
		bodyRows = append(bodyRows, " "+errorStyle.Render(fit(m.loadError, contentWidth)))
	case len(visible) == 0:
		empty := "No workspaces match the filter."
		if m.filter == "" {
			empty = "No workspaces yet. Press c to create one."
		}
		bodyRows = append(bodyRows, " "+mutedStyle.Render(fit(empty, contentWidth)))
	default:
		for i, ws := range visible {
			if len(bodyRows) >= rowCapacity {
				break
			}
			bodyRows = append(bodyRows, m.renderRow(ws, widths, contentWidth, i == m.workspacePos))
			_ = i
		}
	}

	for len(bodyRows) < height-1 {
		bodyRows = append(bodyRows, " "+strings.Repeat(" ", contentWidth)+" ")
	}

	return m.boxWithTitle(m.tableTitle(len(visible)), bodyRows, width)
}

func (m model) renderRow(ws workspace.Summary, widths []int, contentWidth int, selected bool) string {
	name := ws.Manifest.Name
	marked := m.selectedWorkspaces[name]
	statusText, statusColor := m.workspaceStatus(ws)
	activityText, activityColor := m.workspaceActivity(ws)
	rt := ws.Manifest.Runtime
	baseVersion := workspaceBaseVersion(ws.Manifest.Image.BaseImage)
	tokens := m.workspaceTokens(ws)
	container := ws.Manifest.ContainerName
	if m.cfg.AgentBus.Enabled {
		container = "-"
		if ws.Manifest.AgentBus.Enabled {
			bus := m.statuses[name].Bus
			container = bus.Summary
			if container == "" {
				container = "@" + ws.Manifest.AgentBus.Group
			}
			if bus.Unread > 0 {
				container = fmt.Sprintf("[%d] %s", bus.Unread, container)
			}
		}
	}
	age := m.workspaceAge(ws)

	if selected || marked {
		cells := []string{
			fit(name, widths[0]),
			fit(statusText, widths[1]),
			fit(activityText, widths[2]),
			fit(rt, widths[3]),
			fit(baseVersion, widths[4]),
			fit(tokens, widths[5]),
			fit(container, widths[6]),
			fit(age, widths[7]),
		}
		style := cursorStyle
		if marked {
			style = selectionStyle.Underline(selected)
		}
		return style.Render(" " + strings.Join(cells, "  ") + " ")
	}

	cells := []string{
		bodyStyle.Render(fit(name, widths[0])),
		lipgloss.NewStyle().Foreground(statusColor).Render(fit(statusText, widths[1])),
		lipgloss.NewStyle().Foreground(activityColor).Render(fit(activityText, widths[2])),
		mutedStyle.Render(fit(rt, widths[3])),
		mutedStyle.Render(fit(baseVersion, widths[4])),
		mutedStyle.Render(fit(tokens, widths[5])),
		mutedStyle.Render(fit(container, widths[6])),
		mutedStyle.Render(fit(age, widths[7])),
	}
	return " " + strings.Join(cells, "  ") + " "
}

func (m model) tableTitle(count int) string {
	scope := "all"
	if m.filter != "" {
		scope = "/" + m.filter
	}
	title := titleStyle.Render("Workspaces") + counterStyle.Render(fmt.Sprintf("(%s)[%d]", scope, count))
	if selected := len(m.selectedWorkspaces); selected > 0 {
		title += counterStyle.Render(fmt.Sprintf(" selected:%d", selected))
	}
	return title
}

// boxWithTitle draws a k9s-style bordered box with the title embedded in the
// top border line: ┌ Title ──────┐
func (m model) boxWithTitle(title string, rows []string, width int) string {
	titleWidth := lipgloss.Width(title)
	dashes := width - 4 - titleWidth
	if dashes < 0 {
		dashes = 0
	}

	top := borderStyle.Render("┌ ") + title + borderStyle.Render(" "+strings.Repeat("─", dashes)+"┐")
	bottom := borderStyle.Render("└" + strings.Repeat("─", width-2) + "┘")

	var b strings.Builder
	b.WriteString(top)
	b.WriteString("\n")
	for _, row := range rows {
		b.WriteString(borderStyle.Render("│"))
		b.WriteString(row)
		b.WriteString(borderStyle.Render("│"))
		b.WriteString("\n")
	}
	b.WriteString(bottom)

	return b.String()
}

func (m model) renderCrumbs() string {
	base := "workspaces"
	if m.templatesMode {
		base = "templates"
	}
	crumbs := crumbStyle.Render(base)
	if m.showDescribe {
		crumbs += " " + crumbStyle.Render("describe")
	}
	if m.editMode {
		crumbs += " " + crumbStyle.Render("edit")
	}
	if m.templatesMode && m.templateFilter != "" {
		crumbs += " " + filterStyle.Render("/"+m.templateFilter)
	}
	if !m.templatesMode && m.filter != "" {
		crumbs += " " + filterStyle.Render("/"+m.filter)
	}
	return crumbs
}

func (m model) renderPrompt(width int) string {
	switch {
	case m.busTarget != nil:
		return filterStyle.Render(fit("Bus group ("+m.busTarget.Manifest.Name+"): "+m.busGroup+"▏  Enter: save · empty: leave · Esc: cancel", width))
	case m.filterMode:
		return filterStyle.Render("/"+m.filter) + "▏"
	case m.templateFilterMode:
		return filterStyle.Render("/"+m.templateFilter) + "▏"
	default:
		style := mutedStyle
		if strings.Contains(strings.ToLower(m.message), "fail") || strings.Contains(strings.ToLower(m.message), "error") {
			style = errorStyle
		}
		return style.Render(fit(m.message, width))
	}
}

// renderCommandBox draws the k9s-style command prompt: a small rounded box shown
// between the top bar and the main view while ":" is active. ":" only switches
// the visible kind (workspaces/templates), so the box shows the typed text with
// an inline ghost completion plus the matching kinds.
func (m model) renderCommandBox(width int) string {
	bs := lipgloss.NewStyle().Foreground(colBorderFocus)

	typed := m.command
	matches := m.commandSuggestions()

	// Ghost completion: grey out the remainder of the single best match, k9s-style.
	ghost := ""
	if len(matches) > 0 && strings.HasPrefix(matches[0], strings.ToLower(typed)) {
		ghost = matches[0][len(typed):]
	}

	full := func(withHint bool) string {
		s := titleStyle.Render("> ") + dialogLabel.Render(typed) + mutedStyle.Render(ghost) + "▏"
		if !withHint {
			return s
		}
		if len(matches) > 0 {
			return s + mutedStyle.Render("  "+strings.Join(matches, "  "))
		}
		return s + errorStyle.Render("  no matching view")
	}

	cw := width - 4 // content area: width minus borders (2) and side padding (2)
	content := full(true)
	if lipgloss.Width(content) > cw {
		content = full(false) // drop the hint when it would overflow the box
	}
	pad := cw - lipgloss.Width(content)
	if pad < 0 {
		pad = 0
	}

	top := bs.Render("╭" + strings.Repeat("─", width-2) + "╮")
	mid := bs.Render("│") + " " + content + strings.Repeat(" ", pad) + " " + bs.Render("│")
	bottom := bs.Render("╰" + strings.Repeat("─", width-2) + "╯")
	return top + "\n" + mid + "\n" + bottom
}

func (m model) renderHelp() string {
	rows := [][2]string{
		{":", "switch view (:workspaces, :templates)"},
		{"/", "filter"},
		{"?", "toggle this help"},
		{"j / ↓", "down"},
		{"k / ↑", "up"},
		{"g / G", "top / bottom"},
		{"^f / ^b", "page down / up"},
		{"↵", "attach to workspace (default runtime)"},
		{"^a", "pick the agent, then attach"},
		{"i", "open or resume self improvement (/analyze to start analysis)"},
		{"s", "shell into container"},
		{"t", "start / stop container"},
		{"d", "describe"},
		{"l", "view session logs"},
		{"e", "edit"},
		{"u", "update workspace base image"},
		{"r", "recreate container (keeps the workspace)"},
		{"c", "create"},
		{"^d", "delete"},
		{"q / ^c", "quit"},
	}

	if m.cfg.AgentBus.Enabled {
		rows = append(rows, [2]string{"b", "set Agent Bus group (stopped workspace)"})
	}
	keyWidth := 0
	for _, row := range rows {
		if len(row[0]) > keyWidth {
			keyWidth = len(row[0])
		}
	}

	lines := make([]string, 0, len(rows)+2)
	for _, row := range rows {
		lines = append(lines, menuKeyStyle.Render(fit(row[0], keyWidth))+"  "+menuTextStyle.Render(row[1]))
	}
	lines = append(lines, "")
	lines = append(lines, mutedStyle.Render("Press any key to close."))

	return k9sDialog("Help", strings.Join(lines, "\n"), colBorder)
}

type describeField struct {
	key   string
	value string
	color lipgloss.Color // empty -> default value color
}

func (m model) describeFields(selected workspace.Summary) []describeField {
	manifest := selected.Manifest
	statusText, statusColor := m.workspaceStatus(selected)
	activityText, activityColor := m.workspaceActivity(selected)

	modules := "none"
	if len(manifest.Modules) > 0 {
		lines := make([]string, 0, len(manifest.Modules))
		for _, mod := range manifest.Modules {
			lines = append(lines, "• "+mod.InstanceID())
		}
		// One module per line as a bullet list; renderDescribePage splits on
		// newlines and indents the continuation lines under the value column.
		modules = strings.Join(lines, "\n")
	}

	fields := []describeField{
		{key: "Name", value: manifest.Name},
		{key: "Status", value: statusText, color: statusColor},
		{key: "Activity", value: activityText, color: activityColor},
		{key: "Runtime", value: manifest.Runtime},
		{key: "Default agent", value: manifest.EffectiveDefaultRuntime()},
		{key: "Agent runtimes", value: strings.Join(manifest.EnabledRuntimeNames(), ", ")},
		{key: "Image", value: manifest.ImageName},
		{key: "Container", value: manifest.ContainerName},
		{key: "Home", value: manifest.HomeDir},
		{key: "Base image", value: manifest.Image.BaseImage},
		{key: "Modules", value: modules},
		{key: "Created", value: manifest.CreatedAt.Format(time.RFC3339)},
	}

	if m.cfg.AgentBus.Enabled && manifest.AgentBus.Enabled {
		bus := m.statuses[manifest.Name].Bus
		fields = append(fields, describeField{key: "Agent Bus", value: fmt.Sprintf("%s · %d unread", manifest.AgentBus.Group, bus.Unread)}, describeField{key: "Agent task", value: strings.TrimSpace(bus.State + " " + bus.Summary)})
	}
	return append(fields, m.tokenFields(manifest.Name)...)
}

// tokenFields renders the tokscale token-usage synthesis (total and today) for
// the workspace, reflecting the current fetch state.
func (m model) tokenFields(name string) []describeField {
	if !m.isRunning(name) {
		return []describeField{{key: "Tokens", value: "start the container to measure usage", color: colMuted}}
	}

	state, ok := m.tokens[name]
	switch {
	case !ok || state.loading || !state.loaded:
		return []describeField{{key: "Tokens", value: "measuring with tokscale…", color: colMuted}}
	case state.err != "":
		return []describeField{{key: "Tokens", value: "tokscale error: " + state.err, color: colError}}
	}

	usage := state.usage
	return []describeField{
		{key: "Tokens total", value: fmt.Sprintf("%s tok (%s in / %s out / %s cache)   %s   %d msg", humanCount(usage.TotalTokens), humanCount(usage.TotalInput), humanCount(usage.TotalOutput), humanCount(usage.TotalCacheRead), money(usage.TotalCost), usage.TotalMsgs), color: colRunning},
		{key: "Tokens today", value: fmt.Sprintf("%s tok   %s   %d msg", humanCount(usage.TodayTokens), money(usage.TodayCost), usage.TodayMsgs)},
	}
}

// humanCount formats an integer with thousands separators, e.g. 1234567 -> 1,234,567.
func humanCount(n int64) string {
	s := fmt.Sprintf("%d", n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}

	var out strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(r)
	}

	if neg {
		return "-" + out.String()
	}
	return out.String()
}

func money(v float64) string {
	return fmt.Sprintf("$%.2f", v)
}

// renderDescribePage renders the describe view as a full page (like k9s pushes
// a describe view), replacing the workspace table while it is open.
func (m model) renderDescribePage(width, height int) string {
	inner := width - 2
	contentWidth := inner - 2

	blank := " " + strings.Repeat(" ", contentWidth) + " "

	selected, ok := m.selectedWorkspace()
	if !ok {
		rows := []string{" " + mutedStyle.Render(fit("No workspace selected.", contentWidth)) + " "}
		for len(rows) < height-1 {
			rows = append(rows, blank)
		}
		return m.boxWithTitle(titleStyle.Render("Describe"), rows, width)
	}

	fields := m.describeFields(selected)
	labelWidth := 0
	for _, f := range fields {
		if len(f.key)+1 > labelWidth {
			labelWidth = len(f.key) + 1
		}
	}

	rows := make([]string, 0, height-1)
	rows = append(rows, blank)
	for _, f := range fields {
		valWidth := contentWidth - labelWidth - 1
		// A value may span multiple lines (e.g. the Modules bullet list): the label
		// shows on the first line, continuation lines align under the value column.
		for i, line := range strings.Split(f.value, "\n") {
			label := f.key + ":"
			if i > 0 {
				label = ""
			}
			key := infoKeyStyle.Render(fit(label, labelWidth))
			valRaw := fit(line, valWidth)
			val := infoValStyle.Render(valRaw)
			if f.color != "" {
				val = lipgloss.NewStyle().Foreground(f.color).Render(valRaw)
			}
			rows = append(rows, " "+key+" "+val+" ")
		}
	}
	for len(rows) < height-1 {
		rows = append(rows, blank)
	}

	title := titleStyle.Render("Describe") + counterStyle.Render("("+selected.Manifest.Name+")")
	return m.boxWithTitle(title, rows, width)
}

func (m model) renderLogPage(width, height int) string {
	const margin = 2
	contentWidth := max(20, width-margin*2)
	rows := make([]string, 0, height)
	if m.logError != "" {
		rows = append(rows, strings.Repeat(" ", margin)+errorStyle.Render(fit("Unable to read session: "+m.logError, contentWidth)))
	} else if m.logLoading && len(m.logLines) == 0 {
		rows = append(rows, strings.Repeat(" ", margin)+mutedStyle.Render(fit("Loading OpenCode session...", contentWidth)))
	} else if len(m.logLines) == 0 {
		rows = append(rows, strings.Repeat(" ", margin)+mutedStyle.Render(fit("No OpenCode session output yet.", contentWidth)))
	} else {
		capacity := max(1, height)
		maxScroll := max(0, len(m.logLines)-capacity)
		start := clamp(m.logScroll, 0, maxScroll)
		end := min(len(m.logLines), start+capacity)
		for _, line := range m.logLines[start:end] {
			rows = append(rows, strings.Repeat(" ", margin)+renderLogLine(line, contentWidth))
		}
	}
	for len(rows) < height {
		rows = append(rows, strings.Repeat(" ", width))
	}
	return strings.Join(rows, "\n")
}

func renderLogLine(line logLine, width int) string {
	if line.text == "" {
		if line.kind == logPanel || line.kind == logPanelMuted || line.kind == logTodo {
			return lipgloss.NewStyle().Background(lipgloss.Color("#141414")).Width(width).Render("")
		}
		return ""
	}
	raw := fit(line.text, width-2)
	text := raw
	if line.source != "" {
		text = highlightCodeLine(raw, line.source)
		if line.kind == logDiffAdded || line.kind == logDiffRemoved {
			prefix, code := raw[:1], raw[1:]
			prefixColor := lipgloss.Color("#4fd6be")
			if line.kind == logDiffRemoved {
				prefixColor = lipgloss.Color("#c53b53")
			}
			text = lipgloss.NewStyle().Foreground(prefixColor).Render(prefix) + highlightCodeLine(code, line.source)
		}
	}
	var style lipgloss.Style
	switch line.kind {
	case logUser:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#eeeeee")).Background(lipgloss.Color("#141414")).BorderLeft(true).BorderForeground(lipgloss.Color("#5c9cf5")).PaddingLeft(2).Width(width - 1)
	case logAssistant:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#eeeeee")).PaddingLeft(1)
	case logReasoning:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#fab283")).PaddingLeft(1)
	case logTool:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#4fd6be")).PaddingLeft(1)
	case logToolOutput:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080")).PaddingLeft(3)
	case logPanel:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#eeeeee")).Background(lipgloss.Color("#141414")).PaddingLeft(2).Width(width)
	case logPanelMuted:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080")).Background(lipgloss.Color("#141414")).PaddingLeft(2).Width(width)
	case logDiffAdded:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#4fd6be")).Background(lipgloss.Color("#14211d")).PaddingLeft(2).Width(width)
	case logDiffRemoved:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#c53b53")).Background(lipgloss.Color("#211317")).PaddingLeft(2).Width(width)
	case logTodo:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080")).Background(lipgloss.Color("#141414")).PaddingLeft(2).Width(width)
	case logError:
		style = lipgloss.NewStyle().Foreground(lipgloss.Color("#e06c75")).PaddingLeft(1)
	}
	return style.Render(text)
}

func highlightCodeLine(text, filename string) string {
	lexer := lexers.Match(filename)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	iterator, err := lexer.Tokenise(nil, text)
	if err != nil {
		return text
	}
	var out strings.Builder
	for token := iterator(); token != chroma.EOF; token = iterator() {
		color := syntaxTokenColor(token.Type)
		if color == "" {
			out.WriteString(token.Value)
		} else {
			out.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(token.Value))
		}
	}
	return out.String()
}

func syntaxTokenColor(token chroma.TokenType) string {
	switch {
	case token.InCategory(chroma.Comment):
		return "#808080"
	case token.InSubCategory(chroma.NameClass), token.InSubCategory(chroma.NameNamespace), token == chroma.KeywordType:
		return "#e5c07b"
	case token.InCategory(chroma.Keyword):
		return "#9d7cd8"
	case token.InSubCategory(chroma.NameFunction):
		return "#fab283"
	case token.InSubCategory(chroma.NameVariable):
		return "#e06c75"
	case token.InSubCategory(chroma.LiteralString):
		return "#7fd88f"
	case token.InSubCategory(chroma.LiteralNumber):
		return "#f5a742"
	case token.InCategory(chroma.Operator):
		return "#56b6c2"
	case token.InCategory(chroma.Punctuation):
		return "#eeeeee"
	default:
		return ""
	}
}

func (m model) renderDeleteConfirmation() string {
	noun := "workspace"
	name := m.selectedWorkspaceName()
	if m.templatesMode {
		noun = "template"
		name = ""
		if t, ok := m.selectedTemplate(); ok {
			name = t.Name
		}
	}
	if !m.templatesMode && len(m.selectedWorkspaces) > 0 {
		name = m.actionTargetLabel(m.actionTargetWorkspaces())
		noun = "workspaces"
	}
	if name == "" {
		name = "selected " + noun
	}

	caption := "This action cannot be undone."
	if !m.templatesMode && m.cfg.PreserveData {
		caption = "The home directory is preserved on disk."
	}

	content := lipgloss.JoinVertical(
		lipgloss.Center,
		dialogText.Render("Delete "+noun+" ")+dialogLabel.Render(name)+dialogText.Render("?"),
		dialogText.Render(caption),
		"",
		deleteDialogButtons(m.dialogFocus),
	)

	return k9sDialog("Confirm Delete", content, colBorder)
}

func (m model) renderErrorDialog() string {
	title := m.errorTitle
	if title == "" {
		title = "Error"
	}
	width := clamp(m.width-16, 40, 96)
	content := lipgloss.JoinVertical(
		lipgloss.Left,
		errorStyle.Render(title),
		"",
		dialogText.Render(wrapText(m.errorMessage, width)),
		"",
		mutedStyle.Render("Press Enter or Esc to close."),
	)
	return k9sDialog("Error", content, colError)
}

func (m *model) showError(title, message string) {
	m.errorTitle = title
	m.errorMessage = message
	m.message = "Error: " + title + ". Press Enter or Esc to view the dashboard."
}

func (m *model) clearError() {
	m.errorTitle = ""
	m.errorMessage = ""
	m.message = ""
}

func (m model) renderCreatePrompt() string {
	// Name field: a focus caret only while the name has focus, so it is clear which
	// element is active.
	nameText := dialogLabel.Render(m.createName)
	if m.createFocus == createFocusName {
		nameText += "▏"
	}
	nameBorder := colBorder
	if m.createFocus == createFocusName {
		nameBorder = colBorderFocus
	}
	field := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder()).
		BorderForeground(nameBorder).
		Padding(0, 1).
		Width(30).
		Render(nameText)

	reason, ok := m.validateCreateName()
	// Keep a blank line where the reason goes so the dialog height is stable.
	hint := " "
	if reason != "" {
		hint = errorStyle.Render(reason)
	}

	selectorRows := []string{m.renderCreateRuntimeSelector()}
	if len(m.createTemplates) > 0 {
		selectorRows = append(selectorRows, m.renderCreateTemplateSelector())
	}

	parts := []string{
		dialogText.Render("Enter a name for the new workspace."),
		"",
		dialogText.Render("Name"),
		field,
		hint,
		lipgloss.JoinVertical(lipgloss.Left, selectorRows...),
		"",
	}

	parts = append(parts, createDialogButtons(m.createFocus, ok))

	content := lipgloss.JoinVertical(lipgloss.Center, parts...)
	return k9sDialog("New Workspace", content, colBorder)
}

// createSelectorLabel pads a selector label ("Default runtime", "Template") so
// the inline ‹ value › chips line up in a tidy column.
func createSelectorLabel(label string) string {
	return lipgloss.NewStyle().Width(len("Default runtime") + 2).Render(dialogText.Render(label))
}

func (m model) renderCreateRuntimeSelector() string {
	label := runtimeDisplayName(m.createDefaultRuntime)
	return createSelectorLabel("Default runtime") + renderCreateChoice(label, m.createFocus == createFocusRuntime)
}

// renderCreateTemplateSelector renders the inline ‹ name › template chooser row:
// ‹ / › arrows cycle through "None" plus each template.
func (m model) renderCreateTemplateSelector() string {
	label := "None"
	if t := m.selectedCreateTemplate(); t != nil {
		label = fmt.Sprintf("%s  (%d module%s)", t.Name, len(t.Modules), plural(len(t.Modules), "", "s"))
	}
	return createSelectorLabel("Template") + renderCreateChoice(label, m.createFocus == createFocusTemplate)
}

// renderCreateChoice renders a compact inline ‹ value › selector. A focused chip
// reuses the button focus look (black on dodgerblue) so the active control stays
// obvious without a bulky bordered box.
func renderCreateChoice(value string, focused bool) string {
	if focused {
		return lipgloss.NewStyle().
			Foreground(lipgloss.Color("#000000")).
			Background(colBorder).
			Bold(true).
			Render("‹ " + value + " ›")
	}
	return mutedStyle.Render("‹ ") + dialogText.Render(value) + mutedStyle.Render(" ›")
}

// createDialogButtons renders the create dialog's OK/Cancel row. OK is greyed
// out and unfocusable-looking when okEnabled is false (invalid name).
func createDialogButtons(focus int, okEnabled bool) string {
	var okBtn string
	switch {
	case !okEnabled:
		okBtn = dialogButtonOff.Render("OK")
	case focus == createFocusOK:
		okBtn = dialogButtonHot.Render("OK")
	default:
		okBtn = dialogButton.Render("OK")
	}

	cancelBtn := dialogButton.Render("Cancel")
	if focus == createFocusCancel {
		cancelBtn = dialogButtonHot.Render("Cancel")
	}

	return okBtn + "  " + cancelBtn
}

// k9sDialog renders a k9s-style popup: a bordered box with the title centered
// in the top border and the content block padded inside. The caller controls
// the internal alignment of content (center it with JoinVertical(Center) or
// keep it left-aligned with JoinVertical(Left)).
func k9sDialog(title, content string, border lipgloss.Color) string {
	lines := strings.Split(content, "\n")
	blockWidth := 0
	for _, line := range lines {
		if w := lipgloss.Width(line); w > blockWidth {
			blockWidth = w
		}
	}

	const padX = 3
	titleText := " " + title + " "
	inner := blockWidth + padX*2
	if w := lipgloss.Width(titleText) + 2; w > inner {
		inner = w
	}

	bs := lipgloss.NewStyle().Foreground(border)
	titleWidth := lipgloss.Width(titleText)
	leftDash := (inner - titleWidth) / 2
	rightDash := inner - titleWidth - leftDash

	top := bs.Render("┌"+strings.Repeat("─", leftDash)) + dialogLabel.Render(titleText) + bs.Render(strings.Repeat("─", rightDash)+"┐")
	padRow := bs.Render("│") + strings.Repeat(" ", inner) + bs.Render("│")
	bottom := bs.Render("└" + strings.Repeat("─", inner) + "┘")

	var b strings.Builder
	b.WriteString(top + "\n")
	b.WriteString(padRow + "\n")
	for _, line := range lines {
		right := inner - padX - lipgloss.Width(line)
		if right < 0 {
			right = 0
		}
		b.WriteString(bs.Render("│") + strings.Repeat(" ", padX) + line + strings.Repeat(" ", right) + bs.Render("│") + "\n")
	}
	b.WriteString(padRow + "\n")
	b.WriteString(bottom)

	return b.String()
}

// deleteDialogButtons renders the confirm-delete buttons with strong contrast: a
// red, destructive OK and a green/neutral Cancel, so the two are clearly distinct
// and the dangerous choice stands out. The focused button (index 0 = OK, 1 =
// Cancel) is the bright, bold variant.
func deleteDialogButtons(focused int) string {
	ok := dialogButtonDanger.Render("OK")
	if focused == 0 {
		ok = dialogButtonDangerHot.Render("OK")
	}
	cancel := dialogButtonSafe.Render("Cancel")
	if focused == 1 {
		cancel = dialogButtonSafeHot.Render("Cancel")
	}

	return ok + "  " + cancel
}

func overlayCentered(base string, popup string, width int, height int) string {
	baseLines := strings.Split(base, "\n")
	popupLines := strings.Split(popup, "\n")
	canvasHeight := max(height, len(baseLines))
	lines := make([]string, canvasHeight)

	for i := range lines {
		if i < len(baseLines) {
			lines[i] = baseLines[i]
		} else {
			lines[i] = ""
		}
	}

	start := max(0, (canvasHeight-len(popupLines))/2)
	for i, line := range popupLines {
		row := start + i
		if row >= len(lines) {
			break
		}
		lines[row] = lipgloss.PlaceHorizontal(width, lipgloss.Center, line)
	}

	return strings.Join(lines, "\n")
}

// commandSuggestions returns the canonical kind names whose name or one of their
// aliases starts with the text typed at the ":" prompt.
func (m model) commandSuggestions() []string {
	q := strings.ToLower(strings.TrimSpace(m.command))
	matches := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if kindMatchesPrefix(k, q) {
			matches = append(matches, k.name)
		}
	}
	return matches
}

func kindMatchesPrefix(k resourceKind, q string) bool {
	if q == "" || strings.HasPrefix(k.name, q) {
		return true
	}
	for _, a := range k.aliases {
		if strings.HasPrefix(a, q) {
			return true
		}
	}
	return false
}

func (m model) runtimeStatus() string {
	if m.runtimeError != "" {
		return m.cfg.Runtime + " unavailable"
	}

	if m.runtimeName == "" {
		return m.cfg.Runtime + " checking"
	}

	return m.runtimeName + " available"
}

// workspaceStatus returns the display text and color for a workspace container.
func (m model) workspaceStatus(ws workspace.Summary) (string, lipgloss.Color) {
	if m.updating[ws.Manifest.Name] {
		return "updating", colStarting
	}
	if m.recreating[ws.Manifest.Name] {
		return "recreating", colStarting
	}

	// A freshly created workspace has no container yet (the runtime reports it
	// "missing") while its image builds and the container is created. Surface
	// that in-progress work as "creating" until provisioning completes.
	if m.provisioning[ws.Manifest.Name] {
		return "creating", colStarting
	}

	status, ok := m.statuses[ws.Manifest.Name]
	if !ok || status.Container == "" {
		return "checking", colMuted
	}
	if status.Error != "" {
		return "error", colError
	}

	switch status.Container {
	case runtime.StatusRunning:
		return "running", colRunning
	case runtime.StatusCreated:
		return "created", colStarting
	case "restarting":
		return "starting", colStarting
	case "paused":
		return "paused", colStopped
	case runtime.StatusExited:
		return "stopped", colStopped
	case "dead":
		return "dead", colError
	case "removing":
		return "removing", colMuted
	case runtime.StatusMissing:
		return "missing", colMuted
	default:
		return status.Container, colMuted
	}
}

// workspaceActivity returns the display text and color for what opencode is
// doing inside a workspace. It only applies to a running container; otherwise
// the lifecycle STATUS column already conveys that the container is not up.
func (m model) workspaceActivity(ws workspace.Summary) (string, lipgloss.Color) {
	// A running install/uninstall job freezes interactive access (see
	// attachSelected/shellSelected), so surface it ahead of the plugin-reported
	// activity to make clear why attaching is refused.
	if m.installing[ws.Manifest.Name] {
		return "installing", colStarting
	}

	status, ok := m.statuses[ws.Manifest.Name]
	if !ok {
		return "—", colMuted
	}

	switch status.Activity {
	case workspace.ActivityNew:
		return "unused", colTitle
	case workspace.ActivityWorking:
		return "working", colRunning
	case workspace.ActivityWaiting:
		return "waiting", colStopped
	case workspace.ActivitySleeping:
		return "sleeping", colMuted
	case workspace.ActivityError:
		return "error", colError
	case workspace.ActivityOff:
		return "off", colMuted
	default:
		if status.Container == runtime.StatusRunning {
			return "starting", colMuted
		}
		return "—", colMuted
	}
}

// attentionCounts returns how many running workspaces are blocked on a
// permission prompt (waiting) and how many have finished their turn and gone
// idle (sleeping).
func (m model) attentionCounts() (waiting, sleeping int) {
	for _, status := range m.statuses {
		if status.Container != runtime.StatusRunning {
			continue
		}
		switch status.Activity {
		case workspace.ActivityWaiting:
			waiting++
		case workspace.ActivitySleeping:
			sleeping++
		}
	}
	return waiting, sleeping
}

func (m *model) requestDelete() {
	if len(m.actionTargetWorkspaces()) == 0 {
		m.message = "No workspace selected."
		return
	}

	// Default to Cancel: deleting is destructive, so an accidental Enter on the
	// confirmation should not delete.
	m.dialogFocus = 1
	m.confirmDelete = true
}

func (m model) describeSelected() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Describe requires a selected workspace."
		return m, nil
	}

	m.showDescribe = true
	m.message = "Describe — press esc to go back."

	// Refresh token usage if the container is running; tokscale runs inside it.
	name := selected.Manifest.Name
	if m.lifecycleErr == "" && m.isRunning(name) {
		m.tokens[name] = tokenState{loading: true}
		return m, m.fetchTokenUsage(selected)
	}

	return m, nil
}

// showSessionLog opens a read-only, k9s-style transcript of the selected
// workspace's latest OpenCode session. It deliberately does not attach a TUI.
func (m model) showSessionLog() (tea.Model, tea.Cmd) {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "Logs requires a selected workspace."
		return m, nil
	}
	if !m.isRunning(selected.Manifest.Name) {
		m.message = "Logs requires a running workspace."
		return m, nil
	}
	m.showLogs = true
	m.showDescribe = false
	m.logWorkspace = selected.Manifest.Name
	m.logLines = nil
	m.logScroll = 0
	m.logFollow = true
	m.logLoading = true
	m.logDirty = false
	m.logError = ""
	m.message = "Logs - auto-scroll is on. Press s to toggle; use Up/Down or Page Up/Page Down to scroll."
	return m, tea.Batch(m.fetchSessionLog(selected), m.watchSessionLogEvents(selected))
}

func (m model) updateLogs(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q":
		m.showLogs = false
		if m.logCancel != nil {
			m.logCancel()
			m.logCancel = nil
		}
		m.message = ""
	case "s":
		m.logFollow = !m.logFollow
		if m.logFollow {
			m.scrollLogToEnd()
			m.message = "Logs auto-scroll enabled."
		} else {
			m.message = "Logs auto-scroll disabled."
		}
	case "up":
		m.logScroll--
		m.clampLogScroll()
	case "down":
		m.logScroll++
		m.clampLogScroll()
	case "ctrl+b", "pgup":
		m.logScroll -= m.logViewportHeight()
		m.clampLogScroll()
	case "ctrl+f", "pgdown":
		m.logScroll += m.logViewportHeight()
		m.clampLogScroll()
	}
	return m, nil
}

func (m model) fetchSessionLog(summary workspace.Summary) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		messages, err := m.lifecycle.SessionMessages(ctx, summary)
		if err != nil {
			return sessionLogMsg{name: summary.Manifest.Name, err: err}
		}
		lines, err := sessionLogLines(messages)
		return sessionLogMsg{name: summary.Manifest.Name, lines: lines, err: err}
	}
}

// watchSessionLogEvents keeps one SSE connection open while the log page is
// visible. A one-slot channel coalesces rapid text-part updates so a streaming
// response never triggers overlapping transcript reads.
func (m *model) watchSessionLogEvents(summary workspace.Summary) tea.Cmd {
	if m.logCancel != nil {
		m.logCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.logCancel = cancel
	events := make(chan tea.Msg, 1)
	m.logEvents = events
	go func() {
		cmd, err := m.lifecycle.SessionEvents(ctx, summary)
		if err != nil {
			events <- sessionLogEventErrorMsg{name: summary.Manifest.Name, err: err}
			close(events)
			return
		}
		stdout, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			events <- sessionLogEventErrorMsg{name: summary.Manifest.Name, err: err}
			close(events)
			return
		}
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			event := sessionEventType(scanner.Text())
			if !strings.HasPrefix(event, "message.") && !strings.HasPrefix(event, "session.") {
				continue
			}
			select {
			case events <- sessionLogEventMsg{name: summary.Manifest.Name}:
			default:
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			select {
			case events <- sessionLogEventErrorMsg{name: summary.Manifest.Name, err: err}:
			default:
			}
		}
		_ = cmd.Wait()
		close(events)
	}()
	return m.nextSessionLogEvent()
}

func sessionEventType(line string) string {
	if strings.HasPrefix(line, "event:") {
		return strings.TrimSpace(strings.TrimPrefix(line, "event:"))
	}
	if !strings.HasPrefix(line, "data:") {
		return ""
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	var event struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
		} `json:"payload"`
	}
	if json.Unmarshal([]byte(data), &event) != nil {
		return ""
	}
	if event.Type != "" {
		return event.Type
	}
	return event.Payload.Type
}

func (m model) nextSessionLogEvent() tea.Cmd {
	events := m.logEvents
	return func() tea.Msg {
		if events == nil {
			return nil
		}
		return <-events
	}
}

func (m model) logViewportHeight() int { return max(1, m.height-4) }

func (m *model) clampLogScroll() {
	maxScroll := max(0, len(m.logLines)-m.logViewportHeight())
	m.logScroll = clamp(m.logScroll, 0, maxScroll)
}

func (m *model) scrollLogToEnd() {
	m.logScroll = max(0, len(m.logLines)-m.logViewportHeight())
}

// sessionLogLines translates every OpenCode message part into transcript rows.
// The OpenCode TUI gives each part its own renderer; retaining that distinction
// here prevents reasoning, tool output, writes, and todo updates disappearing.
func sessionLogLines(data []byte) ([]logLine, error) {
	var messages []struct {
		Info struct {
			Role string `json:"role"`
		} `json:"info"`
		Parts []json.RawMessage `json:"parts"`
	}
	if err := json.Unmarshal(data, &messages); err != nil {
		return nil, fmt.Errorf("decode OpenCode session messages: %w", err)
	}
	var lines []logLine
	for _, message := range messages {
		for _, part := range message.Parts {
			var header struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(part, &header); err != nil {
				return nil, fmt.Errorf("decode OpenCode message part: %w", err)
			}
			switch header.Type {
			case "text":
				var text struct {
					Text      string `json:"text"`
					Synthetic bool   `json:"synthetic"`
					Ignored   bool   `json:"ignored"`
				}
				_ = json.Unmarshal(part, &text)
				if text.Text == "" || text.Synthetic || text.Ignored {
					continue
				}
				kind := logAssistant
				if message.Info.Role == "user" {
					kind = logUser
				}
				lines = appendLogText(lines, kind, text.Text)
			case "reasoning":
				var reasoning struct {
					Text string `json:"text"`
					Time struct {
						Start int64 `json:"start"`
						End   int64 `json:"end"`
					} `json:"time"`
				}
				_ = json.Unmarshal(part, &reasoning)
				if cleaned := strings.TrimSpace(strings.ReplaceAll(reasoning.Text, "[REDACTED]", "")); cleaned != "" {
					title := "+ Thought: " + reasoningTitle(cleaned)
					if reasoning.Time.End > reasoning.Time.Start {
						title += " · " + formatLogDuration(reasoning.Time.End-reasoning.Time.Start)
					}
					lines = append(lines, logLine{text: title, kind: logReasoning}, logLine{})
				}
			case "tool":
				lines = append(lines, toolLogLines(part)...)
			case "subtask":
				var subtask struct {
					Description string `json:"description"`
					Prompt      string `json:"prompt"`
				}
				_ = json.Unmarshal(part, &subtask)
				lines = appendLogBlock(lines, logTool, "Subtask", firstNonEmpty(subtask.Description, subtask.Prompt))
			case "agent":
				var agent struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(part, &agent)
				lines = appendLogBlock(lines, logTool, "Agent", agent.Name)
			case "patch":
				var patch struct {
					Files []string `json:"files"`
				}
				_ = json.Unmarshal(part, &patch)
				lines = appendLogBlock(lines, logTool, "Edited", strings.Join(patch.Files, ", "))
			case "retry":
				var retry struct {
					Attempt int `json:"attempt"`
					Error   struct {
						Data struct {
							Message string `json:"message"`
						} `json:"data"`
					} `json:"error"`
				}
				_ = json.Unmarshal(part, &retry)
				lines = appendLogBlock(lines, logError, fmt.Sprintf("Retry %d", retry.Attempt), retry.Error.Data.Message)
			case "compaction":
				lines = appendLogBlock(lines, logTool, "Compaction", "Conversation compacted")
			}
		}
	}
	return lines, nil
}

func appendLogBlock(lines []logLine, kind logLineKind, label, text string) []logLine {
	if text = strings.TrimSpace(text); text == "" {
		return lines
	}
	for i, line := range strings.Split(text, "\n") {
		if i == 0 {
			line = label + "  " + line
		}
		lines = append(lines, logLine{text: line, kind: kind})
	}
	return append(lines, logLine{})
}

func appendLogText(lines []logLine, kind logLineKind, text string) []logLine {
	if text = strings.TrimSpace(text); text == "" {
		return lines
	}
	for _, line := range strings.Split(text, "\n") {
		lines = append(lines, logLine{text: line, kind: kind})
	}
	return append(lines, logLine{})
}

func reasoningTitle(text string) string {
	line := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
	return strings.Trim(line, "*_# `")
}

func formatLogDuration(milliseconds int64) string {
	if milliseconds < 1000 {
		return fmt.Sprintf("%dms", milliseconds)
	}
	return fmt.Sprintf("%.1fs", float64(milliseconds)/1000)
}

func toolLogLines(data json.RawMessage) []logLine {
	var tool struct {
		Tool  string `json:"tool"`
		State struct {
			Status   string          `json:"status"`
			Title    string          `json:"title"`
			Output   string          `json:"output"`
			Error    string          `json:"error"`
			Input    json.RawMessage `json:"input"`
			Metadata struct {
				Diff  string `json:"diff"`
				Files []struct {
					Type         string `json:"type"`
					RelativePath string `json:"relativePath"`
					FilePath     string `json:"filePath"`
					Patch        string `json:"patch"`
					MovePath     string `json:"movePath"`
					Additions    int    `json:"additions"`
					Deletions    int    `json:"deletions"`
				} `json:"files"`
				Todos []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"todos"`
			} `json:"metadata"`
		} `json:"state"`
	}
	_ = json.Unmarshal(data, &tool)
	var input map[string]any
	_ = json.Unmarshal(tool.State.Input, &input)
	var lines []logLine
	if tool.Tool == "todowrite" {
		todos := tool.State.Metadata.Todos
		if len(todos) == 0 {
			var input struct {
				Todos []struct {
					Content string `json:"content"`
					Status  string `json:"status"`
				} `json:"todos"`
			}
			_ = json.Unmarshal(tool.State.Input, &input)
			todos = input.Todos
		}
		if len(todos) > 0 {
			lines = append(lines, logLine{text: "# Todos", kind: logPanelMuted}, logLine{kind: logPanel})
		}
		for _, todo := range todos {
			mark := "[ ]"
			if todo.Status == "completed" {
				mark = "[✓]"
			} else if todo.Status == "in_progress" {
				mark = "[•]"
			}
			lines = append(lines, logLine{text: "Todo  " + mark + " " + todo.Content, kind: logTodo})
		}
		if len(lines) > 0 {
			return append(lines, logLine{})
		}
	}
	if tool.Tool == "bash" || tool.Tool == "shell" {
		command := stringInput(input, "command")
		if command == "" {
			command = firstNonEmpty(tool.State.Title, tool.Tool)
		}
		if workdir := stringInput(input, "workdir"); workdir != "" {
			lines = append(lines, logLine{text: "# Running in " + filepath.Base(workdir), kind: logPanelMuted}, logLine{kind: logPanel})
		}
		lines = append(lines, logLine{text: "$ " + command, kind: logPanel})
		return appendPanelOutput(lines, tool.State.Output, tool.State.Error)
	}
	if tool.Tool == "read" {
		path := stringInput(input, "filePath", "path")
		label := "Read"
		if path != "" {
			label += " " + path
		}
		if offset, ok := input["offset"]; ok {
			label += fmt.Sprintf(" [offset=%v", offset)
			if limit, ok := input["limit"]; ok {
				label += fmt.Sprintf(", limit=%v", limit)
			}
			label += "]"
		} else if limit, ok := input["limit"]; ok {
			label += fmt.Sprintf(" [limit=%v]", limit)
		}
		return appendLogBlock(lines, logTool, "→", label)
	}
	if tool.Tool == "write" {
		path := stringInput(input, "filePath", "path")
		if path == "" {
			path = strings.TrimPrefix(tool.State.Title, "Write ")
		}
		lines = append(lines, logLine{text: "# Wrote " + path, kind: logPanelMuted}, logLine{kind: logPanel})
		if content := stringInput(input, "content"); content != "" {
			return appendPanelCode(lines, content, tool.State.Error, path)
		}
		return appendPanelOutput(lines, tool.State.Output, tool.State.Error)
	}
	if tool.Tool == "apply_patch" {
		if tool.State.Error != "" {
			return appendLogBlock(lines, logError, "Error", tool.State.Error)
		}
		if len(tool.State.Metadata.Files) > 0 {
			for _, file := range tool.State.Metadata.Files {
				path := firstNonEmpty(file.RelativePath, file.FilePath)
				title := "← Patched " + path
				switch file.Type {
				case "add":
					title = "# Created " + path
				case "delete":
					title = "# Deleted " + path
				case "move":
					title = "# Moved " + file.FilePath + " → " + path
				}
				lines = append(lines, logLine{text: title, kind: logPanelMuted}, logLine{kind: logPanel})
				if file.Type == "delete" && file.Patch == "" {
					lines = append(lines, logLine{text: fmt.Sprintf("-%d lines", file.Deletions), kind: logDiffRemoved})
				} else {
					lines = appendDiffLines(lines, file.Patch, path)
				}
				lines = append(lines, logLine{})
			}
			return lines
		}
		return appendLogText(lines, logTool, tool.State.Output)
	}
	if tool.Tool == "edit" && tool.State.Metadata.Diff != "" {
		path := stringInput(input, "filePath", "path")
		lines = append(lines, logLine{text: "← Edit " + path, kind: logPanelMuted}, logLine{kind: logPanel})
		lines = appendDiffLines(lines, tool.State.Metadata.Diff, path)
		return append(lines, logLine{})
	}
	label := firstNonEmpty(tool.State.Title, tool.Tool)
	if tool.State.Error != "" {
		return appendLogBlock(lines, logError, label, tool.State.Error)
	}
	lines = appendLogBlock(lines, logTool, "*", label)
	return appendToolOutput(lines, tool.State.Output, "")
}

func appendToolOutput(lines []logLine, output, failure string) []logLine {
	if failure != "" {
		return appendLogBlock(lines, logError, "Error", failure)
	}
	if output == "" {
		return lines
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		lines = append(lines, logLine{text: "| " + line, kind: logToolOutput})
	}
	return append(lines, logLine{})
}

func appendPanelOutput(lines []logLine, output, failure string) []logLine {
	if failure != "" {
		lines = append(lines, logLine{text: "Error: " + failure, kind: logError})
		return append(lines, logLine{})
	}
	if output != "" {
		lines = append(lines, logLine{kind: logPanel})
		for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
			lines = append(lines, logLine{text: line, kind: logPanel})
		}
	}
	return append(lines, logLine{})
}

func appendPanelCode(lines []logLine, code, failure, filename string) []logLine {
	if failure != "" {
		lines = append(lines, logLine{text: "Error: " + failure, kind: logError})
		return append(lines, logLine{})
	}
	if code != "" {
		for _, line := range strings.Split(strings.TrimSpace(code), "\n") {
			lines = append(lines, logLine{text: line, kind: logPanel, source: filename})
		}
	}
	return append(lines, logLine{})
}

func appendDiffLines(lines []logLine, patch, filename string) []logLine {
	for _, line := range strings.Split(strings.TrimSpace(patch), "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git"), strings.HasPrefix(line, "index "), strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			continue
		case strings.HasPrefix(line, "@@"):
			lines = append(lines, logLine{text: line, kind: logPanelMuted})
		case strings.HasPrefix(line, "+"):
			lines = append(lines, logLine{text: line, kind: logDiffAdded, source: filename})
		case strings.HasPrefix(line, "-"):
			lines = append(lines, logLine{text: line, kind: logDiffRemoved, source: filename})
		default:
			lines = append(lines, logLine{text: line, kind: logPanel, source: filename})
		}
	}
	return lines
}

func stringInput(input map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := input[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (m model) fetchTokenUsage(summary workspace.Summary) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		usage, err := m.lifecycle.TokenUsage(ctx, summary)
		return tokenUsageMsg{name: summary.Manifest.Name, usage: usage, err: err}
	}
}

// checkForUpdate queries the npm registry for the latest published release and,
// when it is newer than the running build, returns an updateAvailableMsg so the
// header can advertise it. It is best-effort: development builds and any network
// or parse failure simply yield no message (the dashboard works offline).
func checkForUpdate() tea.Msg {
	if appVersion == "dev" {
		return nil
	}

	endpoint := "https://registry.npmjs.org/-/package/" + url.PathEscape(npmPackageName) + "/dist-tags"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		slog.Debug("update check: build request failed", "error", err)
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Debug("update check: request failed", "error", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("update check: unexpected status", "status", resp.StatusCode)
		return nil
	}

	var tags struct {
		Latest string `json:"latest"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		slog.Debug("update check: decode failed", "error", err)
		return nil
	}
	if tags.Latest == "" || !versionIsNewer(tags.Latest, appVersion) {
		return nil
	}
	return updateAvailableMsg{latest: tags.Latest}
}

// versionIsNewer reports whether semantic version latest is strictly greater
// than current. It compares the major.minor.patch triple and ignores any
// pre-release or build metadata; unparseable parts count as 0.
func versionIsNewer(latest, current string) bool {
	l := parseVersion(latest)
	c := parseVersion(current)
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parseVersion(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	var out [3]int
	for i, part := range strings.SplitN(s, ".", 3) {
		if i > 2 {
			break
		}
		out[i], _ = strconv.Atoi(part)
	}
	return out
}

// workspaceBaseVersion renders the configured base image tag. The reference is
// persisted with each workspace, so it remains meaningful while stopped and does
// not require an exec into the workspace container.
func workspaceBaseVersion(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "unknown"
	}
	if at := strings.LastIndexByte(ref, '@'); at >= 0 {
		return "digest"
	}
	if colon := strings.LastIndexByte(ref, ':'); colon > strings.LastIndexByte(ref, '/') {
		return ref[colon+1:]
	}
	return "latest"
}

// workspaceTokens returns the input/output token display for a workspace's
// TOKENS column: a dash when never measured, an ellipsis while the first
// measurement is in flight, "err" when tokscale failed, otherwise the compact
// all-time "input/output" totals reported by tokscale. The last-known totals are
// shown even when the container is stopped (tokscale can only run while it is up).
func (m model) workspaceTokens(ws workspace.Summary) string {
	st, ok := m.tokens[ws.Manifest.Name]
	switch {
	case !ok || (!st.loaded && !st.loading):
		return "—"
	case st.loading && !st.loaded:
		return "…"
	case st.err != "":
		return "err"
	default:
		u := st.usage
		return compactCount(u.TotalInput) + "/" + compactCount(u.TotalOutput) + "/" + compactCount(u.TotalCacheRead)
	}
}

// compactCount formats a token count for the narrow TOKENS column: 1234 -> "1.2k",
// 2_500_000 -> "2.5M". Values below 1000 are shown as-is. The ".0" suffix is
// trimmed so e.g. 2000 renders as "2k" rather than "2.0k".
func compactCount(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1_000_000:
		return trimDotZero(fmt.Sprintf("%.1f", float64(n)/1000)) + "k"
	case n < 1_000_000_000:
		return trimDotZero(fmt.Sprintf("%.1f", float64(n)/1_000_000)) + "M"
	default:
		return trimDotZero(fmt.Sprintf("%.1f", float64(n)/1_000_000_000)) + "B"
	}
}

func trimDotZero(s string) string {
	return strings.TrimSuffix(s, ".0")
}

// workspaceAge returns the k9s-style AGE for a workspace: the time elapsed since
// it was created, formatted compactly (e.g. "45s", "3m20s", "2d5h").
func (m model) workspaceAge(ws workspace.Summary) string {
	created := ws.Manifest.CreatedAt
	if created.IsZero() {
		return "—"
	}
	return humanDuration(time.Since(created))
}

// humanDuration formats a duration the way k9s (via kubectl's
// k8s.io/apimachinery/pkg/util/duration.HumanDuration) renders the AGE column,
// scaling the unit and number of components to the magnitude.
func humanDuration(d time.Duration) string {
	if seconds := int(d.Seconds()); seconds < 0 {
		return "0s"
	} else if seconds < 60*2 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := int(d / time.Minute)
	if minutes < 10 {
		s := int(d/time.Second) % 60
		if s == 0 {
			return fmt.Sprintf("%dm", minutes)
		}
		return fmt.Sprintf("%dm%ds", minutes, s)
	} else if minutes < 60*3 {
		return fmt.Sprintf("%dm", minutes)
	}
	hours := int(d / time.Hour)
	if hours < 8 {
		m := int(d/time.Minute) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh%dm", hours, m)
	} else if hours < 48 {
		return fmt.Sprintf("%dh", hours)
	} else if hours < 24*8 {
		h := hours % 24
		if h == 0 {
			return fmt.Sprintf("%dd", hours/24)
		}
		return fmt.Sprintf("%dd%dh", hours/24, h)
	} else if hours < 24*365*2 {
		return fmt.Sprintf("%dd", hours/24)
	} else if hours < 24*365*8 {
		dy := int(d/(time.Hour*24)) % 365
		if dy == 0 {
			return fmt.Sprintf("%dy", hours/24/365)
		}
		return fmt.Sprintf("%dy%dd", hours/24/365, dy)
	}
	return fmt.Sprintf("%dy", int(d/(time.Hour*24))/365)
}

func (m model) isRunning(name string) bool {
	status, ok := m.statuses[name]
	return ok && status.Container == runtime.StatusRunning
}

// statusChanged reports whether a status update changes anything displayed in
// the workspace table. Recency is session-only, so the first observation is
// intentionally not treated as a change.
func statusChanged(previous, next workspace.Status) bool {
	return previous.Container != next.Container ||
		previous.Activity != next.Activity ||
		previous.Pending != next.Pending ||
		previous.Error != next.Error
}

// orderWorkspaces puts the most recently changed workspace first. Workspaces
// without a status change keep the deterministic alphabetical fallback from the
// registry. Selection is restored by workspace name because a status update can
// move the selected row.
func (m *model) orderWorkspaces(selectedName string) {
	sort.SliceStable(m.workspaces, func(i, j int) bool {
		left, leftSeen := m.statusRecency[m.workspaces[i].Manifest.Name]
		right, rightSeen := m.statusRecency[m.workspaces[j].Manifest.Name]
		if leftSeen != rightSeen {
			return leftSeen
		}
		if leftSeen && left != right {
			return left > right
		}

		leftName := m.workspaces[i].Manifest.Name
		rightName := m.workspaces[j].Manifest.Name
		if strings.EqualFold(leftName, rightName) {
			return leftName < rightName
		}
		return strings.ToLower(leftName) < strings.ToLower(rightName)
	})

	if selectedName != "" {
		for i, ws := range m.visibleWorkspaces() {
			if ws.Manifest.Name == selectedName {
				m.workspacePos = i
				return
			}
		}
	}
	m.clampSelection()
}

func (m *model) pruneWorkspaceStatusState() {
	present := make(map[string]bool, len(m.workspaces))
	for _, ws := range m.workspaces {
		present[ws.Manifest.Name] = true
	}
	for name := range m.statusRecency {
		if !present[name] {
			delete(m.statusRecency, name)
		}
	}
	for name := range m.statuses {
		if !present[name] {
			delete(m.statuses, name)
		}
	}
	for name := range m.selectedWorkspaces {
		if !present[name] {
			delete(m.selectedWorkspaces, name)
		}
	}
}

func (m model) visibleWorkspaces() []workspace.Summary {
	if m.filter == "" {
		return m.workspaces
	}

	query := strings.ToLower(m.filter)
	out := make([]workspace.Summary, 0, len(m.workspaces))
	for _, ws := range m.workspaces {
		if strings.Contains(strings.ToLower(ws.Manifest.Name), query) {
			out = append(out, ws)
		}
	}

	return out
}

func (m model) selectedWorkspaceName() string {
	selected, ok := m.selectedWorkspace()
	if !ok {
		return ""
	}

	return selected.Manifest.Name
}

func (m model) selectedWorkspace() (workspace.Summary, bool) {
	visible := m.visibleWorkspaces()
	if len(visible) == 0 || m.workspacePos < 0 || m.workspacePos >= len(visible) {
		return workspace.Summary{}, false
	}

	return visible[m.workspacePos], true
}

// toggleWorkspaceSelection adds or removes the workspace under the cursor from
// the action set. The cursor remains in place so a second Space unselects it.
func (m *model) toggleWorkspaceSelection() {
	selected, ok := m.selectedWorkspace()
	if !ok {
		m.message = "No workspace selected."
		return
	}
	if m.selectedWorkspaces == nil {
		m.selectedWorkspaces = map[string]bool{}
	}
	name := selected.Manifest.Name
	if m.selectedWorkspaces[name] {
		delete(m.selectedWorkspaces, name)
		m.message = "Unselected " + name + "."
		return
	}
	m.selectedWorkspaces[name] = true
	m.message = "Selected " + name + "."
}

// actionTargetWorkspaces uses explicit Space selections when present; otherwise
// it preserves the single-row action behavior.
func (m model) actionTargetWorkspaces() []workspace.Summary {
	if len(m.selectedWorkspaces) == 0 {
		if selected, ok := m.selectedWorkspace(); ok {
			return []workspace.Summary{selected}
		}
		return nil
	}
	targets := make([]workspace.Summary, 0, len(m.selectedWorkspaces))
	for _, ws := range m.workspaces {
		if m.selectedWorkspaces[ws.Manifest.Name] {
			targets = append(targets, ws)
		}
	}
	return targets
}

func (m model) actionTargetLabel(targets []workspace.Summary) string {
	if len(m.selectedWorkspaces) == 0 && len(targets) == 1 {
		return targets[0].Manifest.Name
	}
	return fmt.Sprintf("%d selected workspace%s", len(targets), plural(len(targets), "", "s"))
}

func (m *model) moveWorkspace(delta int) {
	visible := m.visibleWorkspaces()
	if len(visible) == 0 {
		m.workspacePos = 0
		return
	}

	m.workspacePos = clamp(m.workspacePos+delta, 0, len(visible)-1)
}

func (m *model) clampSelection() {
	visible := m.visibleWorkspaces()
	if len(visible) == 0 {
		m.workspacePos = 0
		return
	}

	m.workspacePos = clamp(m.workspacePos, 0, len(visible)-1)
}

// columnWidths splits the available content width across the eight columns,
// keeping STATUS, ACTIVITY, RUNTIME, BASE VER, TOKENS, and AGE fixed and sharing
// the rest between NAME and CONTAINER.
func columnWidths(contentWidth int) []int {
	const gaps = 14 // seven 2-space separators
	avail := contentWidth - gaps
	if avail < 20 {
		avail = 20
	}

	wStatus := 8
	wActivity := 9
	wRuntime := 7
	wVersion := 9
	wTokens := 18
	wAge := 6
	rest := avail - wStatus - wActivity - wRuntime - wVersion - wTokens - wAge
	if rest < 16 {
		rest = 16
	}

	wName := max(8, rest*45/100)
	wContainer := max(8, rest-wName)

	return []int{wName, wStatus, wActivity, wRuntime, wVersion, wTokens, wContainer, wAge}
}

// fit truncates or right-pads s to exactly w display columns.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}

	r := []rune(s)
	if len(r) > w {
		if w == 1 {
			return "…"
		}
		return string(r[:w-1]) + "…"
	}

	return s + strings.Repeat(" ", w-len(r))
}

func wrapText(s string, width int) string {
	if width <= 0 {
		return s
	}

	var lines []string
	for _, raw := range strings.Split(s, "\n") {
		words := strings.Fields(raw)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}

		line := words[0]
		for _, word := range words[1:] {
			if lipgloss.Width(line)+1+lipgloss.Width(word) <= width {
				line += " " + word
				continue
			}
			lines = append(lines, line)
			line = word
		}
		lines = append(lines, line)
	}

	return strings.Join(lines, "\n")
}

func clamp(value, minValue, maxValue int) int {
	if maxValue < minValue {
		return minValue
	}

	if value < minValue {
		return minValue
	}

	if value > maxValue {
		return maxValue
	}

	return value
}

func (m model) loadWorkspaces() tea.Msg {
	workspaces, err := m.registry.List()
	return workspaceListMsg{workspaces: workspaces, err: err}
}

func (m model) loadStatuses() tea.Msg {
	if m.lifecycleErr != "" || len(m.workspaces) == 0 {
		return statusListMsg{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	return statusListMsg{statuses: m.lifecycle.Statuses(ctx, m.workspaces)}
}

func (m model) checkRuntime() tea.Msg {
	driver, err := runtime.NewDriver(m.cfg.Runtime)
	if err != nil {
		return runtimeStatusMsg{name: m.cfg.Runtime, err: err}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	return runtimeStatusMsg{name: driver.Name(), err: driver.Available(ctx)}
}

func (m model) ensureBaseImage() tea.Msg {
	if m.lifecycleErr != "" {
		return baseImageReadyMsg{err: errors.New(m.lifecycleErr)}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	return baseImageReadyMsg{err: m.lifecycle.EnsureBaseImage(ctx)}
}
