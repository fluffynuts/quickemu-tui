// Package tui is the Bubble Tea front end. All VM logic lives in package qemu;
// everything slow (monitor calls, qemu-img) runs inside tea.Cmds so the UI
// never blocks.
package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/fluffynuts/quickemu-tui/internal/qemu"
)

const (
	pollInterval   = 2500 * time.Millisecond
	spiceWaitLimit = 2 * time.Minute // how long to wait for a started VM's SPICE server
	statusTimeout  = time.Second
	logTailBytes   = 128 * 1024
)

type mode int

const (
	modeNormal mode = iota
	modePrompt
	modeConfirm
	modeMedia
	modeLogs
	modeMenu
	modeSnapDelete
	modeSnapRevert
	modeResize
	modeError
	modeInstallPick
	modeInstallProgress
	modeDefaults
	modeQuickSettings

	modeCount // not a mode: how many there are, for the test that every dialog follows the button rules
)

type pane int

const (
	paneVMs pane = iota
	paneSnapshots
)

// Options configure the TUI.
type Options struct {
	Root       string   // directory holding quickemu *.conf files
	Quickemu   string   // explicit quickemu path; empty means look it up on PATH
	CachePath  string   // where the installable-systems list is cached; empty disables caching
	ConfigPath string   // user config file; empty if there is nowhere to save settings
	Defaults   []string // default .conf lines, merged into VMs (see qemu.MergeDefaults)
	SSHUser    string   // user last SSHed in as; empty means the current user
	Version    string   // shown in the header's top-right corner; empty hides it

	// CheckUpdate, if set, runs once in the background at startup and returns
	// the version of a newer release, or "" when there isn't one.
	CheckUpdate func(ctx context.Context) (string, error)
}

// vmInfo is gathered off the UI thread on every poll, so View() never does IO.
type vmInfo struct {
	status qemu.Status
	conf   map[string]string
	paths  qemu.Paths
	ports  map[string]int
	spice  qemu.SpiceTarget // where the running qemu serves SPICE, if it does
	// spiceReady is whether that endpoint accepts connections; only probed for
	// a VM whose viewer is being waited for
	spiceReady bool
	err        error
}

type viewerWait struct {
	due time.Time
	// seenUp is whether the VM has answered yet: one that hasn't isn't
	// stopped, only still booting
	seenUp bool
}

type diskState struct {
	loaded  bool
	missing bool
	info    qemu.DiskInfo
	err     error
	// footprint is the space all the VM's files take; footErr why it's unknown
	footprint qemu.Footprint
	footErr   error
}

// Model is the Bubble Tea model.
type Model struct {
	opts      Options
	vms       []qemu.VM
	infos     map[string]vmInfo
	disks     map[string]diskState
	launching map[string]bool
	// viewerWaits are the freshly started VMs whose viewer we open once their
	// SPICE server accepts connections
	viewerWaits map[string]viewerWait
	// quickemuHasViewer caches, per quickemu path, whether it has --viewer:
	// asking runs quickemu, which can be slow
	quickemuHasViewer map[string]bool

	cursor     int
	snapCursor int
	pane       pane
	mode       mode
	menuCursor int
	returnMode mode
	showHelp   bool
	width      int
	height     int

	busy         int
	spin         spinner.Model
	spinning     bool
	pollInFlight bool

	flash    string
	flashErr bool

	btnFocused   bool // a dialog button has the focus (see dialogbuttons.go)
	btnIdx       int  // which of dialogButtons()
	dialogSerial int  // bumped by each question asked, so a new one starts unfocused

	updateAvailable string // version of a newer release, once the background check has found one

	input        textinput.Model
	promptTitle  string
	promptButton string
	onSubmit     func(m *Model, value string) tea.Cmd

	confirmText    string
	confirmDefault confirmDefault
	onConfirm      func(m *Model) tea.Cmd
	onDecline      func(m *Model) tea.Cmd // for n (not esc), if the dialog wants it

	mediaVM      qemu.VM
	media        []qemu.BlockDevice
	mediaCursor  int
	mediaErr     error
	mediaLoading bool

	delVM     qemu.VM
	delCursor int
	delPicked map[string]bool // snapshot key -> ticked

	revVM     qemu.VM
	revCursor int

	resVM     qemu.VM // the VM whose disk the resize picker is for
	resCursor int

	qs quickSettings

	defaults []string
	defInput textarea.Model
	defErr   string

	catalog        qemu.Catalog
	catalogLoading bool
	catalogErr     error                        // the last quickget fetch failed with this
	relDates       map[string]qemu.ReleaseDates // by OS id; an entry (even nil) means asked already
	firstFetch     bool                         // no cached catalog: the UI waits for quickget
	datesLoading   int                          // release-date lookups in flight
	quitWhenIdle   bool                         // quitting once the background refresh is done

	// bg is cancelled on quit, to stop background refreshes (and quickget)
	bg          context.Context
	stopBg      context.CancelFunc
	instStep    installStep
	instFilter  string
	instCursor  int
	instOS      string
	instRelease string
	instEdition string
	instCores   string // "" for auto
	instRAM     string // e.g. "8G"; "" for auto
	instDisk    string // e.g. "64G"; "" for what quickget sets
	custom      customDraft
	host        hostInfo
	install     *installState

	errTitle  string
	errReturn mode
	errNotice bool // the dialog is information, not an error
	errBody   string
	errView   viewport.Model

	logIndex int
	logView  viewport.Model
}

var logNames = [...]string{"quickemu log", "launch output", "launch script"}

// --- messages ---------------------------------------------------------------

type tickMsg time.Time

