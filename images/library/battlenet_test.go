package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	battlenet     = "root/usr/bin/battlenet"
	initBattlenet = "root/etc/s6-overlay/s6-rc.d/init-battlenet/run"
)

// battlenetHost runs /usr/bin/battlenet against a stub Proton.
type battlenetHost struct{ *protonHost }

func newBattlenetHost(t *testing.T) *battlenetHost {
	t.Helper()
	return &battlenetHost{newProtonHost(t, battlenet, "BATTLENET_GAMES", "battlenet", "",
		`case "$*" in *Setup*) [ -n "$SETUP_RUNNING" ] ;; *) [ -n "$CLIENT_RUNNING" ] ;; esac`)}
}

func (h *battlenetHost) prefix() string { return filepath.Join(h.home, ".local", "share", "battlenet") }

func (h *battlenetHost) config() string {
	return filepath.Join(h.prefix(), "pfx", "drive_c", "users", "steamuser", "AppData", "Roaming", "Battle.net", "Battle.net.config")
}

func (h *battlenetHost) client() string {
	return filepath.Join(h.prefix(), "pfx", "drive_c", "Program Files (x86)", "Battle.net", "Battle.net.exe")
}

// battlenetConfig is the part of Battle.net.config the wrapper sets, plus
// settings it must keep.
type battlenetConfig struct {
	Client struct {
		HardwareAcceleration string
		AutoLogin            string
		Install              struct{ DefaultInstallPath string }
	}
	WoW map[string]any `json:"wow"`
}

func (h *battlenetHost) readConfig() battlenetConfig {
	h.t.Helper()
	b, err := os.ReadFile(h.config())
	if err != nil {
		h.t.Fatal(err)
	}
	var c battlenetConfig
	if err = json.Unmarshal(b, &c); err != nil {
		h.t.Fatalf("%v\n%s", err, b)
	}
	return c
}

// --prepare creates the prefix with keyboard focus left to labwc and Wine's
// standalone tray window off, waits for Wine to write it out, and does
// nothing once that is done.
func TestBattlenetPrepareCreatesPrefixOnce(t *testing.T) {
	h := newBattlenetHost(t)
	h.prepareCreatesPrefixOnce(h.prefix())
	if _, err := os.Stat(h.config()); !os.IsNotExist(err) {
		t.Errorf("--prepare touched Battle.net's config: %v", err)
	}
}

