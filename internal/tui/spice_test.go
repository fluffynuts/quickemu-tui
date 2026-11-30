package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/fluffynuts/quickemu-tui/internal/qemu"
)

func runningSpiceModel(t *testing.T) Model {
	t.Helper()
	m := newMouseModel(t, "alpha")
	vm := m.vms[0]
	must(t, os.MkdirAll(filepath.Join(vm.BaseDir(), vm.Name()), 0o755))
	m.infos[vm.ConfPath] = vmInfo{
		status: qemu.Status{State: qemu.Running},
		conf:   map[string]string{"display": "spice"},
		spice:  qemu.SpiceTarget{Socket: "/q/alpha/alpha.sock"},
	}
	return m
}

func fakeViewer(t *testing.T, name string) (argsFile string) {
	t.Helper()
	bin := t.TempDir()
	argsFile = filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\n"
	must(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	t.Setenv("PATH", bin)
	return argsFile
}

func TestStartOnARunningSpiceVMOpensTheViewer(t *testing.T) {
	m := runningSpiceModel(t)
	argsFile := fakeViewer(t, "spicy")

	var label string
	for _, it := range m.menuItems() {
		if it.key == "s" {
			label = it.label
			if it.disabled {
				t.Errorf("%q is disabled", it.label)
			}
		}
	}
	if !strings.Contains(label, "SPICE") {
		t.Errorf("start item is %q, want it to say it opens the SPICE viewer", label)
	}

	m.openMenu()
	m, cmd := keyOf(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd == nil {
		t.Fatalf("no viewer launched; flash %q", m.flash)
	}
	// waits for the fake viewer to exit
	if exited, _ := cmd().(viewerExitedMsg); exited.err != nil {
		t.Errorf("viewer reported %v", exited.err)
	}
	args, _ := os.ReadFile(argsFile)
	if got := strings.TrimSpace(string(args)); got != "--uri=spice+unix:///q/alpha/alpha.sock" {
		t.Errorf("viewer got %q", got)
	}
}

func TestStartOnARunningVMWithoutSpiceStillSaysItIsRunning(t *testing.T) {
	m := runningSpiceModel(t)
	vm := m.vms[0]
	info := m.infos[vm.ConfPath]
	info.spice = qemu.SpiceTarget{}
	m.infos[vm.ConfPath] = info
	m.openMenu()
	m, cmd := keyOf(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd != nil || !strings.Contains(m.flash, "already running") {
		t.Errorf("cmd %v, flash %q", cmd, m.flash)
	}
}

func TestMissingViewerIsReported(t *testing.T) {
	m := runningSpiceModel(t)
	t.Setenv("PATH", t.TempDir())
	m.openMenu()
	m, cmd := keyOf(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd != nil || !strings.Contains(m.flash, "no SPICE viewer") {
		t.Errorf("cmd %v, flash %q", cmd, m.flash)
	}
}

func TestQuickSettingsSpiceCheckboxWritesAndRemovesDisplay(t *testing.T) {
	for name, tc := range map[string]struct{ conf, want string }{
		"ticking sets it":          {"a=1\n", "a=1\ndisplay=\"spice\"\n"},
		"ticking replaces another": {"display=\"sdl\"\n", "display=\"spice\"\n"},
		"unticking removes it":     {"display=\"spice\"\na=1\n", "a=1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			m, path := newQuickSettingsModel(t, tc.conf)
			m.openMenu()
			m = typed(m, "Q")
			wasSpice := strings.Contains(tc.conf, `"spice"`)
			if m.qs.spice != wasSpice {
				t.Fatalf("opened with spice=%v, want %v", m.qs.spice, wasSpice)
			}
			m.qs.group = qsSpice
			m, _ = keyOf(m, tea.KeyMsg{Type: tea.KeySpace})
			m = pressButton(t, m, "Save")
			if data, _ := os.ReadFile(path); string(data) != tc.want {
				t.Errorf(".conf is %q, want %q", data, tc.want)
			}
		})
	}
}

func TestAViewerThatFailsShowsItsOwnOutputNotEarlierRuns(t *testing.T) {
	m := runningSpiceModel(t)
	vm := m.vms[0]
	p, err := vm.Paths()
	must(t, err)
	must(t, os.WriteFile(p.ViewerLog, []byte("an earlier run's complaint\n"), 0o644))
	bin := t.TempDir()
	must(t, os.WriteFile(filepath.Join(bin, "spicy"), []byte("#!/bin/sh\necho 'cannot connect to the socket' >&2\nexit 1\n"), 0o755))
	t.Setenv("PATH", bin)

	m.openMenu()
	m, cmd := keyOf(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd == nil {
		t.Fatalf("no viewer launched; flash %q", m.flash)
	}
	exited, ok := cmd().(viewerExitedMsg)
	if !ok || exited.err == nil {
		t.Fatalf("got %+v, want a failed viewer", exited)
	}
	next, _ := m.Update(exited)
	m = next.(Model)
	if !strings.Contains(m.flash, "cannot connect to the socket") || !m.flashErr {
		t.Errorf("flash %q (error: %v)", m.flash, m.flashErr)
	}
	if m.mode != modeError {
		t.Errorf("mode %v, want the error dialog", m.mode)
	}
	if got := ansi.Strip(m.View()); strings.Contains(got, "earlier run") {
		t.Errorf("the dialog shows an earlier run's output:\n%s", got)
	}
	if log, _ := os.ReadFile(p.ViewerLog); !strings.Contains(string(log), "earlier run") {
		t.Errorf("the log was truncated: %q", log)
	}
}

func TestAViewerClosedCleanlyShowsNothing(t *testing.T) {
	m := runningSpiceModel(t)
	next, _ := m.Update(viewerExitedMsg{vm: m.vms[0], viewer: "spicy"})
	m = next.(Model)
	if m.flash != "" || m.mode != modeNormal {
		t.Errorf("flash %q, mode %v", m.flash, m.mode)
	}
}

func TestQuickSettingsSpiceCheckboxIsReachedByTabAndByClick(t *testing.T) {
	m, _ := newQuickSettingsModel(t, "a=1\n")
	m.openMenu()
	m = typed(m, "Q")
	for range qsSpice {
		m, _ = keyOf(m, tea.KeyMsg{Type: tea.KeyTab})
	}
	if m.qs.group != qsSpice {
		t.Fatalf("group %d after tabbing, want the SPICE checkbox", m.qs.group)
	}
	m, _ = keyOf(m, tea.KeyMsg{Type: tea.KeyDown}) // no list to move in
	m, _ = keyOf(m, tea.KeyMsg{Type: tea.KeySpace})
	if !m.qs.spice {
		t.Fatal("space didn't tick it")
	}

	m = newMouseModel(t, "alpha")
	m.openQuickSettings(m.vms[0])
	m = click(t, m, "SPICE display", anywhere, tea.MouseButtonLeft)
	if m.qs.group != qsSpice || !m.qs.spice {
		t.Fatalf("group %d, spice %v; want the checkbox ticked", m.qs.group, m.qs.spice)
	}
	m = click(t, m, "OpenGL", anywhere, tea.MouseButtonLeft)
	if m.qs.group != qsGL || !m.qs.spice {
		t.Fatalf("clicking OpenGL: group %d, spice %v", m.qs.group, m.qs.spice)
	}
	m = click(t, m, buttonText(qsButton), anywhere, tea.MouseButtonLeft)
	if m.mode != modeNormal {
		t.Fatalf("mode %v after clicking %s, want closed", m.mode, qsButton)
	}
	if data, _ := os.ReadFile(m.vms[0].ConfPath); !strings.Contains(string(data), `display="spice"`) {
		t.Errorf(".conf lacks display=spice:\n%s", data)
	}
	if !strings.Contains(m.flash, "spice on") {
		t.Errorf("flash %q doesn't report spice", m.flash)
	}
}

func TestSpiceHintOnlyWhereItApplies(t *testing.T) {
	for name, tc := range map[string]struct {
		conf     string
		press    bool
		wantHint string
	}{
		"unticked":        {"a=1\n", false, ""},
		"ticked in .conf": {"display=\"spice\"\n", false, "reopen the viewer"},
		"just ticked":     {"a=1\n", true, "changed"},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := newQuickSettingsModel(t, tc.conf)
			m.openMenu()
			m = typed(m, "Q")
			if tc.press {
				m.qs.group = qsSpice
				m, _ = keyOf(m, tea.KeyMsg{Type: tea.KeySpace})
			}
			got := ansi.Strip(m.qs.viewSpice())
			if tc.wantHint == "" && strings.Contains(got, "  ") && strings.TrimSpace(strings.SplitN(got, ")", 2)[1]) != "" {
				t.Errorf("hint shown: %q", got)
			}
			if tc.wantHint != "" && !strings.Contains(got, tc.wantHint) {
				t.Errorf("view %q lacks %q", got, tc.wantHint)
			}
		})
	}
}

// fakeQuickemu records the arguments it is started with, and each time it is
// asked for --help, which mentions --viewer only if hasViewerOption.
func fakeQuickemu(t *testing.T, hasViewerOption bool) (quickemu, argsFile, helpFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "qargs")
	helpFile = filepath.Join(dir, "qhelp")
	help := "echo '--display'"
	if hasViewerOption {
		help = "echo '--viewer <viewer>'"
	}
	body := "if [ \"$1\" = --help ]; then echo x >> " + helpFile + "; " + help + "; exit 0; fi\necho \"$@\" > " + argsFile + "\n"
	return writeScript(t, t.TempDir(), "quickemu", body), argsFile, helpFile
}

func spiceStartModel(t *testing.T, quickemu string) Model {
	t.Helper()
	if !qemu.CanFindRunningSpice {
		t.Skip("the viewer is only opened for after-start on Linux")
	}
	m := runningSpiceModel(t)
	m.opts.Quickemu = quickemu
	m.infos = map[string]vmInfo{}
	must(t, os.WriteFile(m.vms[0].ConfPath, []byte("guest_os=\"windows\"\ndisplay=\"spice\"\n"), 0o644))
	return m
}

// startAnswering starts vm, and if that first asks whether quickemu has
// --viewer, runs the question and carries on with the answer.
func startAnswering(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()
	cmd := m.startVM(m.vms[0])
	if cmd == nil {
		t.Fatalf("not started: %q", m.flash)
	}
	if _, asked := m.quickemuHasViewer[m.opts.Quickemu]; asked {
		return m, cmd
	}
	msg, ok := cmd().(viewerOptionMsg)
	if !ok {
		t.Fatalf("first start of a SPICE VM didn't ask about --viewer first")
	}
	next, cmd := m.update(msg)
	return next.(Model), cmd
}

func waitForFile(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if data, _ := os.ReadFile(path); len(data) > 0 {
			return string(data)
		}
	}
	t.Fatalf("%s never appeared", path)
	return ""
}

