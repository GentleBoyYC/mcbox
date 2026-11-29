// Dashboard: the full-screen Bubble Tea app that takes over the terminal once a
// server is deployed (CLAUDE.md §1).
//
// Three rules shape this file, and every function below can be justified by one
// of them:
//
//  1. The update loop never blocks. Docker calls, HTTP calls, archive I/O and
//     file reads all happen inside a tea.Cmd - a function the Bubble Tea runtime
//     executes on its own goroutine - and come back as a tea.Msg. Update only
//     ever moves values around, which is also what makes the model testable
//     without a daemon, a network or a terminal.
//  2. Every subscription is cancellable. The model owns a context.Context and
//     its cancel function; the docker log and stats streams are bound to it, and
//     Close cancels it. Cancelling the context is what unblocks the channel
//     readers, so quitting cannot leave a poller behind.
//  3. State is carried by colour and by glyphs, never by decoration
//     (CLAUDE.md §4.3). The palette and the components all come from theme.go so
//     the dashboard and the wizard cannot drift apart.
//
// The dashboard is a *view* of a deployment: it never decides memory limits,
// port mappings or archive layouts. Those rules live in internal/core and
// internal/infra, and this package must never duplicate them (CLAUDE.md §3).
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// Bound limits and timings. Every one of them exists to stop a hostile or merely
// broken environment (a chatty server, a wedged daemon, a slow mirror) from
// turning the dashboard into a hang or an out-of-memory kill.
const (
	// maxLogLines caps the console ring buffer. A Minecraft server in a restart
	// loop can emit tens of thousands of lines per minute; without a cap the
	// dashboard would grow until the box swaps, which is exactly the failure the
	// appliance exists to avoid.
	maxLogLines = 2000

	// maxLogLineBytes caps one buffered line. Mods and plugins occasionally dump
	// an entire JSON blob on a single line, and retaining a few of those would
	// defeat the ring buffer.
	maxLogLineBytes = 4096

	// dashboardLogTailLines is how much history the console replays on start, so
	// the operator sees the reason a server just restarted instead of an empty
	// pane. It is dashboard-prefixed because wizard.go owns the un-prefixed name
	// for its own startup window.
	dashboardLogTailLines = 200

	// statsInterval is the metrics sampling period of the header bar. One sample
	// per second is what an operator can actually read.
	statsInterval = time.Second

	// statusRefreshInterval is how often the container state is re-inspected.
	// Inspect is two API calls, so this is deliberately slower than the metrics.
	statusRefreshInterval = 2 * time.Second

	// actionTimeout bounds one control action (stop, restart, console command,
	// plugin download) so a wedged daemon surfaces as an error instead of a
	// spinner that spins for ever.
	actionTimeout = 45 * time.Second

	// crashScanTailLines is how much log history the doctor reads when it scans
	// for a crash signature. core.Diagnose scans the whole text, so more is
	// better up to the point where reading it costs a second.
	crashScanTailLines = 500

	// composePreviewLines is how many lines of docker-compose.yml the doctor tab
	// shows. The file is short, but a preview keeps the tab from scrolling.
	composePreviewLines = 14

	// maxDiagnosisEvidence caps the evidence lines rendered per diagnosis. Every
	// diagnosis carries up to five; the panel shows the two most telling ones so
	// the fix stays on screen.
	maxDiagnosisEvidence = 2

	// maxDiagnosisCauseLines caps how much of the explanation is printed. The
	// cause text is deliberately verbose in core; the card shows the opening.
	maxDiagnosisCauseLines = 3

	// pluginSearchLimit is the page size of the plugin browser.
	pluginSearchLimit = 15

	// diagnosisCardWidth is the text width of a rendered diagnosis card.
	diagnosisCardWidth = 74

	// minBodyHeight is the smallest panel height the dashboard will try to draw.
	minBodyHeight = 4

	// noticeTTL is how many status refreshes a transient notice stays on screen
	// before it is dropped, so a stale message does not look current.
	noticeTTL = 40
)

// ErrNoTerminal reports that RunDashboard was asked to start the full-screen
// interface without a terminal to draw on.
//
// It is a sentinel so that the command layer can tell "there is no terminal
// here" (print the CLI's normal non-interactive output instead, exit 0) apart
// from "the dashboard crashed" (exit 1) without matching on error text.
var ErrNoTerminal = errors.New("the dashboard needs an interactive terminal")

// DashboardConfig is everything the dashboard needs to run without a wizard.
//
// Every field is optional: an empty config renders a calm "nothing deployed yet"
// dashboard instead of failing, which is what makes the model constructible in
// tests with no daemon, no network and no deployment.
type DashboardConfig struct {
	// ServerName is the display name shown in the header. Empty renders "mcbox".
	ServerName string
	// ContainerName is the docker container name, e.g. "mcbox-my-server".
	ContainerName string
	// ComposePath is the path of the generated docker-compose.yml. The doctor tab
	// displays it and previews its first lines; it is never parsed here.
	ComposePath string
	// DataDir is the host data directory, i.e. the bind mount that holds ./world
	// and ./plugins.
	DataDir string
	// BackupDir is where world backups live and are created.
	BackupDir string
	// MCVersion filters the plugin browser, e.g. "1.21.4".
	MCVersion string
	// CoreType is the server core ("paper", "purpur" or "vanilla"). It is a plain
	// string so the UI surface does not leak core.CoreType into the command lay
	// layer; pass string(cfg.CoreType).
	CoreType string
	// Address is the "ip:port" players connect to, shown in the header.
	Address string
	// UID and GID are the ownership a restored world and a downloaded plugin are
	// aligned to. Zero means "leave ownership alone".
	UID int
	GID int
	// MirrorURL replaces the Modrinth API host for the plugin browser.
	MirrorURL string
}

// -----------------------------------------------------------------------------
// Log severity and the console ring buffer
// -----------------------------------------------------------------------------

// logSeverity is the classification of one log line. It is a small closed set on
// purpose: the console colours a line to make a crash findable in a wall of text,
// and three buckets is as much as an operator can use.
type logSeverity int

const (
	// logSeverityNormal is ordinary server output.
	logSeverityNormal logSeverity = iota
	// logSeverityWarning is output that announces a degraded server ("WARN").
	logSeverityWarning
	// logSeverityError is output that announces a failure (ERROR, FATAL,
	// Exception, OutOfMemory).
	logSeverityError
)

// logErrorKeywords are the case-insensitive substrings that make a line an
// error. The list is deliberately short and specific: too broad a list turns
// every line crimson and destroys the signal.
var logErrorKeywords = []string{"error", "fatal", "exception", "outofmemory"}

// logWarningKeywords are the case-insensitive substrings that make a line a
// warning.
var logWarningKeywords = []string{"warn"}

// classifyLogLine maps one log line onto a severity.
//
// It is a pure function of the text, which is what makes the console's colouring
// testable without a container: the classification is the interesting part, the
// colour is a table lookup (see logSeverity.style).
func classifyLogLine(text string) logSeverity {
	lower := strings.ToLower(text)
	for _, keyword := range logErrorKeywords {
		if strings.Contains(lower, keyword) {
			return logSeverityError
		}
	}
	for _, keyword := range logWarningKeywords {
		if strings.Contains(lower, keyword) {
			return logSeverityWarning
		}
	}
	return logSeverityNormal
}

// style returns the colour a line of this severity is rendered in.
func (s logSeverity) style() lipgloss.Style {
	switch s {
	case logSeverityError:
		return Theme.Error
	case logSeverityWarning:
		return Theme.Warning
	default:
		return Theme.Body
	}
}

// logEntry is one buffered console line.
type logEntry struct {
	Text     string      // the line as the container printed it, truncated to maxLogLineBytes
	Stream   string      // "stdout", "stderr" or "system"
	Severity logSeverity // classification, computed once on arrival
}

// logRing is a fixed-capacity FIFO of console lines.
//
// It is a genuine ring buffer rather than "append and re-slice": the console
// receives a line at a time from a chatty server, and re-slicing a 2000-element
// slice on every line would copy the whole buffer hundreds of times per second.
// Once the buffer is full the oldest entry is overwritten in place, so memory
// use is flat no matter how long the session runs.
type logRing struct {
	entries []logEntry
	start   int // index of the oldest entry, meaningful only once full
}

// push appends one entry, overwriting the oldest when the ring is full.
func (r *logRing) push(entry logEntry) {
	if len(r.entries) < maxLogLines {
		r.entries = append(r.entries, entry)
		return
	}
	r.entries[r.start] = entry
	r.start = (r.start + 1) % maxLogLines
}

// len reports how many lines are buffered. It never exceeds maxLogLines.
func (r *logRing) len() int { return len(r.entries) }

// capacity reports the fixed capacity of the ring.
func (r *logRing) capacity() int { return maxLogLines }

// slice returns the buffered lines oldest-first.
func (r *logRing) slice() []logEntry {
	if len(r.entries) < maxLogLines {
		out := make([]logEntry, len(r.entries))
		copy(out, r.entries)
		return out
	}
	out := make([]logEntry, 0, maxLogLines)
	out = append(out, r.entries[r.start:]...)
	out = append(out, r.entries[:r.start]...)
	return out
}

// tail returns at most n of the newest lines, oldest-first.
func (r *logRing) tail(n int) []logEntry {
	all := r.slice()
	if n <= 0 || len(all) <= n {
		return all
	}
	return all[len(all)-n:]
}

// clear drops every buffered line while keeping the allocated capacity.
func (r *logRing) clear() {
	r.entries = r.entries[:0]
	r.start = 0
}

// -----------------------------------------------------------------------------
// Tabs
// -----------------------------------------------------------------------------

// dashboardTab identifies one of the four panels. The order is the display order
// and the order of the number keys, so no map is involved anywhere.
type dashboardTab int

const (
	tabConsole dashboardTab = iota
	tabWorlds
	tabPlugins
	tabDoctor
	tabCount
)

// tabTitle returns the label rendered in the tab bar.
func (t dashboardTab) title() string {
	switch t {
	case tabConsole:
		return "Console"
	case tabWorlds:
		return "Worlds & Backups"
	case tabPlugins:
		return "Plugins"
	case tabDoctor:
		return "Doctor & Control"
	default:
		return "?"
	}
}

