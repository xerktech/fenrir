package library

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	eaapp     = "root/usr/bin/eaapp"
	initEAapp = "root/etc/s6-overlay/s6-rc.d/init-eaapp/run"
)

// eaappHost is a desktop home, a games volume and a stub Proton whose
// `run reg add` writes the value into the prefix's user.reg, as Wine does,
// and whose run of the installer installs the client at $INSTALL_CLIENT.
type eaappHost struct {
	t                             *testing.T
	dir, home, games, log, proton string
}

func newEAappHost(t *testing.T) *eaappHost {
	t.Helper()
	dir := t.TempDir()
	h := &eaappHost{t: t, dir: dir, home: filepath.Join(dir, "home"),
		games: filepath.Join(dir, "games", "eaapp"), log: filepath.Join(dir, "log"),
		proton: filepath.Join(dir, "proton-cachyos")}
	for _, d := range []string{filepath.Join(dir, "bin"), filepath.Join(h.proton, "files", "bin"), h.home, h.games} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStub(t, filepath.Join(h.proton, "proton"), `printf '%s\n' "proton $* xalia=$PROTON_USE_XALIA fsr4=$PROTON_FSR4_UPGRADE client=$STEAM_COMPAT_CLIENT_INSTALL_PATH" >>"$LOG"
[ -n "$PROTON_FAIL" ] && exit 1
if [ "$2" = reg ]; then
  mkdir -p "$STEAM_COMPAT_DATA_PATH/pfx"
  case "$*" in
  *UseTakeFocus*) echo '"UseTakeFocus"="N"' ;;
  *ShowSystray*) echo '"ShowSystray"=dword:00000000' ;;
  esac >>"$STEAM_COMPAT_DATA_PATH/pfx/user.reg"
fi
if [ "$2" = /opt/eaapp/EAappInstaller.exe ] && [ -n "$INSTALL_CLIENT" ]; then
  mkdir -p "${INSTALL_CLIENT%/*}" && : >"$INSTALL_CLIENT"
fi
exit 0`)
	writeStub(t, filepath.Join(h.proton, "files", "bin", "wineserver"), `echo "wineserver $* $WINEPREFIX" >>"$LOG"`)
	writeStub(t, filepath.Join(dir, "bin", "pgrep"), `case "$*" in *Installer*) [ -n "$SETUP_RUNNING" ] ;; *) [ -n "$CLIENT_RUNNING" ] ;; esac`)
	return h
}

func (h *eaappHost) prefix() string { return filepath.Join(h.home, ".local", "share", "eaapp") }

func (h *eaappHost) machineINI() string {
	return filepath.Join(h.prefix(), "pfx", "drive_c", "ProgramData", "EA Desktop", "machine.ini")
}

// client is where version's client installs.
func (h *eaappHost) client(version string) string {
	return filepath.Join(h.prefix(), "pfx", "drive_c", "Program Files", "Electronic Arts", "EA Desktop",
		version, "EA Desktop", "EADesktop.exe")
}