func TestStartingASpiceVMTurnsQuickemusViewerOffAndWaitsForSpice(t *testing.T) {
	fakeViewer(t, "spicy")
	quickemu, argsFile, _ := fakeQuickemu(t, true)
	m := spiceStartModel(t, quickemu)

	m, _ = startAnswering(t, m)
	if _, waiting := m.viewerWaits[m.vms[0].ConfPath]; !waiting {
		t.Error("not waiting to open the viewer")
	}
	if args := waitForFile(t, argsFile); !strings.Contains(args, "--viewer none") {
		t.Errorf("quickemu got %q", args)
	}
}

func TestQuickemuIsAskedAboutViewerOnceAndTheAnswerKept(t *testing.T) {
	fakeViewer(t, "spicy")
	quickemu, argsFile, helpFile := fakeQuickemu(t, true)
	m := spiceStartModel(t, quickemu)

	m, _ = startAnswering(t, m)
	waitForFile(t, argsFile)
	delete(m.launching, m.vms[0].ConfPath)
	delete(m.viewerWaits, m.vms[0].ConfPath)
	m.startVM(m.vms[0]) // the second start must not ask again
	if asked := strings.Count(waitForFile(t, helpFile), "x"); asked != 1 {
		t.Errorf("quickemu asked for --help %d times", asked)
	}
	if _, waiting := m.viewerWaits[m.vms[0].ConfPath]; !waiting {
		t.Error("the second start didn't wait for the viewer")
	}
}