// keyDigit returns the shortcut digit shown next to the tab title.
func (t dashboardTab) keyDigit() string {
	return fmt.Sprint(int(t) + 1)
}

// next returns the tab after t, wrapping around. It implements Tab.
func (t dashboardTab) next() dashboardTab {
	if t < 0 || t >= tabCount-1 {
		return tabConsole
	}
	return t + 1
}

// prev returns the tab before t, wrapping around. It implements Shift+Tab.
func (t dashboardTab) prev() dashboardTab {
	if t <= tabConsole || t >= tabCount {
		return tabCount - 1
	}
	return t - 1
}

// normalise maps an out-of-range tab onto a valid one, which keeps a zero value
// and a corrupted state renderable.
func (t dashboardTab) normalise() dashboardTab {
	if t < 0 || t >= tabCount {
		return tabConsole
	}
	return t
}

// -----------------------------------------------------------------------------
// Model
// -----------------------------------------------------------------------------

// DashboardModel is the state of the running dashboard.
//
// Update, View and Init have pointer receivers: the model owns Bubbles
// components whose internals (the text input cursor, the spinner tag) contain
// pointers, so copying the model on every message would desynchronise them.
// Update therefore mutates in place and returns itself; that is also what lets
// the tests assert on the model directly.
type DashboardModel struct {
	cfg DashboardConfig

	width  int
	height int

	tab dashboardTab

	// quitting records that the user asked to leave. It is the testable half of
	// "Q and Ctrl+C must quit cleanly": Update sets this flag and returns
	// tea.Quit, so a test can assert the flag *and* run the returned command to
	// see tea.QuitMsg without ever comparing function values.
	quitting bool

	// ctx is the lifetime of every subscription and in-flight action. Close
	// cancels it; the docker log and stats streams are bound to it.
	ctx    context.Context
	cancel context.CancelFunc

	docker    *infra.DockerClient
	dockerErr error // non-nil when the daemon is unreachable: the badge says ERROR

	status   infra.ContainerStatus
	statusOK bool
	stats    infra.ResourceStats
	statsOK  bool

	logs        logRing
	logStream   <-chan infra.LogLine
	logGen      int
	logStreamOn bool

	statsStream <-chan infra.ResourceStats
	statsGen    int

	consoleInput textinput.Model
	consoleFocus bool
	lastCommand  string
	lastReply    string

	backups      []infra.BackupEntry
	backupSel    int
	backupErr    string
	backupActive bool
	backupSpin   spinner.Model
	confirming   bool // a restore is waiting for the inline y/n confirmation

	candidates []infra.CandidateZip
	zipErr     string

	searchInput textinput.Model
	searchFocus bool
	pluginHits  []infra.PluginHit
	pluginSel   int
	pluginState string // "searching", "installing", or an error message

	composeLines []string
	composeErr   string
	diagnoses    []core.Diagnosis
	diagnosing   bool

	notice     string
	noticeErr  bool
	noticeTick int

	lastBackupPath string
	lastPluginPath string
}

// NewDashboard builds the Bubble Tea model from a deployment description.
//
// It performs no I/O beyond constructing the Docker client (which connects to
// nothing), so it is safe to call in a test and safe to call before the terminal
// is known: the daemon probe, the log stream and the metrics stream all start in
// Init. An unreachable daemon is therefore *not* an error here - it surfaces as a
// dockerErr the header renders as an ERROR badge plus a hint, because a
// dashboard that refuses to draw is useless exactly when the operator needs it.
func NewDashboard(cfg DashboardConfig) (*DashboardModel, error) {
	if cfg.UID < 0 || cfg.GID < 0 {
		return nil, fmt.Errorf("starting the dashboard: uid %d and gid %d must not be negative", cfg.UID, cfg.GID)
	}
	if strings.TrimSpace(cfg.ServerName) == "" {
		cfg.ServerName = "mcbox"
	}

	m := &DashboardModel{cfg: cfg, tab: tabConsole}

	m.consoleInput = textinput.New()
	m.consoleInput.Prompt = "> "
	m.consoleInput.Placeholder = "say hello"
	m.consoleInput.PromptStyle = Theme.Accent
	m.consoleInput.TextStyle = Theme.Body
	m.consoleInput.PlaceholderStyle = Theme.Hint
	m.consoleInput.CharLimit = 512

	m.searchInput = textinput.New()
	m.searchInput.Prompt = "? "
	m.searchInput.Placeholder = "search Modrinth for plugins"
	m.searchInput.PromptStyle = Theme.Accent
	m.searchInput.TextStyle = Theme.Body
	m.searchInput.PlaceholderStyle = Theme.Hint
	m.searchInput.CharLimit = 128

	m.backupSpin = spinner.New(
		spinner.WithSpinner(spinner.MiniDot),
		spinner.WithStyle(Theme.Warning),
	)

	m.ctx, m.cancel = context.WithCancel(context.Background())

	client, err := infra.NewDockerClient()
	if err != nil {
		// A client that cannot even be constructed (a malformed DOCKER_HOST, for
		// example) is still a dashboard the operator should see.
		m.dockerErr = err
	} else {
		m.docker = client
	}
	return m, nil
}

// bindContext re-parents the model's lifetime onto ctx. RunDashboard calls it so
// that cancelling the caller's context also stops every subscription.
func (m *DashboardModel) bindContext(parent context.Context) {
	if m.cancel != nil {
		m.cancel()
	}
	if parent == nil {
		parent = context.Background()
	}
	m.ctx, m.cancel = context.WithCancel(parent)
}

// Close releases the docker client and cancels every subscription.
//
// It is idempotent and safe on a model built by NewDashboard that never ran, and
// RunDashboard defers it, so a quit - clean, signalled or panicking - leaves
// neither a stream goroutine nor a socket behind.
func (m *DashboardModel) Close() error {
	if m == nil {
		return nil
	}
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	if m.docker != nil {
		err := m.docker.Close()
		m.docker = nil
		return err
	}
	return nil
}

// -----------------------------------------------------------------------------
// Messages: the only way I/O reports back into the update loop
// -----------------------------------------------------------------------------

type (
	// dockerProbeMsg is the result of the daemon reachability probe.
	dockerProbeMsg struct{ err error }
	// containerStatusMsg carries one Inspect result.
	containerStatusMsg struct {
		status infra.ContainerStatus
		err    error
	}
	// statsStartedMsg carries the metrics subscription channels.
	statsStartedMsg struct {
		samples <-chan infra.ResourceStats
		gen     int
	}
	// statsSampleMsg is one live metrics sample.
	statsSampleMsg struct {
		sample infra.ResourceStats
		gen    int
	}
	// statsClosedMsg reports that the metrics stream ended.
	statsClosedMsg struct{ gen int }
	// logsStartedMsg carries the log subscription channels.
	logsStartedMsg struct {
		lines <-chan infra.LogLine
		gen   int
	}
	// logLineMsg is one line of container output.
	logLineMsg struct {
		line infra.LogLine
		gen  int
	}
	// logClosedMsg reports that the log stream ended.
	logClosedMsg struct {
		gen int
		err error
	}
	// statusTickMsg asks for a container status refresh.
	statusTickMsg struct{}
	// commandSentMsg is the reply to a console command.
	commandSentMsg struct {
		command string
		reply   string
		err     error
	}
	// controlDoneMsg is the result of a stop or a restart.
	controlDoneMsg struct {
		action string
		err    error
	}
	// backupsListedMsg carries the backup directory scan.
	backupsListedMsg struct {
		entries []infra.BackupEntry
		err     error
	}
	// backupCreatedMsg is the result of a background backup.
	backupCreatedMsg struct {
		entry infra.BackupEntry
		err   error
	}
	// restoreDoneMsg is the result of a background restore.
	restoreDoneMsg struct{ err error }
	// zipsListedMsg carries the world zip import candidates.
	zipsListedMsg struct {
		candidates []infra.CandidateZip
		err        error
	}
	// pluginsFoundMsg is the result of a Modrinth search.
	pluginsFoundMsg struct {
		query string
		hits  []infra.PluginHit
		err   error
	}
	// pluginInstalledMsg is the result of a plugin download.
	pluginInstalledMsg struct {
		title  string
		result infra.DownloadResult
		err    error
	}
	// composePreviewMsg carries the first lines of docker-compose.yml.
	composePreviewMsg struct {
		lines []string
		err   error
	}
	// diagnosisMsg carries a crash scan result.
	diagnosisMsg struct {
		diagnoses []core.Diagnosis
		err       error
	}
)

// -----------------------------------------------------------------------------
// Init
// -----------------------------------------------------------------------------

// Init starts every subscription the dashboard needs: the daemon probe, the
// status refresh timer, the log stream and the metrics stream.
//
// Nothing here blocks: each function returns a tea.Cmd that the runtime executes
// on its own goroutine.
func (m *DashboardModel) Init() tea.Cmd {
	cmds := []tea.Cmd{
		probeDockerCmd(m.ctx),
		statusTickCmd(),
		listBackupsCmd(m.cfg.BackupDir),
		listZipsCmd(m.cfg.DataDir),
		readComposePreviewCmd(m.cfg.ComposePath),
	}
	if m.docker != nil {
		m.logGen++
		m.statsGen++
		cmds = append(cmds,
			startLogStreamCmd(m.ctx, m.docker, m.cfg.ContainerName, dashboardLogTailLines, m.logGen),
			startStatsStreamCmd(m.ctx, m.docker, m.cfg.ContainerName, m.statsGen),
		)
	}
	return tea.Batch(cmds...)
}

// -----------------------------------------------------------------------------
// Update
// -----------------------------------------------------------------------------