type pollNowMsg struct{}

type infoMsg map[string]vmInfo

type diskMsg struct {
	conf  string
	state diskState
}

type launchExitedMsg struct {
	conf string
	err  error
}

type mediaMsg struct {
	devices []qemu.BlockDevice
	err     error
}

// viewerExitedMsg is a SPICE viewer ending; err is set when it failed rather
// than being closed by the user.
type viewerExitedMsg struct {
	vm      qemu.VM
	viewer  string
	logFrom int64 // where this viewer's output starts in the viewer log
	err     error
}

type execDoneMsg struct {
	label string
	conf  string
	err   error
}

type opDoneMsg struct {
	label        string
	conf         string
	err          error
	refreshDisk  bool
	refreshMedia bool
	startAfter   bool
	note         string // said beside the success message, e.g. a side effect worth knowing about
	forgetVM     bool   // the VM was deleted: drop what we know about it and rescan
	selectConf   string // the VM was renamed to this .conf: rescan and select it
}

// --- construction -----------------------------------------------------------

// New builds the initial model.
func New(opts Options) Model {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = spinnerStyle

	ti := textinput.New()
	ti.CharLimit = 4096
	ti.Prompt = "› "

	bg, stopBg := context.WithCancel(context.Background())
	m := Model{
		bg:                bg,
		stopBg:            stopBg,
		opts:              opts,
		infos:             make(map[string]vmInfo),
		disks:             make(map[string]diskState),
		launching:         make(map[string]bool),
		viewerWaits:       make(map[string]viewerWait),
		quickemuHasViewer: make(map[string]bool),
		relDates:          make(map[string]qemu.ReleaseDates),
		spin:              sp,
		input:             ti,
		logView:           viewport.New(80, 20),
		errView:           viewport.New(80, 10),
		defaults:          opts.Defaults,
		defInput:          newDefaultsInput(),
		pollInFlight:      true, // Init issues the first poll
	}
	// Init reads the cached catalog, which decides when to ask quickget;
	// without a cache to read, it asks quickget straight away
	m.catalogLoading = opts.CachePath == ""
	m.rediscover()
	return m
}

// Init starts polling.
func (m Model) Init() tea.Cmd {
	return batch(tick(), gatherCmd(m.vms, m.awaitingViewer()), m.loadSelectedDisk(),
		m.initCatalogCmd(), m.checkUpdateCmd())
}

// updateMsg is the result of the background update check; latest is empty when
// there is nothing to announce.
type updateMsg struct{ latest string }

// checkUpdateCmd asks for a newer release off the UI thread. A failure (most
// often being offline) announces nothing: it isn't something the user can act
// on, and the next start asks again.
func (m Model) checkUpdateCmd() tea.Cmd {
	check := m.opts.CheckUpdate
	if check == nil {
		return nil
	}
	ctx := m.bg
	return func() tea.Msg {
		// Check returns "" when it couldn't ask, and a release it found even if
		// it then couldn't save it to its cache, so the error adds nothing here.
		latest, _ := check(ctx)
		return updateMsg{latest: latest}
	}
}

func (m Model) initCatalogCmd() tea.Cmd {
	if m.opts.CachePath == "" {
		return fetchCatalogCmd(m.bg, m.opts.Quickemu, "")
	}
	return readCatalogCacheCmd(m.opts.CachePath)
}

// --- commands ---------------------------------------------------------------

// batch is tea.Batch that tolerates nil commands.
func batch(cmds ...tea.Cmd) tea.Cmd {
	var live []tea.Cmd
	for _, c := range cmds {
		if c != nil {
			live = append(live, c)
		}
	}
	switch len(live) {
	case 0:
		return nil
	case 1:
		return live[0]
	}
	return tea.Batch(live...)
}

