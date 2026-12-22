package library

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const initDesktopMenu = "root/etc/s6-overlay/s6-rc.d/init-desktop-menu/run"

// oldLibraryRC is the rule the labwc-based Library images added to rc.xml.
const oldLibraryRC = `<windowRule identifier="*"><action name="Maximize" /></windowRule>
    <windowRule identifier="steam_proton" title="Battle.net Login"><action name="UnMaximize" /></windowRule>`

// runInitDesktopMenu runs the script on a home whose labwc and openbox config
// dirs hold files, and returns what is left in labwc's.
func runInitDesktopMenu(t *testing.T, files map[string]string) map[string]string {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("as root the script re-execs via s6-setuidgid; run as a non-root user (CI is)")
	}
	home := t.TempDir()
	conf := filepath.Join(home, ".config", "labwc")
	for name, data := range files {
		if err := os.MkdirAll(conf, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(conf, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "bash", initDesktopMenu)
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("init-desktop-menu must never fail (a failed oneshot hangs the pod): %v\n%s", err, out)
	}
	left := map[string]string{}
	entries, err := os.ReadDir(conf)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range entries {
		left[e.Name()] = readFile(t, filepath.Join(conf, e.Name()))
	}
	return left
}

// A home's menu.xml wins over the image's in /etc/xdg, and
// init-selkies-config restores it from menu.xml.bak, so an older image's copy
// of either would hide entries added since. Its rc.xml maximizes every window.
func TestInitDesktopMenuDropsAnOlderImagesConfig(t *testing.T) {
	left := runInitDesktopMenu(t, map[string]string{
		"menu.xml": "menu from the first start", "menu.xml.bak": "menu from the first start",
		"rc.xml": oldLibraryRC, "autostart": "/usr/bin/wrapped-steam",
	})
	if len(left) != 1 || left["autostart"] == "" {
		t.Errorf("home's labwc dir holds %v, want only autostart", left)
	}
}

func TestInitDesktopMenuKeepsAUsersWindowRules(t *testing.T) {
	const rc = `<windowRule identifier="mpv"><action name="Maximize" /></windowRule>`
	if left := runInitDesktopMenu(t, map[string]string{"rc.xml": rc}); left["rc.xml"] != rc {
		t.Errorf("rc.xml = %q, want the user's kept", left["rc.xml"])
	}
}

func TestInitDesktopMenuOnAFreshHome(t *testing.T) {
	if left := runInitDesktopMenu(t, nil); len(left) != 0 {
		t.Errorf("created %v", left)
	}
}

func TestInitDesktopMenuIsOrderedBeforeSelkiesConfig(t *testing.T) {
	for _, p := range []string{
		"root/etc/s6-overlay/s6-rc.d/init-selkies-config/dependencies.d/init-desktop-menu",
		"root/etc/s6-overlay/s6-rc.d/init-desktop-menu/dependencies.d/init-adduser",
		"root/etc/s6-overlay/s6-rc.d/user/contents.d/init-desktop-menu",
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