// Update applies one message to the model.
//
// Every branch is a pure state transition: the function decides *what should
// happen* and returns the command that does it, so no branch ever waits on a
// socket, a file or a timer. Quitting is expressed as (quitting = true,
// tea.Quit), which is what makes the exit path assertable in a test.
func (m *DashboardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampSelections()
		return m, nil

	case tea.KeyMsg:
		return m, m.handleKey(msg)

	case dockerProbeMsg:
		m.dockerErr = msg.err
		return m, nil

	case containerStatusMsg:
		if msg.err != nil {
			m.dockerErr = msg.err
		} else {
			m.dockerErr = nil
			m.status = msg.status
			m.statusOK = true
		}
		return m, nil

	case statusTickMsg:
		if m.quitting {
			return m, nil
		}
		cmds := []tea.Cmd{statusTickCmd()}
		if m.docker != nil {
			cmds = append(cmds, inspectContainerCmd(m.ctx, m.docker, m.cfg.ContainerName))
		}
		if m.notice != "" {
			m.noticeTick++
			if m.noticeTick >= noticeTTL {
				m.notice, m.noticeErr, m.noticeTick = "", false, 0
			}
		}
		return m, tea.Batch(cmds...)

	case statsStartedMsg:
		if msg.gen != m.statsGen {
			return m, nil
		}
		m.statsStream = msg.samples
		return m, waitForStatsCmd(msg.samples, msg.gen)

	case statsSampleMsg:
		if msg.gen != m.statsGen {
			return m, nil
		}
		m.stats = msg.sample
		m.statsOK = true
		return m, waitForStatsCmd(m.statsStream, msg.gen)

	case statsClosedMsg:
		if msg.gen == m.statsGen {
			m.statsOK = false
		}
		return m, nil

	case logsStartedMsg:
		if msg.gen != m.logGen {
			return m, nil
		}
		m.logStream = msg.lines
		m.logStreamOn = true
		return m, waitForLogLineCmd(msg.lines, msg.gen)

	case logLineMsg:
		if msg.gen != m.logGen {
			return m, nil
		}
		m.appendLogLine(msg.line)
		return m, waitForLogLineCmd(m.logStream, msg.gen)

	case logClosedMsg:
		if msg.gen != m.logGen {
			return m, nil
		}
		m.logStreamOn = false
		if msg.err != nil {
			m.setNotice("console stream ended: "+msg.err.Error(), true)
			m.appendLogLine(infra.LogLine{Stream: "system", Text: "log stream ended: " + msg.err.Error()})
		}
		return m, nil

	case commandSentMsg:
		m.lastCommand = msg.command
		if msg.err != nil {
			m.lastReply = msg.err.Error()
			m.setNotice("console command failed: "+msg.err.Error(), true)
		} else {
			m.lastReply = msg.reply
		}
		m.appendLogLine(infra.LogLine{Stream: "system", Text: "> " + msg.command})
		if msg.reply != "" {
			m.appendLogLine(infra.LogLine{Stream: "system", Text: msg.reply})
		}
		return m, nil

	case controlDoneMsg:
		if msg.err != nil {
			m.setNotice(msg.action+" failed: "+msg.err.Error(), true)
		} else {
			m.setNotice(msg.action+" requested", false)
		}
		return m, inspectContainerCmd(m.ctx, m.docker, m.cfg.ContainerName)

	case backupsListedMsg:
		if msg.err != nil {
			m.backupErr = msg.err.Error()
			return m, nil
		}
		m.backupErr = ""
		m.backups = msg.entries
		m.clampSelections()
		return m, nil

	case backupCreatedMsg:
		m.backupActive = false
		if msg.err != nil {
			m.setNotice("backup failed: "+msg.err.Error(), true)
		} else {
			m.lastBackupPath = msg.entry.Path
			m.setNotice(fmt.Sprintf("backup written: %s (%s)", filepath.Base(msg.entry.Path), formatBytes(msg.entry.SizeBytes)), false)
		}
		return m, listBackupsCmd(m.cfg.BackupDir)

	case restoreDoneMsg:
		if msg.err != nil {
			m.setNotice("restore failed: "+msg.err.Error(), true)
		} else {
			m.setNotice("world restored; restart the server to load it", false)
		}
		return m, listBackupsCmd(m.cfg.BackupDir)

	case zipsListedMsg:
		if msg.err != nil {
			m.zipErr = msg.err.Error()
			return m, nil
		}
		m.zipErr = ""
		m.candidates = msg.candidates
		return m, nil

	case pluginsFoundMsg:
		if msg.err != nil {
			m.pluginState = msg.err.Error()
			m.pluginHits = nil
			m.pluginSel = 0
			return m, nil
		}
		m.pluginState = ""
		m.pluginHits = msg.hits
		m.pluginSel = 0
		if len(msg.hits) == 0 {
			m.pluginState = fmt.Sprintf("no plugins matched %q", msg.query)
		}
		return m, nil

	case pluginInstalledMsg:
		if msg.err != nil {
			m.pluginState = msg.err.Error()
			m.setNotice("plugin install failed: "+msg.err.Error(), true)
		} else {
			m.pluginState = ""
			m.lastPluginPath = msg.result.Path
			m.setNotice(fmt.Sprintf("installed %s (%s) - restart the server to load it", msg.result.Filename, formatBytes(msg.result.Bytes)), false)
		}
		return m, nil

	case composePreviewMsg:
		if msg.err != nil {
			m.composeErr = msg.err.Error()
			m.composeLines = nil
			return m, nil
		}
		m.composeErr = ""
		m.composeLines = msg.lines
		return m, nil

	case diagnosisMsg:
		m.diagnosing = false
		if msg.err != nil {
			m.setNotice("crash scan failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.diagnoses = msg.diagnoses
		if len(msg.diagnoses) == 0 {
			m.setNotice("crash scan found nothing to report", false)
		} else {
			m.setNotice(fmt.Sprintf("crash scan: %d diagnosis/diagnoses", len(msg.diagnoses)), false)
		}
		return m, nil
	}

	// Transient widgets: the text input cursor blink and the backup spinner tick
	// on their own. They are forwarded only while they are actually running, so
	// a finished widget cannot keep re-arming its timer for ever.
	if m.backupActive {
		var cmd tea.Cmd
		m.backupSpin, cmd = m.backupSpin.Update(msg)
		return m, cmd
	}
	if m.consoleFocus && m.tab == tabConsole {
		var cmd tea.Cmd
		m.consoleInput, cmd = m.consoleInput.Update(msg)
		return m, cmd
	}
	if m.searchFocus && m.tab == tabPlugins {
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(msg)
		return m, cmd
	}
	return m, nil
}

// setNotice shows a one-line message above the key bar. isErr marks it as a
// failure, which is the only thing its colour conveys.
func (m *DashboardModel) setNotice(text string, isErr bool) {
	m.notice = text
	m.noticeErr = isErr
	m.noticeTick = 0
}

// appendLogLine buffers one console line, truncated and classified on arrival so
// that rendering never re-scans the text.
func (m *DashboardModel) appendLogLine(line infra.LogLine) {
	text := truncateLine(line.Text, maxLogLineBytes)
	m.logs.push(logEntry{
		Text:     text,
		Stream:   line.Stream,
		Severity: classifyLogLine(text),
	})
}

// clampSelections keeps both list cursors inside their lists. It runs on every
// list change and on resize, so no code path can index out of range.
func (m *DashboardModel) clampSelections() {
	switch {
	case len(m.backups) == 0:
		m.backupSel = 0
	case m.backupSel >= len(m.backups):
		m.backupSel = len(m.backups) - 1
	case m.backupSel < 0:
		m.backupSel = 0
	}
	switch {
	case len(m.pluginHits) == 0:
		m.pluginSel = 0
	case m.pluginSel >= len(m.pluginHits):
		m.pluginSel = len(m.pluginHits) - 1
	case m.pluginSel < 0:
		m.pluginSel = 0
	}
}

// -----------------------------------------------------------------------------
// Key handling
// -----------------------------------------------------------------------------

// handleKey routes one key press and returns whatever the press started.
//
// The order matters. Ctrl+C is checked first and always quits, even while a text
// field owns the keyboard: it is the documented "get me out of here" key and
// swallowing it would trap an operator inside an SSH session (CLAUDE.md §4.3).
// Then the field-local keys (Esc, Enter). Only then do single-letter shortcuts
// run, and only when nothing is being typed - otherwise a console command such
// as "quests" would quit the dashboard on its first keystroke. Finally printable
// runes go to the focused field, and navigation keys to the active panel.
func (m *DashboardModel) handleKey(msg tea.KeyMsg) tea.Cmd {
	if m.quitting {
		return nil
	}
	if msg.Type == tea.KeyCtrlC {
		return m.quit()
	}

	typing := m.consoleFocus || m.searchFocus

	if typing {
		switch msg.Type {
		case tea.KeyEsc:
			m.blurInputs()
			return nil
		case tea.KeyEnter:
			cmd := m.submitFocusedInput()
			m.blurInputs()
			return cmd
		}
	}

	// Tab and Shift+Tab always switch panels, even mid-typing: they are
	// navigation, not text, and a user who wants to move on should not have to
	// press Esc first.
	switch msg.Type {
	case tea.KeyTab:
		m.blurInputs()
		return m.switchTab(m.tab.next())
	case tea.KeyShiftTab:
		m.blurInputs()
		return m.switchTab(m.tab.prev())
	}

	// Single-key shortcuts belong to the dashboard only when no field has focus.
	if !typing && msg.Type == tea.KeyRunes && len(msg.Runes) == 1 {
		// [Q] outranks everything, including a pending confirmation: the operator
		// must never be trapped by a prompt they no longer want to answer.
		if msg.Runes[0] == 'q' || msg.Runes[0] == 'Q' {
			return m.quit()
		}
		// A pending destructive confirmation owns the keyboard while it is up. It
		// is routed before the global shortcuts so that 'y'/'n' answer the prompt
		// instead of starting a backup or being ignored.
		if m.confirming && m.tab == tabWorlds {
			return m.handleWorldsKey(msg)
		}
		return m.handleShortcut(msg.Runes[0])
	}

	if typing {
		return m.updateFocusedInput(msg)
	}
	// A panel may need to intercept navigation keys (the Restore prompt is modal),
	// so the panel gets them first; whatever it does not consume falls through to
	// the per-tab shortcuts.
	if cmd := m.handleModalKey(msg); cmd != nil {
		return cmd
	}
	return m.handleTabKey(msg)
}

// handleModalKey gives a panel the chance to own a key press before the general
// shortcuts do. It reports a non-nil command only when the panel acted, and it
// terminates the key for the caller: the returned command is the whole result.
//
// The Restore confirmation is the only modal today, but the shape is what matters:
// a destructive prompt must be able to take Enter, Esc and the y/n runes away from
// the rest of the dashboard.
func (m *DashboardModel) handleModalKey(msg tea.KeyMsg) tea.Cmd {
	if !m.confirming || m.tab != tabWorlds {
		return nil
	}
	if msg.Type == tea.KeyRunes || msg.Type == tea.KeyEsc || msg.Type == tea.KeyEnter {
		return m.handleWorldsKey(msg)
	}
	return nil
}

// handleShortcut applies one global shortcut and returns the command it starts.
func (m *DashboardModel) handleShortcut(r rune) tea.Cmd {
	switch r {
	case 'q', 'Q':
		return m.quit()
	case '1', '2', '3', '4':
		return m.switchTab(dashboardTab(r - '1'))
	case 'r', 'R':
		return m.startRestart()
	case 's', 'S':
		return m.startStop()
	case 'b', 'B':
		return m.startBackup()
	}
	return nil
}

// quit marks the model as quitting and returns tea.Quit.
//
// The flag and the command are two halves of the same statement, which is what
// makes the exit path testable: a test asserts m.quitting is true *and* invokes
// the returned command to observe tea.QuitMsg, without ever comparing function
// values (which is not meaningful in Go anyway).
func (m *DashboardModel) quit() tea.Cmd {
	m.quitting = true
	m.blurInputs()
	return tea.Quit
}

// switchTab activates a panel, dropping any half-typed input first so a stale
// confirmation prompt cannot fire on a later keystroke.
func (m *DashboardModel) switchTab(tab dashboardTab) tea.Cmd {
	m.tab = tab.normalise()
	m.confirming = false
	m.blurInputs()
	return m.afterTabChange()
}

// afterTabChange lazy-loads what the newly visible panel needs.
//
// It deliberately does NOT focus a text field: auto-focusing the plugin search box
// would make the panel swallow the number keys and [Q] the moment it is opened,
// which breaks both the tab bar and the way out (CLAUDE.md §4.3). Every panel
// enters in shortcut mode, and the operator opts into typing with Enter or ['/'].
func (m *DashboardModel) afterTabChange() tea.Cmd {
	switch m.tab {
	case tabWorlds:
		return listBackupsCmd(m.cfg.BackupDir)
	case tabDoctor:
		return readComposePreviewCmd(m.cfg.ComposePath)
	}
	return nil
}

// blurInputs drops keyboard focus from both text fields.
func (m *DashboardModel) blurInputs() {
	if m.consoleFocus {
		m.consoleInput.Blur()
		m.consoleFocus = false
	}
	if m.searchFocus {
		m.searchInput.Blur()
		m.searchFocus = false
	}
}

// updateFocusedInput forwards one message to the focused text field.
func (m *DashboardModel) updateFocusedInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch {
	case m.consoleFocus && m.tab == tabConsole:
		m.consoleInput, cmd = m.consoleInput.Update(msg)
	case m.searchFocus && m.tab == tabPlugins:
		m.searchInput, cmd = m.searchInput.Update(msg)
	}
	return cmd
}