func TestAskingAboutViewerDoesNotBlockAndKeepsTheVMFromStartingTwice(t *testing.T) {
	fakeViewer(t, "spicy")
	quickemu, _, _ := fakeQuickemu(t, true)
	m := spiceStartModel(t, quickemu)

	cmd := m.startVM(m.vms[0])
	if _, ok := cmd().(viewerOptionMsg); !ok {
		t.Fatal("expected the question to be asked in the returned command")
	}
	if !m.isUp(m.vms[0]) {
		t.Error("the VM isn't treated as starting while quickemu is being asked")
	}
}

func TestStartingASpiceVMWithAnOutOfDateQuickemuWarnsAndLeavesItsViewerOn(t *testing.T) {
	fakeViewer(t, "spicy")
	quickemu, _, _ := fakeQuickemu(t, false)
	m := spiceStartModel(t, quickemu)

	m, _ = startAnswering(t, m)
	if !strings.Contains(m.flash, "out of date") || !m.flashErr {
		t.Errorf("flash %q (error %v)", m.flash, m.flashErr)
	}
	if len(m.viewerWaits) != 0 {
		t.Error("waiting for a viewer quickemu would open anyway")
	}
}

func TestTheViewerOpensOnceSpiceIsReadyAndNotBefore(t *testing.T) {
	m := runningSpiceModel(t)
	vm := m.vms[0]
	argsFile := fakeViewer(t, "spicy")
	m.viewerWaits[vm.ConfPath] = viewerWait{due: time.Now().Add(time.Minute)}

	if cmd := m.openReadyViewers(); cmd != nil {
		t.Fatal("opened a viewer before SPICE was ready")
	}
	info := m.infos[vm.ConfPath]
	info.spiceReady = true
	m.infos[vm.ConfPath] = info
	cmd := m.openReadyViewers()
	if cmd == nil {
		t.Fatalf("no viewer opened; flash %q", m.flash)
	}
	cmd()
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "alpha.sock") {
		t.Errorf("viewer got %q", args)
	}
	if len(m.viewerWaits) != 0 {
		t.Error("still waiting after opening it")
	}
}