func tick() tea.Cmd {
	return tea.Tick(pollInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func gatherCmd(vms []qemu.VM, awaitingViewer map[string]bool) tea.Cmd {
	vms = append([]qemu.VM(nil), vms...)
	return func() tea.Msg {
		statuses := qemu.QueryAll(vms, statusTimeout)
		infos := make(map[string]vmInfo, len(vms))
		for _, vm := range vms {
			info := vmInfo{status: statuses[vm.ConfPath]}
			info.conf, info.err = vm.Conf()
			if info.err == nil {
				info.paths, info.err = vm.Paths()
			}
			info.ports = qemu.ReadPorts(vm)
			if info.status.IsUp() {
				info.spice, _ = qemu.RunningSpice(vm)
				info.spiceReady = awaitingViewer[vm.ConfPath] && !info.spice.IsZero() && info.spice.Ready()
			}
			infos[vm.ConfPath] = info
		}
		return infoMsg(infos)
	}
}

func loadDisk(vm qemu.VM) tea.Cmd {
	return func() tea.Msg {
		state := diskState{loaded: true}
		state.footprint, state.footErr = qemu.MeasureFootprint(vm)
		p, err := vm.Paths()
		switch {
		case err != nil:
			state.err = err
		case !exists(p.Disk):
			state.missing = true
		default:
			state.info, state.err = qemu.GetDiskInfo(p.Disk)
		}
		return diskMsg{conf: vm.ConfPath, state: state}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return !os.IsNotExist(err)
}

func loadMedia(vm qemu.VM) tea.Cmd {
	return func() tea.Msg {
		devices, err := qemu.ListBlockDevices(vm)
		return mediaMsg{devices: devices, err: err}
	}
}

func editorCommand(path string) *exec.Cmd {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "nano"
	}
	parts := strings.Fields(editor) // allows e.g. EDITOR="code -w"
	return exec.Command(parts[0], append(parts[1:], path)...)
}

// --- model helpers ----------------------------------------------------------

func (m Model) selected() (qemu.VM, bool) {
	if m.cursor < 0 || m.cursor >= len(m.vms) {
		return qemu.VM{}, false
	}
	return m.vms[m.cursor], true
}

func (m *Model) selectByConf(conf string) {
	for i, vm := range m.vms {
		if vm.ConfPath == conf {
			m.cursor = i
		}
	}
}

func (m Model) vmByConf(conf string) (qemu.VM, bool) {
	for _, vm := range m.vms {
		if vm.ConfPath == conf {
			return vm, true
		}
	}
	return qemu.VM{}, false
}

// isUp counts a VM we've just launched as up, so nobody snapshots it mid-boot.
func (m Model) isUp(vm qemu.VM) bool {
	return m.infos[vm.ConfPath].status.IsUp() || m.launching[vm.ConfPath]
}

func (m Model) snapshots(vm qemu.VM) []qemu.Snapshot {
	ds := m.disks[vm.ConfPath]
	if !ds.loaded || ds.missing || ds.err != nil {
		return nil
	}
	return ds.info.Snapshots
}

func (m Model) loadSelectedDisk() tea.Cmd {
	if vm, ok := m.selected(); ok {
		return loadDisk(vm)
	}
	return nil
}

func (m *Model) setFlash(text string, isErr bool) {
	m.flash = text
	m.flashErr = isErr
}

// doneText is the message for a finished operation: its label, a tick, and any note.
func doneText(msg opDoneMsg) string {
	text := msg.label + " ✓"
	if msg.note != "" {
		text += " " + msg.note
	}
	return text
}

func (m *Model) ensureSpin() tea.Cmd {
	if m.spinning {
		return nil
	}
	m.spinning = true
	return m.spin.Tick
}

func (m *Model) pollNow() tea.Cmd {
	if m.pollInFlight {
		return nil
	}
	m.pollInFlight = true
	return gatherCmd(m.vms, m.awaitingViewer())
}

func (m *Model) rediscover() {
	vms, err := qemu.Discover(m.opts.Root)
	if err != nil {
		m.setFlash(err.Error(), true)
		return
	}
	current := ""
	if vm, ok := m.selected(); ok {
		current = vm.ConfPath
	}
	previous := m.cursor
	m.vms = vms
	m.cursor = clamp(previous, 0, len(vms)-1) // if the selected VM is gone, stay near it
	for i, vm := range vms {
		if vm.ConfPath == current {
			m.cursor = i
		}
	}
}

// startOp runs fn in the background and reports back with an opDoneMsg.
func (m *Model) startOp(label string, vm qemu.VM, after opDoneMsg, fn func() error) tea.Cmd {
	return m.startOpNote(label, vm, after, func() (string, error) { return "", fn() })
}

// startOpNote is startOp for an operation that also has something to tell the
// user when it succeeds.
func (m *Model) startOpNote(label string, vm qemu.VM, after opDoneMsg, fn func() (note string, err error)) tea.Cmd {
	m.busy++
	m.setFlash(label+"…", false)
	after.label = label
	after.conf = vm.ConfPath
	return batch(m.ensureSpin(), func() tea.Msg {
		after.note, after.err = fn()
		return after
	})
}

func (m *Model) awaitingViewer() map[string]bool {
	waiting := make(map[string]bool, len(m.viewerWaits))
	for conf := range m.viewerWaits {
		waiting[conf] = true
	}
	return waiting
}

// viewerOptionMsg is the answer to whether a quickemu has --viewer, with what
// the start that asked needs to carry on.
type viewerOptionMsg struct {
	vm       qemu.VM
	quickemu string
	has      bool
	added    []string
	mergeErr error
}

// wantsOwnViewer is whether vm's viewer is ours to open, rather than quickemu's:
// when it uses SPICE, we can find where it listens, and there is a viewer.
func (m *Model) wantsOwnViewer(vm qemu.VM) bool {
	conf, err := vm.Conf()
	if err != nil || conf["display"] != "spice" || !qemu.CanFindRunningSpice {
		return false
	}
	_, err = qemu.FindSpiceViewer()
	return err == nil
}

// deferViewer starts the wait for vm's SPICE server and returns the arguments
// that turn quickemu's own viewer off, or, if quickemu is too old to have that
// option, no arguments and a note for the flash.
func (m *Model) deferViewer(vm qemu.VM, hasViewerOption bool) (args []string, flash string) {
	if !hasViewerOption {
		return nil, " Your quickemu is out of date (it has no --viewer option): its viewer may open before SPICE is ready. Please update quickemu."
	}
	m.viewerWaits[vm.ConfPath] = viewerWait{due: time.Now().Add(spiceWaitLimit)}
	return []string{"--viewer", "none"}, ""
}

func (m *Model) startVM(vm qemu.VM) tea.Cmd {
	q, err := qemu.FindQuickemu(m.opts.Quickemu)
	if err != nil {
		m.setFlash("quickemu not found on PATH (pass -quickemu)", true)
		return nil
	}
	// fill in the user's default options the conf hasn't set (never overriding it)
	added, mergeErr := applyDefaultsTo(m.defaults, vm.ConfPath)
	return m.launch(vm, q, added, mergeErr)
}

// launch starts quickemu for vm. The first time a SPICE VM is started, it asks
// quickemu whether it has --viewer in the background and carries on from
// viewerOptionMsg; the answer is kept for later starts.
func (m *Model) launch(vm qemu.VM, q string, added []string, mergeErr error) tea.Cmd {
	hasViewerOption := false
	ownViewer := m.wantsOwnViewer(vm)
	if ownViewer {
		known := false
		hasViewerOption, known = m.quickemuHasViewer[q]
		if !known {
			m.launching[vm.ConfPath] = true // so nobody starts it twice meanwhile
			m.setFlash("Checking quickemu before starting "+vm.Name()+"…", false)
			return func() tea.Msg {
				return viewerOptionMsg{vm: vm, quickemu: q, has: qemu.QuickemuHasViewerOption(q), added: added, mergeErr: mergeErr}
			}
		}
	}
	var args []string
	if conf, err := vm.Conf(); err == nil && conf["fullscreen"] == "on" {
		// quickemu only takes fullscreen on the command line
		args = append(args, "--fullscreen")
	}
	var outdated string
	if ownViewer {
		var viewerArgs []string
		viewerArgs, outdated = m.deferViewer(vm, hasViewerOption)
		args = append(args, viewerArgs...)
	}
	cmd, err := qemu.Start(vm, q, args...)
	if err != nil {
		delete(m.viewerWaits, vm.ConfPath)
		delete(m.launching, vm.ConfPath)
		m.setFlash("Starting "+vm.Name()+" failed: "+firstLine(err.Error()), true)
		m.showError("Starting "+vm.Name()+" failed", err.Error())
		return nil
	}
	conf := vm.ConfPath
	m.launching[conf] = true
	m.setFlash("Starting "+vm.Name()+"…"+defaultsNote(added, mergeErr)+outdated, mergeErr != nil || outdated != "")
	return batch(
		m.ensureSpin(),
		func() tea.Msg { return launchExitedMsg{conf: conf, err: cmd.Wait()} },
		tea.Tick(1500*time.Millisecond, func(time.Time) tea.Msg { return pollNowMsg{} }),
	)
}

// openReadyViewers opens the viewer of each VM whose SPICE server has come up
// since it was started, and gives up on those that never do.
func (m *Model) openReadyViewers() tea.Cmd {
	var cmds []tea.Cmd
	for conf, wait := range m.viewerWaits {
		vm, ok := m.vmByConf(conf)
		info := m.infos[conf]
		if info.status.IsUp() && !wait.seenUp {
			wait.seenUp = true
			m.viewerWaits[conf] = wait
		}
		switch {
		case !ok:
			delete(m.viewerWaits, conf)
		case info.spiceReady:
			delete(m.viewerWaits, conf)
			cmds = append(cmds, m.openSpiceViewer(vm, info.spice))
		case wait.seenUp && !info.status.IsUp():
			delete(m.viewerWaits, conf) // it was running and has stopped
		case time.Now().After(wait.due):
			delete(m.viewerWaits, conf)
			m.setFlash(vm.Name()+" has no SPICE server to connect to yet: use the SPICE viewer item in its menu once it's up", true)
		}
	}
	return batch(cmds...)
}

// openSpiceViewer attaches a SPICE viewer to the running vm: closing a viewer
// leaves the VM running, and quickemu has no way to open another.
func (m *Model) openSpiceViewer(vm qemu.VM, target qemu.SpiceTarget) tea.Cmd {
	viewer, err := qemu.FindSpiceViewer()
	if err != nil {
		m.setFlash(err.Error(), true)
		return nil
	}
	cmd, logFrom, err := qemu.StartViewer(vm, viewer, target)
	if err != nil {
		m.setFlash("Opening a viewer on "+vm.Name()+" failed: "+firstLine(err.Error()), true)
		m.showError("Opening a viewer on "+vm.Name()+" failed", err.Error())
		return nil
	}
	m.setFlash("Opened "+filepath.Base(viewer)+" on "+vm.Name(), false)
	return func() tea.Msg {
		return viewerExitedMsg{vm: vm, viewer: filepath.Base(viewer), logFrom: logFrom, err: cmd.Wait()}
	}
}

// askPrompt asks for a line of text, starting from initial. Enter, or
// clicking the button labelled button, passes it to onSubmit.
func (m *Model) askPrompt(title, button, initial string, onSubmit func(m *Model, value string) tea.Cmd) tea.Cmd {
	m.dialogSerial++
	m.btnFocused = false
	m.returnMode = m.mode
	m.mode = modePrompt
	m.promptTitle = title
	m.promptButton = button
	m.onSubmit = onSubmit
	m.input.Width = max(20, min(70, m.width-16))
	m.input.SetValue(initial)
	m.input.CursorEnd()
	return m.input.Focus()
}

// confirmDefault is what enter means in a y/n dialog: no for anything
// destructive, so a stray enter can't lose data.
type confirmDefault bool

const (
	defaultNo  confirmDefault = false
	defaultYes confirmDefault = true
)

func (m *Model) askConfirm(text string, def confirmDefault, onYes func(m *Model) tea.Cmd) {
	m.dialogSerial++
	m.btnFocused = false
	m.returnMode = m.mode
	m.mode = modeConfirm
	m.confirmText = text
	m.confirmDefault = def
	m.onConfirm = onYes
	m.onDecline = nil
}

func (m *Model) move(delta int) tea.Cmd {
	if m.pane == paneSnapshots {
		if vm, ok := m.selected(); ok {
			m.snapCursor = clamp(m.snapCursor+delta, 0, len(m.snapshots(vm))-1)
		}
		return nil
	}
	next := clamp(m.cursor+delta, 0, len(m.vms)-1)
	if next == m.cursor {
		return nil
	}
	m.cursor = next
	m.snapCursor = 0
	if vm, ok := m.selected(); ok && !m.disks[vm.ConfPath].loaded {
		return loadDisk(vm)
	}
	return nil
}

func (m *Model) loadLog() {
	vm, ok := m.selected()
	if !ok {
		m.logView.SetContent("")
		return
	}
	p, err := vm.Paths()
	if err != nil {
		m.logView.SetContent(err.Error())
		return
	}
	files := [...]string{p.QuickemuLog, p.LaunchLog, p.LaunchScript}
	text := strings.ReplaceAll(qemu.ReadTail(files[m.logIndex], logTailBytes), "\t", "    ")
	m.logView.SetContent(lipgloss.NewStyle().Width(m.logView.Width).Render(text))
	m.logView.GotoBottom()
}

func clamp(v, lo, hi int) int {
	if hi < lo || v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// --- update -----------------------------------------------------------------

// Update handles messages.
func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.logView.Width = max(20, msg.Width-6)
		m.logView.Height = max(3, msg.Height-7)
		m.sizeErrView()
		if m.mode == modeLogs {
			m.loadLog()
		}
		return m, nil

	case spinner.TickMsg:
		if m.busy == 0 && len(m.launching) == 0 && !m.firstFetch && !m.quitWhenIdle {
			m.spinning = false // let the tick loop die while idle
			return m, nil
		}
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd

	case updateMsg:
		m.updateAvailable = msg.latest
		return m, nil

	case tickMsg:
		m.rediscover()
		cmd := batch(tick(), m.pollNow())
		return m, cmd

	case catalogMsg:
		next, cmd := m.onCatalog(msg)
		return next.(Model).quitIfIdle(cmd)

	case releaseDatesMsg:
		m.datesLoading--
		if msg.dates != nil || m.relDates[msg.os] == nil { // a failure mustn't hide prefetched dates
			m.relDates[msg.os] = msg.dates
		}
		return m.quitIfIdle(nil)

	case releaseDatesPrefetchMsg:
		m.datesLoading--
		for os, d := range msg {
			m.relDates[os] = d
		}
		return m.quitIfIdle(nil)

	case installProgressMsg:
		return m.onInstallProgress(msg)

	case installDoneMsg:
		return m.onInstallDone(msg)

	case pollNowMsg:
		cmd := m.pollNow()
		return m, cmd

	case infoMsg:
		m.pollInFlight = false
		m.infos = map[string]vmInfo(msg)
		for conf := range m.launching {
			if m.infos[conf].status.IsUp() {
				delete(m.launching, conf)
			}
		}
		viewers := m.openReadyViewers()
		return m, batch(viewers, m.loadSelectedDisk()) // keeps disk usage + snapshot list fresh

	case diskMsg:
		m.disks[msg.conf] = msg.state
		if vm, ok := m.selected(); ok && vm.ConfPath == msg.conf {
			m.snapCursor = clamp(m.snapCursor, 0, len(m.snapshots(vm))-1)
		}
		return m, nil

	case opDoneMsg:
		m.busy--
		if msg.err != nil {
			m.setFlash(msg.label+" failed: "+firstLine(msg.err.Error()), true)
			m.showError(msg.label+" failed", msg.err.Error())
		} else {
			m.setFlash(doneText(msg), false)
		}
		renamed := msg.selectConf != "" && msg.err == nil
		if (msg.forgetVM || renamed) && msg.err == nil {
			delete(m.infos, msg.conf)
			delete(m.disks, msg.conf)
			m.snapCursor = 0
			m.rediscover()
		}
		if renamed {
			m.selectByConf(msg.selectConf)
		}
		cmds := []tea.Cmd{m.pollNow()}
		if (msg.forgetVM || renamed) && msg.err == nil {
			cmds = append(cmds, m.loadSelectedDisk())
		}
		if vm, ok := m.vmByConf(msg.conf); ok {
			if msg.refreshDisk {
				cmds = append(cmds, loadDisk(vm))
			}
			if msg.refreshMedia && m.mode == modeMedia {
				m.mediaLoading = true
				cmds = append(cmds, loadMedia(vm))
			}
			if msg.startAfter && msg.err == nil {
				cmds = append(cmds, m.startVM(vm))
				if msg.note != "" && !m.flashErr { // starting replaced the note; a start failure mustn't be hidden by it
					m.setFlash(doneText(msg), false)
				}
			}
		}
		return m, batch(cmds...)

	case viewerOptionMsg:
		m.quickemuHasViewer[msg.quickemu] = msg.has
		cmd := m.launch(msg.vm, msg.quickemu, msg.added, msg.mergeErr)
		return m, cmd

	case launchExitedMsg:
		delete(m.launching, msg.conf)
		if msg.err != nil {
			delete(m.viewerWaits, msg.conf)
			detail := ""
			if vm, ok := m.vmByConf(msg.conf); ok {
				if p, err := vm.Paths(); err == nil {
					detail = qemu.LastLine(qemu.ReadTail(p.LaunchLog, 64*1024))
				}
			}
			m.setFlash(fmt.Sprintf("quickemu exited (%v): %s", msg.err, detail), true)
			m.showError("quickemu exited", fmt.Sprintf("%v\n\n%s", msg.err, detail))
		}
		cmd := m.pollNow()
		return m, cmd

	case mediaMsg:
		m.mediaLoading = false
		m.mediaErr = msg.err
		m.media = m.media[:0]
		for _, d := range msg.devices {
			if d.Removable {
				m.media = append(m.media, d)
			}
		}
		m.mediaCursor = clamp(m.mediaCursor, 0, len(m.media)-1)
		return m, nil

	case viewerExitedMsg:
		if msg.err != nil {
			detail := msg.err.Error()
			if p, err := msg.vm.Paths(); err == nil {
				if out := qemu.ReadFrom(p.ViewerLog, msg.logFrom); out != "" {
					detail = out
				}
			}
			m.setFlash(msg.viewer+" on "+msg.vm.Name()+" failed: "+firstLine(detail), true)
			m.showError(msg.viewer+" on "+msg.vm.Name()+" failed", detail)
		}
		return m, nil

	case execDoneMsg:
		if msg.err != nil {
			m.setFlash(msg.label+": "+firstLine(msg.err.Error()), true)
			m.showError(msg.label+" failed", msg.err.Error())
		} else {
			m.setFlash(msg.label+" done", false)
		}
		cmds := []tea.Cmd{m.pollNow()}
		if vm, ok := m.vmByConf(msg.conf); ok {
			cmds = append(cmds, loadDisk(vm))
		}
		return m, batch(cmds...)

	case tea.MouseMsg:
		if m.firstFetch || m.quitWhenIdle {
			return m, nil
		}
		return m.handleMouse(msg)

	case tea.KeyMsg:
		if m.firstFetch || m.quitWhenIdle {
			switch msg.String() {
			case "ctrl+c":
				cmd := m.quitNow()
				return m, cmd
			case "q":
				if m.firstFetch {
					cmd := m.quitNow()
					return m, cmd
				}
			}
			return m, nil
		}
		if next, cmd, ok := m.handleDialogFocusKey(msg); ok {
			return next, cmd
		}
		switch m.mode {
		case modePrompt:
			return m.handlePromptKey(msg)
		case modeConfirm:
			return m.handleConfirmKey(msg.String())
		case modeMedia:
			return m.handleMediaKey(msg.String())
		case modeLogs:
			return m.handleLogsKey(msg)
		case modeMenu:
			return m.handleMenuKey(msg.String())
		case modeSnapDelete:
			return m.handleSnapDeleteKey(msg.String())
		case modeSnapRevert:
			return m.handleSnapRevertKey(msg.String())
		case modeResize:
			return m.handleResizeKey(msg.String())
		case modeError:
			return m.handleErrorKey(msg)
		case modeInstallPick:
			return m.handleInstallPickKey(msg)
		case modeInstallProgress:
			return m.handleInstallProgressKey(msg.String())
		case modeDefaults:
			return m.handleDefaultsKey(msg)
		case modeQuickSettings:
			return m.handleQuickSettingsKey(msg.String())
		default:
			return m.handleNormalKey(msg.String())
		}
	}

	// anything else (cursor blink, mouse, ...) goes to the active component
	var cmd tea.Cmd
	switch m.mode {
	case modePrompt:
		m.input, cmd = m.input.Update(msg)
	case modeLogs:
		m.logView, cmd = m.logView.Update(msg)
	case modeError:
		m.errView, cmd = m.errView.Update(msg)
	case modeDefaults:
		m.defInput, cmd = m.defInput.Update(msg)
	}
	return m, cmd
}

// requestQuit is q: it checks before abandoning anything in progress,
// including a background refresh of the installable-systems list.
func (m Model) requestQuit() (tea.Model, tea.Cmd) { return m.quit(true) }

// interruptQuit is ctrl+c: like q, but it never waits on a background refresh.
func (m Model) interruptQuit() (tea.Model, tea.Cmd) { return m.quit(false) }

func (m Model) quit(offerWait bool) (tea.Model, tea.Cmd) {
	if m.install != nil && m.mode != modeConfirm {
		m.askConfirm("A VM install ("+m.install.title+") is still downloading. Quit and stop it?\nPartly downloaded files are kept so it can resume.", defaultNo, func(m *Model) tea.Cmd {
			m.stopInstall()
			return m.finishQuit(offerWait)
		})
		return m, nil
	}
	if m.busy > 0 && m.mode != modeConfirm {
		m.askConfirm("An operation is still running. Quit anyway?", defaultNo, func(m *Model) tea.Cmd { return m.finishQuit(offerWait) })
		return m, nil
	}
	cmd := m.finishQuit(offerWait)
	return m, cmd
}

// refreshing reports whether the installable-systems list or release dates
// are being fetched in the background.
func (m Model) refreshing() bool { return m.catalogLoading || m.datesLoading > 0 }

// finishQuit quits, first offering to let a background refresh finish so
// that what it's fetched gets cached.
func (m *Model) finishQuit(offerWait bool) tea.Cmd {
	if !offerWait || !m.refreshing() {
		return m.quitNow()
	}
	m.askConfirm("Background download of guest operating system releases is ongoing. Abort?", defaultNo, func(m *Model) tea.Cmd {
		return m.quitNow()
	})
	m.onDecline = func(m *Model) tea.Cmd {
		m.quitWhenIdle = true
		return m.ensureSpin()
	}
	return nil
}

// quitNow stops any background refresh and quits.
func (m *Model) quitNow() tea.Cmd {
	m.stopBg()
	return tea.Quit
}

// quitIfIdle quits once a background refresh someone chose to wait for is
// done; until then it passes cmd on (which may start the next part of it).
func (m Model) quitIfIdle(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	if m.quitWhenIdle && !m.refreshing() {
		cmd := m.quitNow()
		return m, cmd
	}
	return m, cmd
}

func (m Model) handlePromptKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m.interruptQuit()
	case "esc":
		return m.cancelPrompt()
	case "enter":
		return m.submitPrompt()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m Model) cancelPrompt() (tea.Model, tea.Cmd) {
	m.mode = m.returnMode
	m.input.Blur()
	m.onSubmit = nil
	return m, nil
}