// submitFocusedInput runs the command or search the focused field holds.
func (m *DashboardModel) submitFocusedInput() tea.Cmd {
	if m.consoleFocus && m.tab == tabConsole {
		command := strings.TrimSpace(m.consoleInput.Value())
		m.consoleInput.Reset()
		if command == "" {
			return nil
		}
		if m.docker == nil {
			m.setNotice("no docker client: cannot send console commands", true)
			return nil
		}
		return sendCommandCmd(m.ctx, m.docker, m.cfg.ContainerName, command)
	}
	if m.searchFocus && m.tab == tabPlugins {
		query := strings.TrimSpace(m.searchInput.Value())
		m.pluginState = "searching..."
		return searchPluginsCmd(m.ctx, m.cfg, query)
	}
	return nil
}

// handleTabKey applies the keys that only make sense inside one panel.
func (m *DashboardModel) handleTabKey(msg tea.KeyMsg) tea.Cmd {
	switch m.tab {
	case tabConsole:
		switch msg.Type {
		case tea.KeyEnter:
			m.consoleFocus = true
			return m.consoleInput.Focus()
		case tea.KeyRunes:
			if len(msg.Runes) == 1 && msg.Runes[0] == '/' {
				m.consoleFocus = true
				return m.consoleInput.Focus()
			}
		}
	case tabWorlds:
		return m.handleWorldsKey(msg)
	case tabPlugins:
		return m.handlePluginsKey(msg)
	case tabDoctor:
		return m.handleDoctorKey(msg)
	}
	return nil
}

// handleWorldsKey moves the backup cursor, asks for confirmation and restores.
func (m *DashboardModel) handleWorldsKey(msg tea.KeyMsg) tea.Cmd {
	// The confirmation prompt owns the keyboard while it is up: a destructive
	// restore must never be one keystroke away from a different action.
	if m.confirming {
		switch msg.Type {
		case tea.KeyRunes:
			if len(msg.Runes) == 1 {
				switch msg.Runes[0] {
				case 'y', 'Y':
					m.confirming = false
					return m.restoreSelected()
				case 'n', 'N':
					m.confirming = false
					m.setNotice("restore cancelled", false)
				}
			}
			return nil
		case tea.KeyEsc:
			m.confirming = false
			m.setNotice("restore cancelled", false)
			return nil
		}
		return nil
	}

	switch msg.Type {
	case tea.KeyUp:
		m.backupSel--
		m.clampSelections()
	case tea.KeyDown:
		m.backupSel++
		m.clampSelections()
	case tea.KeyEnter:
		if len(m.backups) == 0 {
			m.setNotice("no backups to restore yet - press [B] to create one", true)
			return nil
		}
		m.confirming = true
	case tea.KeyRunes:
		if len(msg.Runes) == 1 && (msg.Runes[0] == 'r' || msg.Runes[0] == 'R') {
			return listBackupsCmd(m.cfg.BackupDir)
		}
	}
	return nil
}

// handlePluginsKey focuses the search field, moves the cursor and downloads.
func (m *DashboardModel) handlePluginsKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.Type {
	case tea.KeyEnter:
		// From the list, Enter installs; the search box is opened with '/' or by
		// opening the tab with no results yet.
		return m.installSelectedPlugin()
	case tea.KeyUp:
		m.pluginSel--
		m.clampSelections()
	case tea.KeyDown:
		m.pluginSel++
		m.clampSelections()
	case tea.KeyRunes:
		if len(msg.Runes) == 1 && msg.Runes[0] == '/' {
			m.searchFocus = true
			return m.searchInput.Focus()
		}
	}
	return nil
}

// handleDoctorKey runs the crash scan and re-reads the compose preview.
func (m *DashboardModel) handleDoctorKey(msg tea.KeyMsg) tea.Cmd {
	if msg.Type != tea.KeyRunes || len(msg.Runes) != 1 {
		return nil
	}
	switch msg.Runes[0] {
	case 'c', 'C':
		if m.diagnosing {
			return nil
		}
		m.diagnosing = true
		return scanCrashCmd(m.ctx, m.cfg, m.status)
	case 'e', 'E':
		return readComposePreviewCmd(m.cfg.ComposePath)
	}
	return nil
}

// startBackup launches a world backup in the background.
func (m *DashboardModel) startBackup() tea.Cmd {
	if m.backupActive {
		return nil
	}
	if strings.TrimSpace(m.cfg.BackupDir) == "" {
		m.setNotice("no backup directory configured", true)
		return nil
	}
	if strings.TrimSpace(m.cfg.DataDir) == "" {
		m.setNotice("no data directory configured, so there is no world to back up", true)
		return nil
	}
	m.backupActive = true
	m.setNotice("creating world backup...", false)
	return tea.Batch(createBackupCmd(m.ctx, m.cfg), m.backupSpin.Tick)
}

// startStop stops the container gracefully in the background.
func (m *DashboardModel) startStop() tea.Cmd {
	if m.docker == nil {
		m.setNotice("no docker client: cannot stop the server", true)
		return nil
	}
	m.setNotice("stopping the server (it saves the world first)...", false)
	return stopContainerCmd(m.ctx, m.docker, m.cfg.ContainerName)
}

// startRestart restarts the container in the background.
func (m *DashboardModel) startRestart() tea.Cmd {
	if m.docker == nil {
		m.setNotice("no docker client: cannot restart the server", true)
		return nil
	}
	m.setNotice("restarting the server...", false)
	return restartContainerCmd(m.ctx, m.docker, m.cfg.ContainerName)
}

// restoreSelected restores the highlighted backup after confirmation.
func (m *DashboardModel) restoreSelected() tea.Cmd {
	if len(m.backups) == 0 {
		return nil
	}
	if strings.TrimSpace(m.cfg.DataDir) == "" {
		m.setNotice("no data directory configured, so there is nowhere to restore into", true)
		return nil
	}
	entry := m.backups[m.clampRestoreIndex()]
	m.setNotice("restoring "+filepath.Base(entry.Path)+"...", false)
	return restoreBackupCmd(m.ctx, m.cfg, entry.Path)
}

// clampRestoreIndex returns the backup index a restore would act on.
func (m *DashboardModel) clampRestoreIndex() int {
	if m.backupSel < 0 {
		return 0
	}
	if m.backupSel >= len(m.backups) {
		return len(m.backups) - 1
	}
	return m.backupSel
}

// installSelectedPlugin downloads the highlighted search result.
func (m *DashboardModel) installSelectedPlugin() tea.Cmd {
	if len(m.pluginHits) == 0 {
		m.searchFocus = true
		return m.searchInput.Focus()
	}
	if strings.TrimSpace(m.cfg.DataDir) == "" {
		m.setNotice("no data directory configured, so there is no plugins directory", true)
		return nil
	}
	hit := m.pluginHits[m.clampPluginIndex()]
	reference := hit.ProjectID
	if strings.TrimSpace(reference) == "" {
		reference = hit.Slug
	}
	if strings.TrimSpace(reference) == "" {
		m.setNotice("this search result has no project id to download", true)
		return nil
	}
	m.pluginState = "installing " + hit.Title + "..."
	return installPluginCmd(m.ctx, m.cfg, reference, hit.Title)
}