// installDir is the games volume as the EA app should see it.
func (h *eaappHost) installDir() string {
	return "Z:" + strings.ReplaceAll(h.games, "/", `\`) + `\`
}

func (h *eaappHost) write(path, body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *eaappHost) read(path string) string {
	h.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// run runs the real wrapper against the stub Proton and returns the calls,
// failing the test if the wrapper fails.
func (h *eaappHost) run(env []string, args ...string) string {
	h.t.Helper()
	calls, err := h.runErr(env, args...)
	if err != nil {
		h.t.Fatalf("eaapp: %v\n%s", err, calls)
	}
	return calls
}

func (h *eaappHost) runErr(env []string, args ...string) (string, error) {
	t := h.t
	t.Helper()
	if err := os.WriteFile(h.log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(eaapp)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.ReplaceAll(string(src), "/opt/proton-cachyos", h.proton)
	if patched == string(src) {
		t.Fatal("eaapp no longer runs /opt/proton-cachyos")
	}
	script := filepath.Join(h.dir, "eaapp")
	if err = os.WriteFile(script, []byte(patched), 0o600); err != nil { //nolint:gosec // script is under t.TempDir
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{script}, args...)...) //nolint:gosec // the wrapper under test
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(h.dir, "bin") + ":/usr/bin:/bin",
		"HOME=" + h.home, "LOG=" + h.log, "EAAPP_GAMES=" + h.games,
	}, env...)
	out, runErr := cmd.CombinedOutput()
	calls, err := os.ReadFile(h.log)
	if err != nil {
		t.Fatal(err)
	}
	return string(calls) + string(out), runErr
}

// --prepare creates the prefix with keyboard focus left to labwc and Wine's
// standalone tray window off, waits for Wine to write it out, and does
// nothing once that is done. With no client installed it writes no config.
func TestEAappPrepareCreatesPrefixOnce(t *testing.T) {
	h := newEAappHost(t)
	calls := h.run(nil, "--prepare")
	for _, want := range []string{
		`proton run reg add HKCU\Software\Wine\X11 Driver /v UseTakeFocus /d N /f xalia=0 fsr4=0 client=` + filepath.Join(h.home, ".local", "share", "Steam"),
		`proton run reg add HKCU\Software\Wine\Explorer /v ShowSystray /t REG_DWORD /d 0 /f`,
		"wineserver -w " + filepath.Join(h.prefix(), "pfx"),
		"prefix ready",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if calls = h.run(nil, "--prepare"); strings.Contains(calls, "proton") {
		t.Errorf("a prepared prefix was prepared again:\n%s", calls)
	}
	if _, err := os.Stat(h.machineINI()); !os.IsNotExist(err) {
		t.Errorf("--prepare wrote machine.ini with no client installed: %v", err)
	}
}

// A failing Proton never fails --prepare: init-eaapp must not hold the desktop.
func TestEAappPrepareFailureExitsZero(t *testing.T) {
	h := newEAappHost(t)
	if calls := h.run([]string{"PROTON_FAIL=1"}, "--prepare"); !strings.Contains(calls, "could not prepare") {
		t.Errorf("calls:\n%s", calls)
	}
}

// --prepare on an installed client (nothing runs before the desktop) moves
// EA's default install folder to the games volume.
func TestEAappPrepareSetsInstallDir(t *testing.T) {
	h := newEAappHost(t)
	h.write(h.client("13.847.2.6362"), "")
	h.write(h.machineINI(), "machine.machine_id=abc\r\nmachine.downloadinplacedir=C:\\Program Files\\EA Games\\\r\n")
	h.run(nil, "--prepare")
	want := "machine.machine_id=abc\r\nmachine.downloadinplacedir=" + h.installDir() + "\r\n"
	if got := h.read(h.machineINI()); got != want {
		t.Errorf("machine.ini = %q, want %q", got, want)
	}
}

// A desktop start never waits for the wineserver: with the EA app already
// running in the prefix, `wineserver -w` would hold the start until it exits.
func TestEAappStartNeverWaitsForWineserver(t *testing.T) {
	h := newEAappHost(t)
	h.write(h.client("13.847.2.6362"), "")
	calls := h.run([]string{"CLIENT_RUNNING=1"})
	if !strings.Contains(calls, "UseTakeFocus") || strings.Contains(calls, "wineserver") {
		t.Errorf("the start skipped the prefix fixes or waited on the wineserver:\n%s", calls)
	}
}

// The first start runs the image's installer quietly, with the client's own
// start held back and new games pointed at the games volume, then sets the
// install folder and starts the client it installed.
func TestEAappFirstStartInstallsThenStarts(t *testing.T) {
	h := newEAappHost(t)
	exe := h.client("13.847.2.6362")
	calls := h.run([]string{"INSTALL_CLIENT=" + exe}, "-silent")
	for _, want := range []string{
		"proton run /opt/eaapp/EAappInstaller.exe /quiet /norestart EAX_LAUNCH_CLIENT=0 EAX_DOWNLOAD_IN_PLACE_DIR=" + h.installDir() + " ",
		"proton run " + exe + " -silent",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if got, want := h.read(h.machineINI()), "machine.downloadinplacedir="+h.installDir()+"\n"; got != want {
		t.Errorf("machine.ini = %q, want %q", got, want)
	}
}

// With no games volume, the installer gets no install folder and none is set.
func TestEAappWithoutGamesVolumeKeepsEADefault(t *testing.T) {
	h := newEAappHost(t)
	exe := h.client("13.847.2.6362")
	if err := os.Remove(h.games); err != nil {
		t.Fatal(err)
	}
	calls := h.run([]string{"INSTALL_CLIENT=" + exe})
	if strings.Contains(calls, "EAX_DOWNLOAD_IN_PLACE_DIR") || !strings.Contains(calls, "proton run "+exe) {
		t.Errorf("calls:\n%s", calls)
	}
	if _, err := os.Stat(h.machineINI()); !os.IsNotExist(err) {
		t.Errorf("wrote machine.ini with no games volume: %v", err)
	}
}

// An installer that installs nothing fails the start, naming its log.
func TestEAappFailedInstallFails(t *testing.T) {
	h := newEAappHost(t)
	calls, err := h.runErr(nil)
	if err == nil || !strings.Contains(calls, "still not installed") || !strings.Contains(calls, "EA_app_") {
		t.Errorf("err %v, calls:\n%s", err, calls)
	}
}

// A second start while the installer runs starts no second installer.
func TestEAappStartsOneInstaller(t *testing.T) {
	h := newEAappHost(t)
	calls := h.run([]string{"SETUP_RUNNING=1"})
	if strings.Contains(calls, "EAappInstaller.exe /quiet") || !strings.Contains(calls, "installer is already running") {
		t.Errorf("calls:\n%s", calls)
	}
}

// The newest version folder wins (by version, not by text), and an install
// folder picked in the EA app's settings stays, as do its other settings,
// a byte-order mark and CRLF.
func TestEAappStartsNewestClientAndKeepsPickedFolder(t *testing.T) {
	h := newEAappHost(t)
	h.write(h.client("13.9.0.1"), "")
	h.write(h.client("13.10.0.1"), "")
	// The Windows link to the versioned folder: an empty directory on Linux.
	if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(h.client("x")))), "EA Desktop"), 0o755); err != nil {
		t.Fatal(err)
	}
	ini := "\ufeffmachine.machine_id=abc\r\nmachine.downloadinplacedir=D:\\EA\\\r\n"
	h.write(h.machineINI(), ini)
	calls := h.run(nil)
	if want := "proton run " + h.client("13.10.0.1") + " xalia"; !strings.Contains(calls, want) {
		t.Errorf("calls lack %q:\n%s", want, calls)
	}
	if got := h.read(h.machineINI()); got != ini {
		t.Errorf("machine.ini = %q, want it kept as %q", got, ini)
	}
}

// A machine.ini with no install folder gets one, keeping its other lines.
func TestEAappAddsInstallDirToMachineINI(t *testing.T) {
	h := newEAappHost(t)
	h.write(h.client("13.847.2.6362"), "")
	h.write(h.machineINI(), "machine.machine_id=abc\n")
	h.run(nil)
	if got, want := h.read(h.machineINI()), "machine.machine_id=abc\nmachine.downloadinplacedir="+h.installDir()+"\n"; got != want {
		t.Errorf("machine.ini = %q, want %q", got, want)
	}
}

// While a client runs, its config is left for it, and the start is handed to it.
func TestEAappLeavesRunningClientsConfig(t *testing.T) {
	h := newEAappHost(t)
	h.write(h.client("13.847.2.6362"), "")
	calls := h.run([]string{"CLIENT_RUNNING=1"})
	if !strings.Contains(calls, "proton run "+h.client("13.847.2.6362")) {
		t.Errorf("calls:\n%s", calls)
	}
	if _, err := os.Stat(h.machineINI()); !os.IsNotExist(err) {
		t.Errorf("wrote the running client's machine.ini: %v", err)
	}
}

// runInitEAapp runs the oneshot with root's tools stubbed, the games volume
// at games, and returns the stubs' calls.
func runInitEAapp(t *testing.T, games string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	writeStub(t, filepath.Join(dir, "getent"), `echo "abc:x:1000:1000::/config:/bin/bash"`)
	writeStub(t, filepath.Join(dir, "chown"), `echo "chown $*" >>"$LOG"`)
	writeStub(t, filepath.Join(dir, "s6-setuidgid"), `echo "as $1 HOME=$HOME: $2 $3" >>"$LOG"; exit 3`)
	cmd := exec.CommandContext(t.Context(), "bash", initEAapp)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "LOG=" + log, "EAAPP_GAMES=" + games}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("init-eaapp must never fail (a failed oneshot hangs the pod): %v\n%s", err, out)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(calls) + string(out)
}

// The oneshot makes the game directory for the desktop user, then prepares
// the prefix as that user; a failed prepare does not fail it.
func TestInitEAappMakesGamesDirAndPreparesAsUser(t *testing.T) {
	games := filepath.Join(t.TempDir(), "eaapp")
	calls := runInitEAapp(t, games)
	for _, want := range []string{"chown -h abc:abc " + games, "as abc HOME=/config: /usr/bin/eaapp --prepare", "timed out or failed"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if fi, err := os.Stat(games); err != nil || !fi.IsDir() {
		t.Errorf("games dir: %v %v", fi, err)
	}
}

// A planted link where the game directory goes is never followed by root,
// and an unmounted volume is skipped; the prefix is still prepared.
func TestInitEAappLeavesLinkAndMissingVolume(t *testing.T) {
	vol := t.TempDir()
	games := filepath.Join(vol, "eaapp")
	if err := os.Symlink("/etc", games); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{games, filepath.Join(vol, "missing", "eaapp")} {
		calls := runInitEAapp(t, g)
		if strings.Contains(calls, "chown") || !strings.Contains(calls, "--prepare") {
			t.Errorf("%s: calls:\n%s", g, calls)
		}
	}
}

// init-eaapp runs before the desktop starts, like init-battlenet.
func TestInitEAappRunsBeforeDesktop(t *testing.T) {
	for _, f := range []string{
		"root/etc/s6-overlay/s6-rc.d/init-eaapp/dependencies.d/init-config",
		"root/etc/s6-overlay/s6-rc.d/init-config-end/dependencies.d/init-eaapp",
		"root/etc/s6-overlay/s6-rc.d/user/contents.d/init-eaapp",
	} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
	}
	if b, err := os.ReadFile("root/etc/s6-overlay/s6-rc.d/init-eaapp/up"); err != nil ||
		strings.TrimSpace(string(b)) != "/etc/s6-overlay/s6-rc.d/init-eaapp/run" {
		t.Errorf("up = %q, %v", b, err)
	}
}

// The EA app's launcher and menu entries show the logo the build extracts
// from its pinned installer.
func TestEAappIconIsExtractedLogo(t *testing.T) {
	const icon = "/opt/eaapp/eaapp.png"
	dockerfile, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	desktop, err := os.ReadFile("root/usr/share/applications/eaapp.desktop")
	if err != nil {
		t.Fatal(err)
	}
	for what, want := range map[string]string{
		"pins the installer": `echo "${EAAPP_INSTALLER_SHA256}  /opt/eaapp/EAappInstaller.exe" | sha256sum -c -`,
		"ships it":           "COPY --from=eaapp /opt/eaapp /opt/eaapp",
		"extracts the icons": "wrestool -x -t 14 /opt/eaapp/EAappInstaller.exe",
		"extracts the logo":  "icotool -x -w 256 -o " + icon,
		"fails without one":  `has no 256px PNG icon" >&2; exit 1; }`,
		"makes it readable":  "chmod 0644 " + icon,
		"uses it in menus":   `<item label="EA app" icon="` + icon + `">`,
		"checks it is there": "test -f " + icon,
	} {
		if !strings.Contains(string(dockerfile), want) {
			t.Errorf("Dockerfile no longer %s (%q)", what, want)
		}
	}
	if !strings.Contains(string(desktop), "\nExec=/usr/bin/eaapp\n") || !strings.Contains(string(desktop), "\nIcon="+icon+"\n") {
		t.Errorf("eaapp.desktop does not run /usr/bin/eaapp with %s", icon)
	}
}