func (m Model) submitPrompt() (tea.Model, tea.Cmd) {
	value := strings.TrimSpace(m.input.Value())
	m.mode = m.returnMode
	m.input.Blur()
	fn := m.onSubmit
	m.onSubmit = nil
	if fn == nil {
		return m, nil
	}
	return m, fn(&m, value)
}

func (m Model) handleConfirmKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "ctrl+c":
		cmd := m.quitNow()
		return m, cmd
	case "y", "Y":
		return m.acceptConfirm()
	case "n", "N":
		return m.declineConfirm(true)
	case "esc", "q":
		return m.declineConfirm(false)
	}
	return m, nil
}

func (m Model) acceptConfirm() (tea.Model, tea.Cmd) {
	m.mode = m.returnMode
	fn := m.onConfirm
	m.onConfirm = nil
	if fn == nil {
		return m, nil
	}
	return m, fn(&m)
}

// declineConfirm closes the dialog. Answering no (rather than dismissing it)
// also runs the dialog's onDecline, if it has one.
func (m Model) declineConfirm(answeredNo bool) (tea.Model, tea.Cmd) {
	m.mode = m.returnMode
	fn := m.onDecline
	m.onConfirm, m.onDecline = nil, nil
	if fn == nil || !answeredNo {
		return m, nil
	}
	return m, fn(&m)
}