// clampPluginIndex returns the current selection, clamped to the list.
func (m *DashboardModel) clampPluginIndex() int {
	if m.pluginSel < 0 {
		return 0
	}
	if m.pluginSel >= len(m.pluginHits) {
		return len(m.pluginHits) - 1
	}
	return m.pluginSel
}

// badgeKind maps the container state onto the badge the header shows.
func (m *DashboardModel) badgeKind() BadgeKind {
	if m.dockerErr != nil {
		return BadgeError
	}
	if !m.statusOK {
		return BadgeUnknown
	}
	switch m.status.State {
	case infra.ContainerStateRunning:
		return BadgeRunning
	case infra.ContainerStateRestarting, infra.ContainerStateCreated:
		return BadgeStarting
	case infra.ContainerStateExited, infra.ContainerStatePaused, infra.ContainerStateNotFound:
		return BadgeStopped
	case infra.ContainerStateDead:
		return BadgeError
	default:
		return BadgeUnknown
	}
}

// -----------------------------------------------------------------------------
// View
// -----------------------------------------------------------------------------

// View renders the whole screen.
//
// It is a pure function of the model: no file is read, no socket is polled and
// no clock is consulted for layout, which is what lets the tests render at any
// size without a terminal.
//
// Below the minimum size the dashboard renders a single calm card instead of the
// normal layout. Drawing a header, a tab bar and four panels into 40 columns
// would shear every border and wrap every label, so the honest answer is
// "resize": that is a state the operator can act on, where a truncated layout is
// a state they have to decode (CLAUDE.md §4.3).
func (m *DashboardModel) View() string {
	if m.width < MinDashboardWidth || m.height < MinDashboardHeight {
		return m.viewTooSmall()
	}

	headerLine := m.viewStatusBar()
	tabLines := packSegments(m.width, m.tabSegments())
	keyLines := packSegments(m.width, m.keyBarSegments())

	var noticeLines []string
	if m.notice != "" {
		noticeLines = []string{fitWidth(m.viewNotice(), m.width)}
	}

	// Chrome first, then the panel gets the remainder. Computing the panel height
	// as a subtraction (rather than letting the panel return whatever it likes) is
	// what keeps the header and key bar pinned: a chatty server used to generate
	// enough log rows to push both off the top and bottom of the screen.
	chrome := headerChromeHeight(m.width, len(tabLines), len(keyLines)) + len(noticeLines)
	bodyHeight := viewportHeight(m.height, chrome)

	lines := make([]string, 0, m.height)
	lines = append(lines, headerLine)
	lines = append(lines, Rule(m.width))
	lines = append(lines, tabLines...)
	lines = append(lines, strings.Split(m.viewBody(bodyHeight), "\n")...)
	lines = append(lines, Rule(m.width))
	if len(noticeLines) > 0 {
		lines = append(lines, noticeLines...)
	}
	lines = append(lines, keyLines...)

	return clampLines(strings.Join(lines, "\n"), m.height)
}

// cardOverhead is the horizontal space Card spends on its border and padding:
// one border cell plus ContentPadding on each side.
const cardOverhead = 2 + 2*ContentPadding

// minCardTextWidth is the narrowest text column that still reads as prose. Below
// it the too-small notice is printed as plain lines instead of inside a card,
// because a one-word-per-line bordered box is itself a sheared layout.
const minCardTextWidth = 24

// viewTooSmall renders the "terminal too small" notice, which is the only thing
// the dashboard says when it cannot lay itself out.
//
// The card is fitted to the terminal it is being shown in: rendering a bordered
// box that is wider than the window would reproduce the shearing this branch
// exists to avoid.
func (m *DashboardModel) viewTooSmall() string {
	want := fmt.Sprintf("%d x %d", MinDashboardWidth, MinDashboardHeight)
	have := fmt.Sprintf("%d x %d", m.width, m.height)
	if m.width <= 0 && m.height <= 0 {
		have = "unknown"
	}

	lines := []string{
		"The dashboard needs at least " + want + " cells (columns x rows).",
		"This terminal reports " + have + ".",
		"",
		"Resize the window, or press [Q] Exit to Shell to leave.",
	}

	// How much room is there for text? Unknown sizes get a comfortable default.
	textWidth := diagnosisCardWidth
	if m.width > 0 {
		textWidth = m.width - cardOverhead
	}

	var notice string
	if textWidth >= minCardTextWidth {
		wrapped := make([]string, 0, len(lines))
		for _, line := range lines {
			wrapped = append(wrapped, wrapText(line, textWidth))
		}
		body := Theme.Body.Render(strings.Join(wrapped, "\n"))
		// The [Q] hint is the one thing that must stay actionable, so it is
		// rendered through KeyHint rather than as literal text.
		body = strings.Replace(body, "[Q] Exit to Shell", KeyHint("Q", "Exit to Shell"), 1)
		notice = Card("Terminal too small", body)
	} else {
		// Too narrow even for a bordered box: plain lines, with the way out
		// placed before the prose so that a very short terminal still shows it -
		// the explanation is nice to have, the exit is not optional.
		plain := []string{
			Theme.Title.Render("Terminal too small"),
			KeyHint("Q", "Exit to Shell"),
			"",
		}
		for _, line := range lines {
			if line == "" {
				continue
			}
			plain = append(plain, Theme.Body.Render(fitWidth(line, max(1, m.width))))
		}
		notice = clampLines(strings.Join(plain, "\n"), max(1, m.height))
	}

	if m.width > 0 && m.height > 0 {
		return fitWidth(lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, notice), m.width)
	}
	return notice
}

// viewStatusBar renders the top bar: identity, state, and live metrics.
func (m *DashboardModel) viewStatusBar() string {
	left := Theme.Title.Render(m.cfg.ServerName)
	if address := strings.TrimSpace(m.cfg.Address); address != "" {
		left += "  " + Theme.Subtitle.Render(GlyphDot+" "+address)
	} else {
		left += "  " + Theme.Hint.Render(GlyphDot+" address unknown")
	}
	left += "  " + RenderBadge(m.badgeKind())

	if m.dockerErr != nil {
		left += " " + Theme.Error.Render(GlyphCross+" docker daemon unreachable")
	}

	// The header is exactly one row at every width the dashboard renders in. The
	// metrics block is given whatever room is left and picks its own density; if
	// that is nothing, the identity is truncated instead of wrapping, because a
	// wrapped header pushes the panels down and the total height no longer fits.
	leftWidth := lipgloss.Width(left)
	budget := m.width - leftWidth - 2 // two spaces of separation
	if budget < 0 {
		budget = 0
	}
	metrics := m.viewMetrics(budget)

	if budget == 0 {
		return fitLineWidth(truncateToWidth(left, m.width), m.width)
	}
	gap := budget - lipgloss.Width(metrics)
	if gap < 0 {
		gap = 0
	}
	return fitLineWidth(left+strings.Repeat(" ", gap)+metrics, m.width)
}

// viewMetrics renders CPU and memory, the two figures an operator watches.
//
// The rendering degrades with the space actually available rather than assuming a
// wide terminal. A cloud VM is often driven through a phone SSH client or an
// 80-column tmux pane, and "mem ████░░ 98% 3074 / 3139 MB" needs 40+ cells on its
// own — which is how the trailing `B` used to end up on a second line and shear
// the whole header.
func (m *DashboardModel) viewMetrics(budget int) string {
	mode := chooseHeaderMode(budget)

	if !m.statsOK {
		hint := "waiting for the first sample"
		if mode == HeaderModeMinimal {
			return Theme.Hint.Render("cpu " + GlyphDot + " mem")
		}
		return Theme.Hint.Render("cpu " + GlyphDot + " mem " + GlyphDot + " " + hint)
	}

	cpu := Theme.Subtitle.Render("cpu ") + Theme.Body.Render(fmt.Sprintf("%.1f%%", m.stats.CPUPercent))
	if mode == HeaderModeMinimal {
		return cpu
	}

	pair := formatMemoryPair(m.stats.MemoryUsedMB, m.stats.MemoryLimitMB, mode)
	mem := Theme.Subtitle.Render("mem ")
	if mode == HeaderModeFull {
		// The bar costs real width; the compact mode drops it and keeps the
		// numbers, which are the part an operator acts on.
		mem += ProgressBar(m.stats.MemoryPercent, ProgressBarWidth/2) + " "
	}
	mem += Theme.Body.Render(pair)

	return cpu + Theme.Hint.Render("  "+GlyphDivider+"  ") + mem
}

// viewNotice renders the transient status line above the key bar.
func (m *DashboardModel) viewNotice() string {
	style := Theme.Success
	glyph := GlyphCheck
	if m.noticeErr {
		style = Theme.Error
		glyph = GlyphCross
	}
	return style.Render(glyph + " " + m.notice)
}

// tabSegments returns the tab bar as atomic, already-styled labels.
func (m *DashboardModel) tabSegments() []string {
	segments := make([]string, 0, tabCount)
	for tab := dashboardTab(0); tab < tabCount; tab++ {
		label := "[" + tab.keyDigit() + "] " + tab.title()
		if tab == m.tab {
			segments = append(segments, Theme.Focus.Render(label))
			continue
		}
		segments = append(segments, Theme.Subtitle.Render(label))
	}
	return segments
}

// keyBarSegments returns the always-visible keybinding bar.
//
// CLAUDE.md §4.3 makes this bar a hard requirement, so it is built from the
// shared KeyHint component and never omitted - not on an error and not on a
// too-small terminal (where the notice itself offers [Q]).
//
// The wording is English to match the rest of the interface: a bar that mixes
// "Restart" with a translated label reads as unfinished, and this is an
// English-facing open-source tool.
func (m *DashboardModel) keyBarSegments() []string {
	return []string{
		KeyHint("1-4", "Tabs"),
		KeyHint("R", "Restart"),
		KeyHint("S", "Stop"),
		KeyHint("B", "Backup"),
		KeyHint("Q", "Exit to Shell"),
	}
}

