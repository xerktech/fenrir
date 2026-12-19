package library

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// protonHost is a desktop home, a games volume and a stub Proton for a
// launcher wrapper (/usr/bin/battlenet, /usr/bin/eaapp): `run reg add` writes
// the value into the prefix's user.reg, as Wine does, and every call is logged.
type protonHost struct {
	t                             *testing.T
	dir, home, games, log, proton string
	// script is the wrapper under test; gamesEnv names its games directory.
	script, gamesEnv string
}

// newProtonHost sets up the host; protonExtra runs in the stub Proton after
// the registry handling, and pgrep is the stub pgrep's body.
func newProtonHost(t *testing.T, script, gamesEnv, gamesDir, protonExtra, pgrep string) *protonHost {
	t.Helper()
	dir := t.TempDir()
	h := &protonHost{t: t, dir: dir, home: filepath.Join(dir, "home"),
		games: filepath.Join(dir, "games", gamesDir), log: filepath.Join(dir, "log"),
		proton: filepath.Join(dir, "proton-cachyos"), script: script, gamesEnv: gamesEnv}
	for _, d := range []string{filepath.Join(dir, "bin"), filepath.Join(h.proton, "files", "bin"), h.home, h.games} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// printf, not sh's echo: echo would expand the backslashes of Windows paths.
	writeStub(t, filepath.Join(h.proton, "proton"), `printf '%s\n' "proton $* xalia=$PROTON_USE_XALIA fsr4=$PROTON_FSR4_UPGRADE client=$STEAM_COMPAT_CLIENT_INSTALL_PATH" >>"$LOG"
[ -n "$PROTON_FAIL" ] && exit 1
[ -n "$PROTON_REG_FAIL" ] && [ "$2" = reg ] && exit 1
if [ "$2" = reg ]; then
  mkdir -p "$STEAM_COMPAT_DATA_PATH/pfx"
  case "$*" in
  *UseTakeFocus*) echo '"UseTakeFocus"="N"' ;;
  *ShowSystray*) echo '"ShowSystray"=dword:00000000' ;;
  esac >>"$STEAM_COMPAT_DATA_PATH/pfx/user.reg"
fi
`+protonExtra+`
exit 0`)
	writeStub(t, filepath.Join(h.proton, "files", "bin", "wineserver"), `echo "wineserver $* $WINEPREFIX" >>"$LOG"`)
	writeStub(t, filepath.Join(dir, "bin", "pgrep"), pgrep)
	return h
}

// run runs the real wrapper against the stub Proton and returns the calls,
// failing the test if the wrapper fails.
func (h *protonHost) run(env []string, args ...string) string {
	h.t.Helper()
	calls, err := h.runErr(env, args...)
	if err != nil {
		h.t.Fatalf("%s: %v\n%s", h.script, err, calls)
	}
	return calls
}

func (h *protonHost) runErr(env []string, args ...string) (string, error) {
	t := h.t
	t.Helper()
	if err := os.WriteFile(h.log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(h.script)
	if err != nil {
		t.Fatal(err)
	}
	patched := strings.ReplaceAll(string(src), "/opt/proton-cachyos", h.proton)
	if patched == string(src) {
		t.Fatalf("%s no longer runs /opt/proton-cachyos", h.script)
	}
	script := filepath.Join(h.dir, filepath.Base(h.script))
	if err = os.WriteFile(script, []byte(patched), 0o600); err != nil { //nolint:gosec // script is under t.TempDir
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{script}, args...)...) //nolint:gosec // the wrapper under test
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(h.dir, "bin") + ":/usr/bin:/bin",
		"HOME=" + h.home, "LOG=" + h.log, h.gamesEnv + "=" + h.games,
	}, env...)
	out, runErr := cmd.CombinedOutput()
	calls, err := os.ReadFile(h.log)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		runErr = fmt.Errorf("running %s: %w", h.script, runErr)
	}
	return string(calls) + string(out), runErr
}

// runInitOneshot runs an init-<launcher> oneshot with root's tools stubbed,
// its games directory (named by gamesEnv) at games, and returns the stubs' calls.
func runInitOneshot(t *testing.T, script, gamesEnv, games string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	writeStub(t, filepath.Join(dir, "getent"), `echo "abc:x:1000:1000::/config:/bin/bash"`)
	writeStub(t, filepath.Join(dir, "chown"), `echo "chown $*" >>"$LOG"`)
	writeStub(t, filepath.Join(dir, "s6-setuidgid"), `echo "as $1 HOME=$HOME: $2 $3" >>"$LOG"; exit 3`)
	cmd := exec.CommandContext(t.Context(), "bash", script)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "LOG=" + log, gamesEnv + "=" + games}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s must never fail (a failed oneshot hangs the pod): %v\n%s", script, err, out)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(calls) + string(out)
}

// prepareCreatesPrefixOnce runs --prepare twice: the first creates the prefix
// with keyboard focus left to labwc and Wine's standalone tray window off and
// waits for Wine to write it out; the second does nothing.
func (h *protonHost) prepareCreatesPrefixOnce(prefix string) {
	t := h.t
	t.Helper()
	calls := h.run(nil, "--prepare")
	for _, want := range []string{
		`proton run reg add HKCU\Software\Wine\X11 Driver /v UseTakeFocus /d N /f xalia=0 fsr4=0 client=` + filepath.Join(h.home, ".local", "share", "Steam"),
		`proton run reg add HKCU\Software\Wine\Explorer /v ShowSystray /t REG_DWORD /d 0 /f`,
		"wineserver -w " + filepath.Join(prefix, "pfx"),
		"prefix ready",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
	if calls = h.run(nil, "--prepare"); strings.Contains(calls, "proton") {
		t.Errorf("a prepared prefix was prepared again:\n%s", calls)
	}
}