var mutatingKeys = map[string]bool{
	"s": true, "p": true, "K": true, "c": true, "a": true, "d": true, "e": true, "D": true, "R": true, "Q": true, "z": true,
}

func (m Model) handleNormalKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "q":
		return m.requestQuit()
	case "ctrl+c":
		return m.interruptQuit()
	case "?":
		m.showHelp = !m.showHelp
		return m, nil
	case "tab", "shift+tab":
		if m.pane == paneVMs {
			m.pane = paneSnapshots
		} else {
			m.pane = paneVMs
		}
		return m, nil
	case "up", "k":
		cmd := m.move(-1)
		return m, cmd
	case "down", "j":
		cmd := m.move(1)
		return m, cmd
	case "r":
		m.rediscover()
		cmd := batch(m.pollNow(), m.loadSelectedDisk())
		return m, cmd
	case "enter":
		m.openMenu()
		return m, nil
	case "n":
		cmd := m.openInstall()
		return m, cmd
	case "d":
		cmd := m.openDefaults()
		return m, cmd
	}
	return m, nil
}

// runAction performs a VM action by its key. Actions are only reachable
// through the actions menu (by choosing the item or pressing its key).
func (m Model) runAction(key string) (tea.Model, tea.Cmd) {
	vm, ok := m.selected()
	if !ok {
		return m, nil
	}
	if mutatingKeys[key] && m.busy > 0 {
		m.setFlash("Wait for the current operation to finish", true)
		return m, nil
	}
	info := m.infos[vm.ConfPath]
	up := m.isUp(vm)
	needsOff := "Shut " + vm.Name() + " down first: snapshots need the VM powered off"

	switch key {
	case "s":
		if up && !info.spice.IsZero() {
			cmd := m.openSpiceViewer(vm, info.spice)
			return m, cmd
		}
		if up {
			m.setFlash(vm.Name()+" is already running", true)
			return m, nil
		}
		cmd := m.startVM(vm)
		return m, cmd

	case "p":
		if !info.status.IsUp() {
			m.setFlash(vm.Name()+" isn't running", true)
			return m, nil
		}
		if info.status.State == qemu.Busy {
			m.setFlash("The monitor isn't answering (another client attached?); try K", true)
			return m, nil
		}
		cmd := m.startOp("ACPI shutdown sent to "+vm.Name(), vm, opDoneMsg{}, func() error {
			return qemu.Shutdown(vm)
		})
		return m, cmd

	case "K":
		if !up {
			m.setFlash(vm.Name()+" isn't running", true)
			return m, nil
		}
		m.askConfirm("Force-stop "+vm.Name()+"? That's pulling the power cord on the guest.", defaultNo, func(m *Model) tea.Cmd {
			q, err := qemu.FindQuickemu(m.opts.Quickemu)
			if err != nil {
				m.setFlash("quickemu not found on PATH (pass -quickemu)", true)
				return nil
			}
			return m.startOp("Force-stop "+vm.Name(), vm, opDoneMsg{}, func() error {
				return qemu.ForceStop(vm, q)
			})
		})
		return m, nil

	case "m":
		if !info.status.IsUp() || info.status.State == qemu.Busy {
			m.setFlash("Media can only be changed while the VM is running and its monitor answers", true)
			return m, nil
		}
		m.mode = modeMedia
		m.mediaVM = vm
		m.media = nil
		m.mediaErr = nil
		m.mediaCursor = 0
		m.mediaLoading = true
		return m, loadMedia(vm)

	case "Q":
		m.openQuickSettings(vm)
		return m, nil

	case "e":
		conf := vm.ConfPath
		name := vm.Name()
		return m, tea.ExecProcess(editorCommand(conf), func(err error) tea.Msg {
			return execDoneMsg{label: "Editing " + name + " (changes apply on next start)", conf: conf, err: err}
		})

	case "l":
		m.mode = modeLogs
		m.logIndex = 0
		m.loadLog()
		return m, nil

	case "x":
		port, hasPort := info.ports["ssh"]
		if !hasPort || !info.status.IsUp() {
			m.setFlash("No forwarded ssh port (is the VM running?)", true)
			return m, nil
		}
		conf := vm.ConfPath
		cmd := m.askPrompt("SSH into "+vm.Name()+" as user", "Connect", m.sshUserDefault(), func(m *Model, user string) tea.Cmd {
			if user == "" {
				return nil
			}
			m.rememberSSHUser(user)
			c := exec.Command("ssh", "-p", strconv.Itoa(port), user+"@localhost")
			return tea.ExecProcess(c, func(err error) tea.Msg {
				return execDoneMsg{label: "ssh session", conf: conf, err: err}
			})
		})
		return m, cmd

	case "o":
		p, err := vm.Paths()
		if err != nil {
			m.setFlash(err.Error(), true)
			return m, nil
		}
		c := exec.Command("xdg-open", p.VMDir)
		if err := c.Start(); err != nil {
			m.setFlash("xdg-open: "+err.Error(), true)
		} else {
			go func() { _ = c.Wait() }()
		}
		return m, nil

	case "c":
		if up {
			m.setFlash(needsOff, true)
			return m, nil
		}
		if ds := m.disks[vm.ConfPath]; ds.missing {
			m.setFlash("No disk yet: start the VM once so quickemu creates it", true)
			return m, nil
		}
		initial := "pristine"
		if len(m.snapshots(vm)) > 0 {
			initial = "snap-" + time.Now().Format("20060102-1504")
		}
		cmd := m.askPrompt("New snapshot tag for "+vm.Name(), "Save", initial, func(m *Model, tag string) tea.Cmd {
			if err := qemu.ValidateTag(tag); err != nil {
				m.setFlash(err.Error(), true)
				return nil
			}
			return m.startOp("Snapshot '"+tag+"'", vm, opDoneMsg{refreshDisk: true}, func() error {
				return qemu.CreateSnapshot(vm, tag)
			})
		})
		return m, cmd

	case "R":
		if up {
			m.setFlash("Shut "+vm.Name()+" down first: a running VM can't be renamed", true)
			return m, nil
		}
		cmd := m.askRenameVM(vm)
		return m, cmd

	case "D":
		if up {
			m.setFlash("Shut "+vm.Name()+" down first: a running VM can't be deleted", true)
			return m, nil
		}
		plan, err := qemu.PlanDelete(vm)
		if err != nil {
			m.setFlash("Can't delete "+vm.Name()+": "+firstLine(err.Error()), true)
			return m, nil
		}
		m.askConfirm(deleteVMPrompt(vm, plan), defaultNo, func(m *Model) tea.Cmd {
			return m.startOp("Delete "+vm.Name(), vm, opDoneMsg{forgetVM: true}, func() error {
				return qemu.DeleteVM(vm, plan)
			})
		})
		return m, nil

	case "d":
		if up {
			m.setFlash(needsOff, true)
			return m, nil
		}
		if len(m.snapshots(vm)) == 0 {
			m.setFlash("No snapshots to delete", true)
			return m, nil
		}
		m.openSnapDelete(vm)
		return m, nil

	case "z":
		m.openResize(vm, up)
		return m, nil

	case "a":
		if up {
			m.setFlash(needsOff, true)
			return m, nil
		}
		if len(m.snapshots(vm)) == 0 {
			m.setFlash("No snapshots to revert to", true)
			return m, nil
		}
		m.openSnapRevert(vm)
		return m, nil
	}
	return m, nil
}