// viewBody renders the active panel into exactly height lines.
//
// "Exactly" is load-bearing. A panel that returns fewer lines than it was given
// makes the rule and key bar below it drift upwards, so the footer is no longer
// pinned to the bottom of the screen — which is the second half of the reported
// layout bug. The console panel pads itself (it anchors log output to the bottom),
// but the list panels naturally return only as many rows as they have content, so
// the padding happens here for every panel uniformly.
func (m *DashboardModel) viewBody(height int) string {
	if height <= 0 {
		return ""
	}

	var body string
	switch m.tab {
	case tabConsole:
		body = m.viewConsole(height)
	case tabWorlds:
		body = m.viewWorlds(height)
	case tabPlugins:
		body = m.viewPlugins(height)
	case tabDoctor:
		body = m.viewDoctor(height)
	default:
		body = Theme.Hint.Render("unknown panel")
	}

	// Truncate first (a panel may overshoot), then pad to exactly height.
	lines := strings.Split(clampLines(body, height), "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// -----------------------------------------------------------------------------
// View: Console
// -----------------------------------------------------------------------------

// viewConsole renders the tail of the log, the last command and the input line.
func (m *DashboardModel) viewConsole(height int) string {
	// Up to two lines are reserved for the last-command echo and the input line;
	// the rest is log tail, which is what keeps the newest output visible.
	reserved := 2
	if height < reserved+1 {
		reserved = 1
	}
	logHeight := height - reserved
	if logHeight < 1 {
		logHeight = 1
	}

	lines := make([]string, 0, height)
	entries := m.logs.tail(logHeight)
	if len(entries) == 0 {
		hint := "no output yet"
		switch {
		case m.docker == nil:
			hint = "no docker client: the console cannot be attached"
		case !m.logStreamOn:
			hint = "waiting for container output (is the server running?)"
		}
		lines = append(lines, Theme.Hint.Render(hint))
	}
	for _, entry := range entries {
		lines = append(lines, entry.Severity.style().Render(truncateLine(entry.Text, m.width-2)))
	}

	if height >= 2 {
		echo := Theme.Hint.Render("no command sent yet")
		if m.lastCommand != "" {
			echo = Theme.Subtitle.Render("> ") + Theme.Body.Render(m.lastCommand)
			replyRoom := m.width - lipgloss.Width(echo) - 4
			if m.lastReply != "" && replyRoom > 8 {
				echo += Theme.Hint.Render("  "+GlyphArrow+"  ") +
					Theme.Body.Render(truncateLine(m.lastReply, replyRoom))
			}
		}
		lines = append(lines, echo)
	}

	var input string
	if m.consoleFocus {
		input = fitWidth(m.consoleInput.View(), m.width)
	} else {
		input = Theme.Hint.Render("press Enter to type a command " + GlyphDot + " Esc to return to shortcuts")
	}
	lines = append(lines, input)

	return strings.Join(lines, "\n")
}

// -----------------------------------------------------------------------------
// View: Worlds & Backups
// -----------------------------------------------------------------------------

// viewWorlds renders the backup list, the confirmation prompt and the import
// candidates.
func (m *DashboardModel) viewWorlds(height int) string {
	lines := make([]string, 0, height)

	header := SectionHeader("World backups")
	switch {
	case m.backupActive:
		header += "  " + m.backupSpin.View() + " " + Theme.Warning.Render("creating backup...")
	case len(m.backups) > 0:
		header += "  " + Theme.Hint.Render(fmt.Sprintf("%d found", len(m.backups)))
	}
	lines = append(lines, header)

	switch {
	case m.backupErr != "":
		lines = append(lines, Theme.Error.Render(GlyphCross+" "+truncateLine(m.backupErr, m.width-4)))
	case len(m.backups) == 0:
		lines = append(lines, Theme.Hint.Render("  no backups yet "+GlyphDot+" press [B] to create one"))
	}

	// The import block is sized first so the backup list can take the remainder.
	importLines := 0
	switch {
	case m.zipErr != "":
		importLines = 2
	case len(m.candidates) > 0:
		importLines = len(m.candidates) + 1
	}
	promptLines := 0
	if m.confirming {
		promptLines = 3
	} else if len(m.backups) > 0 {
		promptLines = 1
	}

	listHeight := height - len(lines) - importLines - promptLines
	if listHeight < 1 {
		listHeight = 1
	}
	for i, entry := range m.backups {
		if i >= listHeight {
			lines = append(lines, Theme.Hint.Render(fmt.Sprintf("  ... %d more", len(m.backups)-i)))
			break
		}
		cursor := "  "
		style := Theme.Body
		if i == m.backupSel {
			cursor = Theme.Focus.Render(GlyphPointer + " ")
			style = Theme.Selected
		}
		row := fmt.Sprintf("%s  %s  %s",
			filepath.Base(entry.Path),
			formatBytes(entry.SizeBytes),
			entry.ModTime.Format("2006-01-02 15:04"))
		lines = append(lines, cursor+style.Render(truncateLine(row, m.width-2)))
	}

	if m.confirming && len(m.backups) > 0 {
		name := filepath.Base(m.backups[m.clampRestoreIndex()].Path)
		lines = append(lines,
			Theme.Warning.Render(GlyphBullet+" restore ")+Theme.Title.Render(name)+
				Theme.Warning.Render(" over the live world?"),
			Theme.Warning.Render("  this replaces ./data/world; the current world is kept as world.before-restore-*"),
			Theme.Body.Render("  press ")+KeyHint("Y", "restore")+Theme.Body.Render("  ")+KeyHint("N", "cancel"),
		)
	} else if len(m.backups) > 0 {
		lines = append(lines, Theme.Hint.Render("  [Enter] restore  [Up/Down] select  [R] rescan  [B] backup now"))
	}

	if importLines > 0 {
		lines = append(lines, SectionHeader("World zips to import"))
		if m.zipErr != "" {
			lines = append(lines, Theme.Hint.Render("  "+truncateLine(m.zipErr, m.width-4)))
		}
		for _, candidate := range m.candidates {
			lines = append(lines, "  "+Theme.Body.Render(GlyphDot+" "+filepath.Base(candidate.Path))+
				Theme.Subtitle.Render("  "+formatBytes(candidate.SizeBytes)))
		}
	}

	// A confirmation prompt is the destructive step, so it must stay on screen
	// even if the panel has to scroll.
	if m.confirming {
		return tailOf(lines, height)
	}
	return clampLines(strings.Join(lines, "\n"), height)
}

// -----------------------------------------------------------------------------
// View: Plugins
// -----------------------------------------------------------------------------

// viewPlugins renders the search box and the result list.
func (m *DashboardModel) viewPlugins(height int) string {
	lines := make([]string, 0, height)

	header := SectionHeader("Plugins")
	header += "  " + Theme.Hint.Render("for Minecraft "+nonEmpty(m.cfg.MCVersion, "any")+
		" "+GlyphDot+" "+nonEmpty(m.cfg.CoreType, "any core"))
	lines = append(lines, header)

	if m.searchFocus {
		lines = append(lines, fitWidth(m.searchInput.View(), m.width))
	} else {
		lines = append(lines, Theme.Hint.Render("press [/] to type a search "+GlyphDot+" Esc returns to shortcuts"))
	}

	if message := strings.TrimSpace(m.pluginState); message != "" {
		style, glyph := Theme.Subtitle, GlyphDot
		if looksLikeFailure(message) {
			style, glyph = Theme.Error, GlyphCross
		}
		lines = append(lines, style.Render(glyph+" "+truncateLine(message, m.width-4)))
	} else if len(m.pluginHits) == 0 {
		lines = append(lines, Theme.Hint.Render("  no results yet"))
	}

	// Each result takes two lines: title + downloads, then the description. The
	// trailing hint line is accounted for first so it is never pushed off.
	available := height - len(lines) - 1
	rows := available / 2
	if rows < 0 {
		rows = 0
	}
	for i, hit := range m.pluginHits {
		if i >= rows {
			lines = append(lines, Theme.Hint.Render(fmt.Sprintf("  ... %d more results", len(m.pluginHits)-i)))
			break
		}
		cursor := "  "
		titleStyle := Theme.Body
		if i == m.pluginSel {
			cursor = Theme.Focus.Render(GlyphPointer + " ")
			titleStyle = Theme.Selected
		}
		lines = append(lines,
			cursor+titleStyle.Render(truncateLine(hit.Title, m.width-24))+
				Theme.Subtitle.Render("  "+GlyphDot+" "+formatDownloads(hit.Downloads)),
			"    "+Theme.Hint.Render(truncateLine(hit.Description, m.width-6)),
		)
	}

	if len(m.pluginHits) > 0 {
		lines = append(lines, Theme.Hint.Render("  [Enter] install  [Up/Down] select  [/] new search"))
	}
	return clampLines(strings.Join(lines, "\n"), height)
}

// looksLikeFailure reports whether a status message reads as an error, which is
// the only thing its colour conveys.
func looksLikeFailure(message string) bool {
	lower := strings.ToLower(message)
	for _, needle := range []string{"fail", "error", "no compatible", "cannot", "not found"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// View: Doctor & Control
// -----------------------------------------------------------------------------

// viewDoctor renders the container facts, the compose preview and the crash
// diagnoses.
func (m *DashboardModel) viewDoctor(height int) string {
	lines := make([]string, 0, height)

	lines = append(lines, SectionHeader("Container"))
	lines = append(lines, "  "+KV("name", nonEmpty(m.cfg.ContainerName, "(not configured)")))
	lines = append(lines, "  "+KV("state", strings.TrimSpace(string(m.status.State)+"  "+m.status.StatusText)))
	if id := m.status.ContainerID; id != "" {
		if len(id) > 12 {
			id = id[:12]
		}
		lines = append(lines, "  "+KV("id", id))
	}
	lines = append(lines,
		"  "+KV("exit code", fmt.Sprint(m.status.ExitCode)),
		"  "+KV("health", nonEmpty(m.status.Health, "no healthcheck")),
		"  "+KV("uptime", formatUptime(m.status.StartedAt, time.Now())),
	)

	lines = append(lines, SectionHeader("docker-compose.yml"))
	lines = append(lines, "  "+KV("path", nonEmpty(m.cfg.ComposePath, "(not configured)")))
	if m.composeErr != "" {
		lines = append(lines, "  "+Theme.Error.Render(GlyphCross+" "+truncateLine(m.composeErr, m.width-6)))
	}
	for _, line := range m.composeLines {
		lines = append(lines, Theme.Hint.Render("  "+truncateLine(line, m.width-4)))
	}

	lines = append(lines, SectionHeader("Crash diagnosis"))
	switch {
	case m.diagnosing:
		lines = append(lines, "  "+Theme.Subtitle.Render("scanning the last "+fmt.Sprint(crashScanTailLines)+" log lines..."))
	case len(m.diagnoses) == 0:
		lines = append(lines, "  "+Theme.Hint.Render("press [C] to scan the recent logs for a crash signature"))
	}
	if len(m.diagnoses) > 0 {
		lines = append(lines, strings.Split(diagnosesToView(m.diagnoses), "\n")...)
	}

	return clampLines(strings.Join(lines, "\n"), height)
}

// -----------------------------------------------------------------------------
// Commands: every piece of I/O in this file lives below this line
// -----------------------------------------------------------------------------

// probeDockerCmd checks whether a daemon is reachable.
func probeDockerCmd(ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		return dockerProbeMsg{err: infra.DockerAvailable(ctx)}
	}
}

// statusTickCmd asks for a status refresh after statusRefreshInterval.
func statusTickCmd() tea.Cmd {
	return tea.Tick(statusRefreshInterval, func(time.Time) tea.Msg { return statusTickMsg{} })
}

// inspectContainerCmd reads the container state.
func inspectContainerCmd(ctx context.Context, docker *infra.DockerClient, name string) tea.Cmd {
	if docker == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	return func() tea.Msg {
		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		status, err := docker.Inspect(callCtx, name)
		return containerStatusMsg{status: status, err: err}
	}
}

// startLogStreamCmd subscribes to the container log stream.
func startLogStreamCmd(ctx context.Context, docker *infra.DockerClient, name string, tail int, gen int) tea.Cmd {
	if docker == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	return func() tea.Msg {
		lines, _ := docker.Logs(ctx, name, tail, true)
		return logsStartedMsg{lines: lines, gen: gen}
	}
}

// waitForLogLineCmd blocks on one line and reports it, so the update loop never
// waits on the stream: the runtime parks this command on its own goroutine and
// wakes the model only when a line actually arrives. When the stream closes -
// which Close causes by cancelling the context - the command returns a
// logClosedMsg and the chain stops for good.
func waitForLogLineCmd(lines <-chan infra.LogLine, gen int) tea.Cmd {
	if lines == nil {
		return nil
	}
	return func() tea.Msg {
		line, ok := <-lines
		if !ok {
			return logClosedMsg{gen: gen}
		}
		return logLineMsg{line: line, gen: gen}
	}
}

// startStatsStreamCmd subscribes to the metrics stream.
func startStatsStreamCmd(ctx context.Context, docker *infra.DockerClient, name string, gen int) tea.Cmd {
	if docker == nil || strings.TrimSpace(name) == "" {
		return nil
	}
	return func() tea.Msg {
		samples, _ := docker.StatsStream(ctx, name, statsInterval)
		return statsStartedMsg{samples: samples, gen: gen}
	}
}

// waitForStatsCmd blocks on one metrics sample, exactly like the log reader.
func waitForStatsCmd(samples <-chan infra.ResourceStats, gen int) tea.Cmd {
	if samples == nil {
		return nil
	}
	return func() tea.Msg {
		sample, ok := <-samples
		if !ok {
			return statsClosedMsg{gen: gen}
		}
		return statsSampleMsg{sample: sample, gen: gen}
	}
}

// sendCommandCmd runs one console command through RCON.
func sendCommandCmd(ctx context.Context, docker *infra.DockerClient, name, command string) tea.Cmd {
	if docker == nil {
		return nil
	}
	return func() tea.Msg {
		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		reply, err := docker.SendCommand(callCtx, name, command)
		return commandSentMsg{command: command, reply: reply, err: err}
	}
}

// stopContainerCmd stops the container, giving it time to save the world.
func stopContainerCmd(ctx context.Context, docker *infra.DockerClient, name string) tea.Cmd {
	if docker == nil {
		return nil
	}
	return func() tea.Msg {
		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		// 30s is the documented graceful-stop window for a Minecraft server: the
		// JVM flushes the world on SIGTERM and Docker escalates to SIGKILL after.
		return controlDoneMsg{action: "stop", err: docker.Stop(callCtx, name, 30*time.Second)}
	}
}

// restartContainerCmd restarts the container.
func restartContainerCmd(ctx context.Context, docker *infra.DockerClient, name string) tea.Cmd {
	if docker == nil {
		return nil
	}
	return func() tea.Msg {
		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		return controlDoneMsg{action: "restart", err: docker.Restart(callCtx, name, 30*time.Second)}
	}
}

// createBackupCmd writes a world backup off the update loop.
func createBackupCmd(ctx context.Context, cfg DashboardConfig) tea.Cmd {
	return func() tea.Msg {
		if err := ctx.Err(); err != nil {
			return backupCreatedMsg{err: err}
		}
		entry, err := infra.CreateBackup(cfg.DataDir, cfg.BackupDir)
		return backupCreatedMsg{entry: entry, err: err}
	}
}

// listBackupsCmd scans the backup directory.
func listBackupsCmd(backupDir string) tea.Cmd {
	return func() tea.Msg {
		entries, err := infra.ListBackups(backupDir)
		return backupsListedMsg{entries: entries, err: err}
	}
}

// restoreBackupCmd restores one backup off the update loop.
func restoreBackupCmd(ctx context.Context, cfg DashboardConfig, backupPath string) tea.Cmd {
	return func() tea.Msg {
		if err := ctx.Err(); err != nil {
			return restoreDoneMsg{err: err}
		}
		return restoreDoneMsg{err: infra.RestoreBackup(backupPath, cfg.DataDir, cfg.UID, cfg.GID)}
	}
}

// listZipsCmd scans the data directory for world zips that could be imported.
func listZipsCmd(dataDir string) tea.Cmd {
	return func() tea.Msg {
		candidates, err := infra.ScanCandidateZips(dataDir)
		return zipsListedMsg{candidates: candidates, err: err}
	}
}

// searchPluginsCmd queries Modrinth for plugins matching the query.
func searchPluginsCmd(ctx context.Context, cfg DashboardConfig, query string) tea.Cmd {
	return func() tea.Msg {
		client := infra.NewPluginClient(cfg.MirrorURL)
		hits, err := client.Search(ctx, infra.PluginSearchOptions{
			Query:     query,
			MCVersion: cfg.MCVersion,
			CoreType:  cfg.CoreType,
			Limit:     pluginSearchLimit,
		})
		return pluginsFoundMsg{query: query, hits: hits, err: err}
	}
}

// installPluginCmd downloads the newest compatible build of one plugin.
func installPluginCmd(ctx context.Context, cfg DashboardConfig, reference, title string) tea.Cmd {
	return func() tea.Msg {
		client := infra.NewPluginClient(cfg.MirrorURL)
		pluginsDir := filepath.Join(cfg.DataDir, "plugins")
		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		result, err := client.DownloadLatest(callCtx, reference, cfg.MCVersion, cfg.CoreType, pluginsDir, cfg.UID, cfg.GID)
		return pluginInstalledMsg{title: title, result: result, err: err}
	}
}

// readComposePreviewCmd reads the first lines of docker-compose.yml.
func readComposePreviewCmd(composePath string) tea.Cmd {
	return func() tea.Msg {
		if strings.TrimSpace(composePath) == "" {
			return composePreviewMsg{err: errors.New("no compose path configured")}
		}
		raw, err := os.ReadFile(composePath)
		if err != nil {
			return composePreviewMsg{err: fmt.Errorf("reading %s: %w", composePath, err)}
		}
		lines := strings.Split(string(raw), "\n")
		if len(lines) > composePreviewLines {
			lines = lines[:composePreviewLines]
		}
		trimmed := make([]string, 0, len(lines))
		for _, line := range lines {
			trimmed = append(trimmed, strings.TrimRight(line, "\r"))
		}
		return composePreviewMsg{lines: trimmed}
	}
}

// scanCrashCmd pulls recent logs and runs the diagnostic parser over them.
//
// The history is re-read here rather than reused from the console because the
// console keeps a bounded tail of live output, while a diagnosis wants the text
// that explains the last exit. Reading it inside a command keeps the update loop
// free, and the context bounds the read so a wedged daemon cannot hang it.
func scanCrashCmd(ctx context.Context, cfg DashboardConfig, status infra.ContainerStatus) tea.Cmd {
	return func() tea.Msg {
		if strings.TrimSpace(cfg.ContainerName) == "" {
			return diagnosisMsg{err: errors.New("no container name configured, so there are no logs to scan")}
		}
		docker, err := infra.NewDockerClient()
		if err != nil {
			return diagnosisMsg{err: err}
		}
		defer func() {
			_ = docker.Close()
		}()

		callCtx, cancel := context.WithTimeout(ctx, actionTimeout)
		defer cancel()
		lines, errs := docker.Logs(callCtx, cfg.ContainerName, crashScanTailLines, false)

		collected := make([]string, 0, crashScanTailLines)
		for line := range lines {
			collected = append(collected, line.Text)
			if len(collected) >= crashScanTailLines {
				break
			}
		}
		// A stream error only matters when it left us with no text at all;
		// otherwise diagnosing what did arrive is the more useful answer.
		if len(collected) == 0 {
			for streamErr := range errs {
				if streamErr != nil {
					return diagnosisMsg{err: streamErr}
				}
			}
		}
		return diagnosisMsg{
			diagnoses: core.Diagnose(core.CrashInput{ExitCode: status.ExitCode, Logs: strings.Join(collected, "\n")}),
		}
	}
}

// -----------------------------------------------------------------------------
// Pure rendering helpers
// -----------------------------------------------------------------------------

// diagnosesToView renders a diagnosis list as cards.
//
// It is pure - no I/O, no clock, no terminal - so it can be tested against a
// synthetic Diagnose result, and so the doctor panel can render the same cards
// at any width policy it likes. Each card shows the title, the cause, the fix and
// a bounded number of evidence lines, which is everything core.Diagnosis
// promises the operator.
func diagnosesToView(diagnoses []core.Diagnosis) string {
	return renderDashboardDiagnoses(diagnoses, diagnosisCardWidth)
}

// renderDashboardDiagnoses renders the cards at a specific text width.
//
// It is dashboard-prefixed because wizard.go declares its own renderDiagnoses
// with a different signature for the deploy-time crash screen; the two render
// different contexts and must not be conflated.
func renderDashboardDiagnoses(diagnoses []core.Diagnosis, width int) string {
	if len(diagnoses) == 0 {
		return ""
	}
	if width < 20 {
		width = 20
	}
	cards := make([]string, 0, len(diagnoses))
	for _, diagnosis := range diagnoses {
		cards = append(cards, renderDiagnosis(diagnosis, width))
	}
	return strings.Join(cards, "\n")
}

// renderDiagnosis renders one diagnosis as a bordered card.
func renderDiagnosis(diagnosis core.Diagnosis, width int) string {
	severityStyle := Theme.Warning
	severityLabel := "WARNING"
	switch diagnosis.Severity {
	case core.SeverityCritical:
		severityStyle = Theme.Error
		severityLabel = "CRITICAL"
	case core.SeverityInfo:
		severityStyle = Theme.Accent
		severityLabel = "INFO"
	}

	inner := width - 2*ContentPadding
	if inner < 10 {
		inner = 10
	}

	body := []string{
		Theme.CardTitle.Render(wrapText(diagnosis.Title, inner)),
		severityStyle.Render(GlyphBullet + " " + severityLabel),
	}
	if diagnosis.Cause != "" {
		body = append(body,
			Theme.Subtitle.Render("Cause: ")+
				Theme.Body.Render(wrapText(limitLines(diagnosis.Cause, maxDiagnosisCauseLines), inner)))
	}
	if diagnosis.ActionableFix != "" {
		body = append(body,
			Theme.Subtitle.Render("Fix: ")+
				Theme.Success.Render(wrapText(diagnosis.ActionableFix, inner)))
	}
	if len(diagnosis.MissingPlugins) > 0 {
		body = append(body, Theme.Warning.Render("Missing: "+strings.Join(diagnosis.MissingPlugins, ", ")))
	}
	for i, evidence := range diagnosis.Evidence {
		if i >= maxDiagnosisEvidence {
			body = append(body, Theme.Hint.Render(fmt.Sprintf("... %d more evidence line(s)", len(diagnosis.Evidence)-i)))
			break
		}
		body = append(body, Theme.Hint.Render(GlyphDivider+" "+wrapText(evidence, inner)))
	}

	return Card(string(diagnosis.Code), strings.Join(body, "\n"))
}

// formatBytes renders a byte count the way an operator reads a backup size.
func formatBytes(bytes int64) string {
	if bytes < 0 {
		return "0 B"
	}
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value := float64(bytes)
	for _, name := range []string{"KB", "MB", "GB", "TB"} {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, name)
		}
	}
	return fmt.Sprintf("%.1f PB", value)
}

// formatDownloads renders a download tally compactly, which is all the plugin
// list has room for.
func formatDownloads(downloads int64) string {
	switch {
	case downloads < 0:
		return "0 downloads"
	case downloads < 1000:
		return fmt.Sprintf("%d downloads", downloads)
	case downloads < 1_000_000:
		return fmt.Sprintf("%.1fK downloads", float64(downloads)/1_000)
	case downloads < 1_000_000_000:
		return fmt.Sprintf("%.1fM downloads", float64(downloads)/1_000_000)
	default:
		return fmt.Sprintf("%.1fB downloads", float64(downloads)/1_000_000_000)
	}
}

// formatUptime renders how long the container has been up.
func formatUptime(startedAt, now time.Time) string {
	if startedAt.IsZero() || now.IsZero() {
		return "not running"
	}
	elapsed := now.Sub(startedAt)
	if elapsed < 0 {
		return "not running"
	}
	days := int(elapsed.Hours()) / 24
	hours := int(elapsed.Hours()) % 24
	minutes := int(elapsed.Minutes()) % 60
	seconds := int(elapsed.Seconds()) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %02dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %02dm", hours, minutes)
	default:
		return fmt.Sprintf("%dm %02ds", minutes, seconds)
	}
}