// A desktop start on an unprepared prefix still sets the value, but never
// waits for the wineserver: with Battle.net already running in the prefix,
// `wineserver -w` would hold the start until the client exits.
func TestBattlenetStartNeverWaitsForWineserver(t *testing.T) {
	h := newBattlenetHost(t)
	calls := h.run([]string{"CLIENT_RUNNING=1"})
	for _, want := range []string{
		`proton run reg add HKCU\Software\Wine\X11 Driver /v UseTakeFocus /d N /f`,
		`proton run reg add HKCU\Software\Wine\Explorer /v ShowSystray /t REG_DWORD /d 0 /f`,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("the start lacks %q:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "wineserver") || strings.Contains(calls, "could not prepare") {
		t.Errorf("the start waited on the wineserver or reported a failed prepare:\n%s", calls)
	}
}

// A failed prepare on a desktop start is reported, and Battle.net starts anyway.
func TestBattlenetStartReportsFailedPrepare(t *testing.T) {
	h := newBattlenetHost(t)
	calls := h.run([]string{"PROTON_REG_FAIL=1"})
	for _, want := range []string{"could not prepare", "starting anyway", "proton run /opt/battlenet/Battle.net-Setup.exe"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
}

// A prefix prepared before ShowSystray (keyboard focus only) gets it: its
// tray window showed as a full-screen white window in the Library.
func TestBattlenetPrepareTurnsOffTrayWindowInOldPrefix(t *testing.T) {
	h := newBattlenetHost(t)
	pfx := filepath.Join(h.prefix(), "pfx")
	if err := os.MkdirAll(pfx, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pfx, "user.reg"), []byte("\"UseTakeFocus\"=\"N\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := h.run(nil, "--prepare")
	if want := "ShowSystray /t REG_DWORD /d 0"; !strings.Contains(calls, want) || !strings.Contains(calls, "prefix ready") {
		t.Errorf("calls lack %q or readiness:\n%s", want, calls)
	}
}

// A failing Proton never fails --prepare: init-battlenet must not hold the desktop.
func TestBattlenetPrepareFailureExitsZero(t *testing.T) {
	h := newBattlenetHost(t)
	if calls := h.run([]string{"PROTON_FAIL=1"}, "--prepare"); !strings.Contains(calls, "could not prepare") {
		t.Errorf("calls:\n%s", calls)
	}
}

// The first start runs the image's installer, after turning hardware
// acceleration off and pointing new installs at the games volume.
func TestBattlenetFirstStartInstalls(t *testing.T) {
	h := newBattlenetHost(t)
	calls := h.run(nil)
	if want := `proton run /opt/battlenet/Battle.net-Setup.exe --lang=enUS --installpath=C:\Program Files (x86)\Battle.net`; !strings.Contains(calls, want) {
		t.Errorf("calls lack %q:\n%s", want, calls)
	}
	client := h.readConfig().Client
	if client.HardwareAcceleration != "false" {
		t.Errorf("HardwareAcceleration %q", client.HardwareAcceleration)
	}
	if p := client.Install.DefaultInstallPath; p != "Z:"+h.games+"/" {
		t.Errorf("DefaultInstallPath %v, want Z:%s/", p, h.games)
	}
}

// An installed client is started with the arguments; the config keeps its
// other settings and a user-chosen install folder, and acceleration stays off.
func TestBattlenetStartsInstalledClientAndKeepsSettings(t *testing.T) {
	h := newBattlenetHost(t)
	for path, body := range map[string]string{
		h.client(): "",
		h.config(): "\ufeff" + `{"Client":{"HardwareAcceleration":"true","AutoLogin":"true","Install":{"DefaultInstallPath":"D:/Blizzard/"}},"wow":{"Region":"US"}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := h.run(nil, "--exec=launch WoW")
	if want := "proton run " + h.client() + " --exec=launch WoW"; !strings.Contains(calls, want) {
		t.Errorf("calls lack %q:\n%s", want, calls)
	}
	c := h.readConfig()
	if c.Client.HardwareAcceleration != "false" || c.Client.AutoLogin != "true" ||
		c.Client.Install.DefaultInstallPath != "D:/Blizzard/" || c.WoW["Region"] != "US" {
		t.Errorf("config %v", c)
	}
}

// While a client runs, its config is left for it (it rewrites it on exit),
// and the start is handed to it.
func TestBattlenetLeavesRunningClientsConfig(t *testing.T) {
	h := newBattlenetHost(t)
	if err := os.MkdirAll(filepath.Dir(h.client()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.client(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := h.run([]string{"CLIENT_RUNNING=1"})
	if !strings.Contains(calls, "proton run "+h.client()) {
		t.Errorf("calls:\n%s", calls)
	}
	if _, err := os.Stat(h.config()); !os.IsNotExist(err) {
		t.Errorf("wrote the running client's config: %v", err)
	}
}

// A config that is not a JSON object is left alone, and Battle.net still starts.
func TestBattlenetLeavesUnreadableConfig(t *testing.T) {
	h := newBattlenetHost(t)
	if err := os.MkdirAll(filepath.Dir(h.config()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.config(), []byte(`["x"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := h.run(nil)
	if !strings.Contains(calls, "could not update") || !strings.Contains(calls, "Battle.net-Setup.exe") {
		t.Errorf("calls:\n%s", calls)
	}
	if b, _ := os.ReadFile(h.config()); string(b) != `["x"]` {
		t.Errorf("config rewritten: %s", b)
	}
}

func runInitBattlenet(t *testing.T, games string) string {
	t.Helper()
	return runInitOneshot(t, initBattlenet, "BATTLENET_GAMES", games)
}

// The oneshot makes the game directory for the desktop user, then prepares
// the prefix as that user; a failed prepare does not fail it.
func TestInitBattlenetMakesGamesDirAndPreparesAsUser(t *testing.T) {
	games := filepath.Join(t.TempDir(), "battlenet")
	calls := runInitBattlenet(t, games)
	for _, want := range []string{"chown -h abc:abc " + games, "as abc HOME=/config: /usr/bin/battlenet --prepare", "timed out or failed"} {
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
func TestInitBattlenetLeavesLinkAndMissingVolume(t *testing.T) {
	vol := t.TempDir()
	games := filepath.Join(vol, "battlenet")
	if err := os.Symlink("/etc", games); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{games, filepath.Join(vol, "missing", "battlenet")} {
		calls := runInitBattlenet(t, g)
		if strings.Contains(calls, "chown") || !strings.Contains(calls, "--prepare") {
			t.Errorf("%s: calls:\n%s", g, calls)
		}
	}
}

// A second start while the installer runs starts no second installer.
func TestBattlenetStartsOneInstaller(t *testing.T) {
	h := newBattlenetHost(t)
	calls := h.run([]string{"SETUP_RUNNING=1"})
	if strings.Contains(calls, "Battle.net-Setup.exe --lang") || !strings.Contains(calls, "installer is already running") {
		t.Errorf("calls:\n%s", calls)
	}
}

// Battle.net's launcher and menu entries show the logo the build extracts from
// its installer, not a generic gamepad.
func TestBattlenetIconIsExtractedLogo(t *testing.T) {
	const icon = "/opt/battlenet/battlenet.png"
	dockerfile, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	desktop, err := os.ReadFile("root/usr/share/applications/battlenet.desktop")
	if err != nil {
		t.Fatal(err)
	}
	for what, want := range map[string]string{
		"extracts the icons": "wrestool -x -t 14 /opt/battlenet/Battle.net-Setup.exe",
		"extracts the logo":  "icotool -x -w 256 -o " + icon,
		"checks it is a PNG": `/opt/battlenet/battlenet.png 2>/dev/null | tail -c 3)" = PNG ] ||`,
		"fails without one":  `has no 256px PNG icon" >&2; exit 1; }`,
		// The desktop user must read it, or the menus show no icon.
		"makes it readable":  "chmod 0644 " + icon,
		"uses it in menus":   `<item label="Battle.net" icon="` + icon + `">`,
		"checks it is there": "test -f " + icon,
	} {
		if !strings.Contains(string(dockerfile), want) {
			t.Errorf("Dockerfile no longer %s (%q)", what, want)
		}
	}
	if !strings.Contains(string(desktop), "\nIcon="+icon+"\n") {
		t.Errorf("battlenet.desktop does not use %s", icon)
	}
}