func (m Model) handleMediaKey(key string) (tea.Model, tea.Cmd) {
	vm := m.mediaVM
	switch key {
	case "ctrl+c":
		return m.interruptQuit()
	case "esc", "q":
		m.mode = modeNormal
		return m, nil
	case "up", "k":
		m.mediaCursor = clamp(m.mediaCursor-1, 0, len(m.media)-1)
		return m, nil
	case "down", "j":
		m.mediaCursor = clamp(m.mediaCursor+1, 0, len(m.media)-1)
		return m, nil
	case "r":
		m.mediaLoading = true
		return m, loadMedia(vm)
	case "enter", "c", "e":
		if m.busy > 0 {
			m.setFlash("Wait for the current operation to finish", true)
			return m, nil
		}
		if m.mediaCursor >= len(m.media) {
			return m, nil
		}
		dev := m.media[m.mediaCursor]
		if key == "e" {
			cmd := m.startOp("Eject "+dev.Name, vm, opDoneMsg{refreshMedia: true}, func() error {
				return qemu.EjectMedia(vm, dev.Name)
			})
			return m, cmd
		}
		initial := ""
		if dev.File != "" {
			initial = vm.Resolve(dev.File)
		} else if p, err := vm.Paths(); err == nil {
			initial = p.VMDir + string(os.PathSeparator)
		}
		cmd := m.askPrompt("Image to insert into "+dev.Name, "Insert", initial, func(m *Model, value string) tea.Cmd {
			if value == "" {
				return nil
			}
			path := vm.Resolve(value)
			if _, err := os.Stat(path); err != nil {
				m.setFlash(err.Error(), true)
				return nil
			}
			return m.startOp("Insert "+filepath.Base(path)+" into "+dev.Name, vm, opDoneMsg{refreshMedia: true}, func() error {
				return qemu.ChangeMedia(vm, dev.Name, path)
			})
		})
		return m, cmd
	}
	return m, nil
}

func (m Model) handleLogsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m.interruptQuit()
	case "esc", "q":
		m.mode = modeNormal
		return m, nil
	case "right":
		m.logIndex = (m.logIndex + 1) % len(logNames)
		m.loadLog()
		return m, nil
	case "left":
		m.logIndex = (m.logIndex + len(logNames) - 1) % len(logNames)
		m.loadLog()
		return m, nil
	case "r":
		m.loadLog()
		return m, nil
	}
	var cmd tea.Cmd
	m.logView, cmd = m.logView.Update(msg)
	return m, cmd
}