// truncateLine cuts a single line to at most width runes, marking the cut.
func truncateLine(text string, width int) string {
	text = strings.ReplaceAll(text, "\r", "")
	text = strings.ReplaceAll(text, "\t", "    ")
	if width <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= width {
		return text
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

// limitLines keeps at most n lines of a multi-line text.
func limitLines(text string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[:n], "\n") + " ..."
}

// wrapText word-wraps text to width display cells.
//
// Widths are measured with lipgloss.Width rather than a rune count, because the
// dashboard is bilingual: a CJK character occupies two cells, so counting runes
// would let a Chinese line overflow the card it is wrapped into and clip its
// border. A word longer than the line is kept whole, so a flag such as
// -XX:MaxMetaspaceSize=512m stays copyable.
func wrapText(text string, width int) string {
	if width <= 0 {
		return text
	}
	var out strings.Builder
	for lineIndex, paragraph := range strings.Split(text, "\n") {
		if lineIndex > 0 {
			out.WriteString("\n")
		}
		lineWidth := 0
		for _, word := range strings.Fields(paragraph) {
			wordWidth := lipgloss.Width(word)
			if lineWidth > 0 && lineWidth+1+wordWidth > width {
				out.WriteString("\n")
				lineWidth = 0
			}
			if lineWidth > 0 {
				out.WriteString(" ")
				lineWidth++
			}
			out.WriteString(word)
			lineWidth += wordWidth
		}
	}
	return out.String()
}

// fitWidth truncates every line of s to width columns so that one long line can
// never wrap and shear the layout. It uses lipgloss so the measurement matches
// what the terminal draws, ANSI sequences and wide characters included.
func fitWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return lipgloss.NewStyle().MaxWidth(width).Render(s)
}