func TestAVMStillBootingIsWaitedForButOneThatWasUpAndStoppedIsNot(t *testing.T) {
	m := runningSpiceModel(t)
	conf := m.vms[0].ConfPath
	m.viewerWaits[conf] = viewerWait{due: time.Now().Add(time.Minute)}
	m.infos[conf] = vmInfo{status: qemu.Status{State: qemu.Stopped}} // quickemu has exited, qemu isn't answering yet

	m.openReadyViewers()
	if _, waiting := m.viewerWaits[conf]; !waiting {
		t.Fatal("gave up on a VM that hasn't come up yet")
	}

	m.infos[conf] = vmInfo{status: qemu.Status{State: qemu.Running}}
	m.openReadyViewers()
	if !m.viewerWaits[conf].seenUp {
		t.Fatal("didn't note that the VM came up")
	}

	m.infos[conf] = vmInfo{status: qemu.Status{State: qemu.Stopped}}
	m.openReadyViewers()
	if _, waiting := m.viewerWaits[conf]; waiting {
		t.Error("still waiting for a VM that came up and stopped")
	}
}

func TestWaitingForSpiceGivesUpWithAMessage(t *testing.T) {
	m := runningSpiceModel(t)
	vm := m.vms[0]
	m.viewerWaits[vm.ConfPath] = viewerWait{due: time.Now().Add(-time.Second)}
	if cmd := m.openReadyViewers(); cmd != nil {
		t.Error("opened a viewer")
	}
	if len(m.viewerWaits) != 0 || !m.flashErr || !strings.Contains(m.flash, "SPICE") {
		t.Errorf("waiting %v, flash %q (error %v)", m.viewerWaits, m.flash, m.flashErr)
	}
}

func TestAPolledInfoWithSpiceReadyOpensTheViewer(t *testing.T) {
	m := runningSpiceModel(t)
	vm := m.vms[0]
	argsFile := fakeViewer(t, "spicy")
	m.viewerWaits[vm.ConfPath] = viewerWait{due: time.Now().Add(time.Minute)}

	next, cmd := m.update(infoMsg{vm.ConfPath: {
		status:     qemu.Status{State: qemu.Running},
		spice:      qemu.SpiceTarget{Socket: "/q/alpha/alpha.sock"},
		spiceReady: true,
	}})
	m = next.(Model)
	if cmd == nil {
		t.Fatalf("no viewer opened; flash %q", m.flash)
	}
	if _, waiting := m.viewerWaits[vm.ConfPath]; waiting {
		t.Error("still waiting after opening it")
	}
	// the command is a batch with the disk load; the viewer's exit message is among its results
	waitForFile(t, argsFile)
}