// clampLines keeps at most max lines of s.
func clampLines(s string, max int) string {
	if max <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= max {
		return s
	}
	return strings.Join(lines[:max], "\n")
}

// tailOf keeps the last max lines of s, which is where a confirmation prompt
// lives when the panel has to scroll.
func tailOf(lines []string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(lines) <= max {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-max:], "\n")
}

// packSegments arranges already-styled segments into lines of at most width
// columns, never splitting a segment.
//
// The tab bar and the keybinding bar use it: a narrow terminal then wraps them
// instead of truncating them, so the way out ([Q]) can never be cut off - which
// is what CLAUDE.md §4.3 requires and what a plain MaxWidth would break.
func packSegments(width int, segments []string) []string {
	if width <= 0 {
		return nil
	}
	const gap = 2
	lines := make([]string, 0, 2)
	current := ""
	currentWidth := 0
	for _, segment := range segments {
		if segment == "" {
			continue
		}
		segmentWidth := lipgloss.Width(segment)
		switch {
		case current == "":
			current = fitWidth(segment, width)
			currentWidth = lipgloss.Width(current)
		case currentWidth+gap+segmentWidth <= width:
			current += strings.Repeat(" ", gap) + segment
			currentWidth += gap + segmentWidth
		default:
			lines = append(lines, current)
			current = fitWidth(segment, width)
			currentWidth = lipgloss.Width(current)
		}
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

// nonEmpty returns fallback when value is blank.
func nonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// -----------------------------------------------------------------------------
// Entry point
// -----------------------------------------------------------------------------

// RunDashboard starts the full-screen dashboard and blocks until the user quits.
//
// It returns nil for a clean quit - [Q], Ctrl+C, or the caller's context being
// cancelled - which the command layer maps to exit code 0. Without a terminal it
// returns an error wrapping ErrNoTerminal instead of starting the program, so a
// piped or non-interactive invocation can never emit alt-screen escapes.
//
// tea.WithAltScreen() puts the dashboard on the alternate screen buffer, which
// means the shell the operator lands on after [Q] is exactly the one they left,
// scrollback intact.
// RunDashboard starts the full-screen dashboard and restores the terminal when
// it returns.
//
// The terminal restoration is not decorative. Bubble Tea's AltScreen leaves the
// terminal in the alternate buffer and, on some terminals (notably the minimal
// ones shipped with cloud images), the terminal answers the DA1 device-attribute
// query with "ESC[?1;0c" *after* the program has already closed its input. That
// reply is then read by the shell, so the operator's prompt comes back with a
// literal "1;0c" in front of it. Draining the pending input before handing
// control back is what prevents that.
func RunDashboard(ctx context.Context, cfg DashboardConfig) error {
	model, err := NewDashboard(cfg)
	if err != nil {
		return err
	}
	defer func() {
		_ = model.Close()
	}()

	if err := requireTerminal(); err != nil {
		return err
	}

	model.bindContext(ctx)
	program := tea.NewProgram(model, tea.WithAltScreen(), tea.WithContext(model.ctx))
	_, runErr := program.Run()

	// Give the shell a clean terminal before returning. This is what stops the
	// "1;0c" artefact: the terminal's reply to the DA1 query can still be sitting
	// in the input buffer after the program has closed stdin, and the shell would
	// otherwise read it as the first characters of the prompt.
	restoreTerminal()

	if runErr != nil {
		// A cancelled caller context (an SSH session closing, a supervisor
		// stopping the process) ends the program with an error; that is a clean
		// shutdown, not a failure to report.
		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		if errors.Is(runErr, tea.ErrInterrupted) {
			return nil
		}
		return fmt.Errorf("running the dashboard: %w", runErr)
	}
	return nil
}

// requireTerminal reports ErrNoTerminal when standard input is not a character
// device, i.e. there is no terminal to take over.
//
// The check uses the standard library rather than a new dependency, and it is
// cheap: no terminal capability is queried, so it also works over SSH on a host
// with a minimal terminfo database.
func requireTerminal() error {
	info, err := os.Stdin.Stat()
	if err != nil {
		return fmt.Errorf("%w: standard input is unreadable: %v", ErrNoTerminal, err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("%w: standard input is not a terminal (redirected or piped); run mcbox from an interactive SSH session", ErrNoTerminal)
	}
	return nil
}
