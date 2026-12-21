package gownvidia32

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const launchEAapp = "root/opt/direwolf/launch-eaapp"

// stubEAProton stands in for Proton. `run <EADesktop.exe>` is the client: it
// listens on $EAAPP_LSX_PORT after $CLIENT_UP_AFTER seconds (never with
// $CLIENT_NEVER_UP) and stays up until wineserver -k. `run <EALauncher.exe>
// origin2://...` starts a fake game process, whose command line is Wine's for
// the game, for $GAME_SECONDS (none if unset), $GAME_DELAY seconds after the
// launch. With $IGNORE_FIRST it ignores the first launch.
//
// It logs each argument in brackets, so a call split or joined differently
// from the script's quoting shows in the log.
const stubEAProton = `#!/bin/sh
printf 'proton' >>"$STUB_LOG"
printf ' [%s]' "$@" >>"$STUB_LOG"
echo >>"$STUB_LOG"
case "$*" in
*origin2://*)
  if [ -n "${IGNORE_FIRST:-}" ] && [ ! -f "$STUB_DIR/ignored" ]; then
    touch "$STUB_DIR/ignored"
  elif [ -n "${GAME_SECONDS:-}" ]; then
    bash -c 'sleep "$2"; exec -a "$0" sleep "$1"' \
      "${GAME_ARGV0:-Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe}" \
      "$GAME_SECONDS" "${GAME_DELAY:-0}" &
    echo $! >"$STUB_DIR/game.pid"
  fi
  # EALaunchHelper.exe stays up after delivering the launch.
  [ -n "${EXEC_STAYS_UP:-}" ] && exec sleep 600
  # One that ignores TERM as well. One process, no children: an orphan left by
  # the KILL would hold the test's output pipe open where no PID namespace
  # reaps it (GitHub's runners refuse unprivileged user namespaces).
  [ -n "${EXEC_IGNORES_TERM:-}" ] && exec python3 -c 'import signal, time
signal.signal(signal.SIGTERM, signal.SIG_IGN)
time.sleep(600)' ;;
*)
  echo "client VKD3D_SHADER_CACHE_PATH=${VKD3D_SHADER_CACHE_PATH:-} DXVK_STATE_CACHE_PATH=${DXVK_STATE_CACHE_PATH:-}" >>"$STUB_LOG"
  [ -n "${CLIENT_EXITS:-}" ] && exit 0
  echo $$ >"$STUB_DIR/client.pid"
  [ -n "${CLIENT_NEVER_UP:-}" ] && exec sleep 600
  exec python3 -c '
import socket, sys, time
time.sleep(float(sys.argv[1]))
s = socket.socket()
s.bind(("127.0.0.1", int(sys.argv[2])))
s.listen()
open(sys.argv[3], "w").close()
time.sleep(600)
' "${CLIENT_UP_AFTER:-1}" "$EAAPP_LSX_PORT" "$STUB_DIR/up" ;;
esac
`

// eaappVersions are the client's versioned folders the test installs. The
// newest by version, not by name, is the one run.
var eaappVersions = []string{"13.9.0.100", "13.847.2.6362"}

// eaappClientDir is the newest installed version's folder in a prefix.
func eaappClientDir(prefix string) string {
	return filepath.Join(prefix, "pfx", "drive_c", "Program Files", "Electronic Arts", "EA Desktop",
		"13.847.2.6362", "EA Desktop")
}

// runLaunchEAapp runs the real script against a stub Proton, as if in a
// user-namespaced App pod with the EA app installed in the home's prefix and
// Battlefront II on the games volume. Decoys work as for runLaunchBattlenet.
func runLaunchEAapp(t *testing.T, install bool, args []string, env ...string) battlenetRun {
	t.Helper()
	stub := t.TempDir()
	stubs := map[string]string{"proton": stubEAProton, "files/bin/wineserver": stubWineserver,
		"bin/killall": stubKillall, "bin/swaymsg": stubSwaymsg}
	for _, dir := range []string{"files/bin", "bin"} {
		if err := os.MkdirAll(filepath.Join(stub, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(stub, name), []byte(body), 0o755); err != nil { //nolint:gosec // test stubs must be executable
			t.Fatal(err)
		}
	}
	uidMap := filepath.Join(stub, "uid_map")
	if err := os.WriteFile(uidMap, []byte("         0     100000      65536\n"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	home := t.TempDir()
	r := battlenetRun{home: home, prefix: filepath.Join(home, ".local", "share", "eaapp"),
		log: filepath.Join(stub, "log")}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
	}
	if install {
		for _, v := range eaappVersions {
			dir := filepath.Join(filepath.Dir(filepath.Dir(eaappClientDir(r.prefix))), v, "EA Desktop")
			write(filepath.Join(dir, "EADesktop.exe"))
			write(filepath.Join(dir, "EALauncher.exe"))
		}
		// The Windows link to the versioned folder: an empty directory here,
		// "EA Desktop" with a private-use character Wine maps a reserved one to.
		link := "EA Desktop" + string(rune(0xf03f))
		if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(eaappClientDir(r.prefix))), link), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	games := filepath.Join(home, "games")
	write(filepath.Join(games, "STAR WARS Battlefront II", "starwarsbattlefrontii.exe"))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var decoys strings.Builder
	env = slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		d, ok := strings.CutPrefix(e, decoyEnv)
		if ok {
			decoys.WriteString(d + "\n")
		}
		return ok
	})
	decoyFile := filepath.Join(stub, "decoys")
	if err := os.WriteFile(decoyFile, []byte(decoys.String()), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	argv := append([]string{"bash", "-c", withDecoys, "with-decoys", decoyFile, launchEAapp}, args...)
	if pidNamespaceWorks() {
		argv = append([]string{"unshare", "-Upfr", "--mount-proc", "--kill-child"}, argv...)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the script under test
	cmd.WaitDelay = time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	defer func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	cmd.Env = append([]string{"PATH=" + filepath.Join(stub, "bin") + ":" + os.Getenv("PATH"), "HOME=" + home,
		"SWAY_STOP_ON_APP_EXIT=yes", "EAAPP_GAMES=" + games,
		"STUB_LOG=" + r.log, "STUB_DIR=" + stub,
		"EAAPP_PROTON=" + filepath.Join(stub, "proton"), "EAAPP_UID_MAP=" + uidMap,
		"EAAPP_LSX_PORT=" + freePort(t), "EAAPP_SETTLE=0", "EAAPP_READY_WAIT=10",
		"EAAPP_RESEND_INTERVAL=30", "EAAPP_LAUNCH_TIMEOUT=45"}, env...)
	out, err := cmd.CombinedOutput()
	r.out = string(out)
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		r.code = exitErr.ExitCode()
	case err != nil:
		t.Fatalf("launch-eaapp: %v\n%s", err, out)
	}
	if ctx.Err() != nil {
		t.Fatalf("launch-eaapp did not exit\n%s", out)
	}
	return r
}

func TestLaunchEAappPlaysTheGameThenStopsTheClient(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3")
	if r.code != 0 || !strings.Contains(r.out, "swbf2 is running") {
		t.Fatalf("exit %d, want 0 with the game seen\n%s", r.code, r.out)
	}
	dir := eaappClientDir(r.prefix)
	want := []string{
		"proton [run] [" + filepath.Join(dir, "EADesktop.exe") + "]",
		"client VKD3D_SHADER_CACHE_PATH=" + filepath.Join(r.home, ".cache", "vkd3d-proton", "eaapp-swbf2") +
			" DXVK_STATE_CACHE_PATH=" + filepath.Join(r.home, ".cache", "dxvk", "eaapp-swbf2"),
		"proton [run] [" + filepath.Join(dir, "EALauncher.exe") + "] [origin2://game/launch?offerIds=1035052]",
		"wineserver -k WINEPREFIX=" + filepath.Join(r.prefix, "pfx"),
	}
	if calls := r.calls(t); !slices.Equal(calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(r.out, "does not look installed") {
		t.Errorf("warned an installed game is missing\n%s", r.out)
	}
}

// A repeated launch may start a second copy of the game: one launch once the
// client is up, even when the game is slow to appear.
func TestLaunchEAappLaunchesOnceTheClientIsUp(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "GAME_DELAY=6",
		"CLIENT_UP_AFTER=3", "EAAPP_RESEND_INTERVAL=40")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if n := strings.Count(r.out, "sent launch "); n != 1 || !strings.Contains(r.out, "the EA app is up") {
		t.Errorf("%d launches, want 1 after the client is up\n%s", n, r.out)
	}
}

func TestLaunchEAappResendsAnIgnoredLaunch(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "IGNORE_FIRST=1",
		"EAAPP_RESEND_INTERVAL=3")
	if r.code != 0 || strings.Count(r.out, "sent launch ") != 2 {
		t.Fatalf("exit %d, want 0 after a second launch\n%s", r.code, r.out)
	}
}

func TestLaunchEAappLaunchesAnywayAfterTheReadyWait(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "CLIENT_NEVER_UP=1",
		"EAAPP_READY_WAIT=2")
	if r.code != 0 || !strings.Contains(r.out, "not seen up within 2s; launching anyway") {
		t.Fatalf("exit %d, want 0 after launching anyway\n%s", r.code, r.out)
	}
}

// EALaunchHelper.exe stays up after a launch; it must neither stall the wait
// nor keep the session up after the game.
func TestLaunchEAappOutlivesStuckLaunchWrappers(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "EXEC_STAYS_UP=1")
	if r.code != 0 || !strings.Contains(r.out, "swbf2 exited; stopping the EA app") {
		t.Fatalf("exit %d, want 0 after the game\n%s", r.code, r.out)
	}
}

// Nor one that ignores TERM: it is killed, the session ends.
func TestLaunchEAappKillsLaunchWrappersIgnoringTerm(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "EXEC_IGNORES_TERM=1")
	if r.code != 0 || !strings.Contains(r.out, "swbf2 exited; stopping the EA app") {
		t.Fatalf("exit %d, want 0 after the game\n%s", r.code, r.out)
	}
}

func TestLaunchEAappEndsWhenTheGameNeverStarts(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "EAAPP_LAUNCH_TIMEOUT=3")
	if r.code != 1 || !strings.Contains(r.out, "did not start within 3s") {
		t.Fatalf("exit %d, want 1 saying why\n%s", r.code, r.out)
	}
	calls := r.calls(t)
	if n := len(calls); n < 2 || !strings.HasPrefix(calls[n-2], "wineserver -k ") || calls[n-1] != "killall sway" {
		t.Errorf("calls %q, want wineserver -k then killall sway", calls)
	}
}

func TestLaunchEAappEndsWhenTheClientExits(t *testing.T) {
	r := runLaunchEAapp(t, true, nil, "EAAPP_PRODUCT=swbf2", "CLIENT_EXITS=1")
	if r.code != 1 || !strings.Contains(r.out, "the EA app exited before swbf2 started") {
		t.Fatalf("exit %d, want 1 for the client exiting\n%s", r.code, r.out)
	}
	if calls := r.calls(t); calls[len(calls)-1] != "killall sway" {
		t.Errorf("calls %q, want the session ended", calls)
	}
}

func TestLaunchEAappLeavesSwayAloneOutsideSway(t *testing.T) {
	r := runLaunchEAapp(t, false, []string{"swbf2"}, "SWAY_STOP_ON_APP_EXIT=")
	if r.code != 1 {
		t.Fatalf("exit %d, want 1\n%s", r.code, r.out)
	}
	if calls := r.calls(t); calls != nil {
		t.Errorf("calls %q, want none", calls)
	}
}

func TestLaunchEAappNeedsTheClientInstalled(t *testing.T) {
	r := runLaunchEAapp(t, false, []string{"swbf2"})
	if r.code != 1 || !strings.Contains(r.out, "install it from the Library") {
		t.Fatalf("exit %d, want 1 for a missing install\n%s", r.code, r.out)
	}
	if calls := r.calls(t); !slices.Equal(calls, []string{"killall sway"}) {
		t.Errorf("calls %q, want only the session ended", calls)
	}
}

// The product picks an offer id for the client's command line and a process
// pattern: only listed ones run.
func TestLaunchEAappRefusesUnknownProducts(t *testing.T) {
	for _, product := range []string{"", "SWBF2", "swbf2 ", "swbf2;id", "1035052", ".*",
		"swbf2&offerIds=1"} {
		r := runLaunchEAapp(t, true, []string{product}, "GAME_SECONDS=3")
		if r.code != 2 {
			t.Errorf("product %q: exit %d, want 2\n%s", product, r.code, r.out)
		}
		if calls := r.calls(t); !slices.Equal(calls, []string{"killall sway"}) {
			t.Errorf("product %q: calls %q, want only the session ended", product, calls)
		}
	}
}

func TestLaunchEAappRefusesBadTimings(t *testing.T) {
	for _, env := range []string{"EAAPP_LAUNCH_TIMEOUT=0", "EAAPP_LAUNCH_TIMEOUT=$(id)",
		"EAAPP_RESEND_INTERVAL=-1", "EAAPP_RESEND_INTERVAL=1.5", "EAAPP_LSX_PORT=lsx",
		"EAAPP_READY_WAIT=0", "EAAPP_SETTLE=-1", "EAAPP_SETTLE=08", "EAAPP_LSX_PORT=65536"} {
		if r := runLaunchEAapp(t, true, []string{"swbf2"}, env); r.code != 2 {
			t.Errorf("%s: exit %d, want 2\n%s", env, r.code, r.out)
		}
	}
}

// In the host user namespace the pod may be host-networked, where the EA
// app's 127.0.0.1 listeners would be the node's (XERK-4873).
func TestLaunchEAappRefusesTheHostUserNamespace(t *testing.T) {
	dir := t.TempDir()
	// The host's identity map, and an unreadable (missing) one: both refused.
	for name, content := range map[string]string{"host": "         0          0 4294967295\n", "missing": ""} {
		uidMap := filepath.Join(dir, name)
		if content != "" {
			if err := os.WriteFile(uidMap, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "EAAPP_UID_MAP="+uidMap)
		if r.code != 2 || !strings.Contains(r.out, "requireAppPod") ||
			!slices.Equal(r.calls(t), []string{"killall sway"}) {
			t.Errorf("%s map: exit %d, calls %q; want 2 naming requireAppPod, only the session ended\n%s",
				name, r.code, r.calls(t), r.out)
		}
	}
}

// Wine shows the game by the path it was started with: either slash, any
// case, with or without arguments.
func TestLaunchEAappSeesTheGameByEitherPath(t *testing.T) {
	for _, argv0 := range []string{
		`Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe`,
		`Z:/games/eaapp/STAR WARS Battlefront II/StarWarsBattlefrontII.exe -dataPath x`,
		`starwarsbattlefrontii.exe`,
	} {
		r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "GAME_ARGV0="+argv0)
		if r.code != 0 || !strings.Contains(r.out, "swbf2 is running") {
			t.Errorf("%s: exit %d, want the game seen\n%s", argv0, r.code, r.out)
		}
	}
}

// Other processes whose command lines name the game, and Proton's wrappers
// around it, are not the game (with no game started, the launch times out).
func TestLaunchEAappIgnoresLookalikeProcesses(t *testing.T) {
	env := append(make([]string, 0, 8), "EAAPP_LAUNCH_TIMEOUT=3")
	for _, argv0 := range []string{
		`bash Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe`,
		`Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe.bak`,
		`Z:\games\eaapp\STAR WARS Battlefront II\xstarwarsbattlefrontii.exe`,
		`C:\Program Files\Electronic Arts\EA Desktop\EA Desktop\EALaunchHelper.exe -game Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe`,
		`c:\windows\system32\steam.exe Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe`,
		`/opt/proton-cachyos/files/lib/wine/x86_64-unix/wine-preloader /opt/proton-cachyos/files/lib/wine c:\windows\system32\steam.exe /games/eaapp/STAR WARS Battlefront II/starwarsbattlefrontii.exe`,
	} {
		env = append(env, decoy("", argv0))
	}
	r := runLaunchEAapp(t, true, []string{"swbf2"}, env...)
	if r.code != 1 {
		t.Fatalf("exit %d, want 1: a lookalike counted as the game\n%s", r.code, r.out)
	}
}

// Guards the decoy plumbing: a decoy with the game's own command line is the
// game, so lookalike decoys that never started cannot pass vacuously.
func TestLaunchEAappDecoysRun(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "EAAPP_LAUNCH_TIMEOUT=30",
		decoyFor("", `Z:\games\eaapp\STAR WARS Battlefront II\starwarsbattlefrontii.exe`, 4))
	if r.code != 0 || !strings.Contains(r.out, "swbf2 is running") {
		t.Fatalf("exit %d, want the decoy seen as the game\n%s", r.code, r.out)
	}
}

// Under sway the client's and Wine's desktop windows go to the scratchpad
// while the game runs; never the game's own or one already there.
func TestLaunchEAappMovesOtherWindowsOutOfTheGamesWay(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "GAME_SECONDS=3", "SWAYSOCK=/run/sway.sock")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	moved := map[string]bool{}
	for _, c := range r.calls(t) {
		if id, ok := strings.CutPrefix(c, "swaymsg [con_id="); ok {
			id, _, _ = strings.Cut(id, "]")
			moved[id] = true
			if !strings.HasSuffix(c, "] move scratchpad SWAYSOCK=/run/sway.sock") {
				t.Errorf("unexpected sway command %q", c)
			}
		}
	}
	if !moved["101"] || !moved["102"] || moved["103"] || moved["104"] {
		t.Errorf("moved %v, want windows 101 and 102 only\n%q", moved, r.calls(t))
	}
}

func TestLaunchEAappWarnsGameNotInstalled(t *testing.T) {
	r := runLaunchEAapp(t, true, []string{"swbf2"}, "EAAPP_LAUNCH_TIMEOUT=2", "EAAPP_GAMES=/nonexistent")
	if !strings.Contains(r.out, "swbf2 does not look installed in /nonexistent") {
		t.Errorf("no warning for a missing game\n%s", r.out)
	}
}

func TestEAappImageStartsLaunchEAapp(t *testing.T) {
	stage := dockerfileStage(t, "game-session AS eaapp")
	for _, line := range []string{
		"COPY --chmod=755 root/opt/direwolf/launch-eaapp /opt/direwolf/launch-eaapp",
		"COPY --chmod=755 root/opt/gow/eaapp-startup-app.sh /opt/gow/startup-app.sh",
		// The Library's pin (TestBattlenetProtonMatchesLibrary): one prefix, one Proton.
		"COPY --from=proton-cachyos /opt/proton-cachyos /opt/proton-cachyos",
	} {
		if !strings.Contains(stage, "\n"+line+"\n") {
			t.Errorf("eaapp stage lacks %q", line)
		}
	}
	startup, err := os.ReadFile("root/opt/gow/eaapp-startup-app.sh")
	if err != nil {
		t.Fatal(err)
	}
	// sway's exec line is a shell line: nothing from the App's env may join it.
	if !strings.HasSuffix(string(startup), "\nlauncher /opt/direwolf/launch-eaapp\n") {
		t.Error("eaapp-startup-app.sh must end with a bare `launcher /opt/direwolf/launch-eaapp`")
	}
}

// The EA app's stored sign-in decrypts only under the machine id it was made
// under (XERK-4878): Wine reports /var/lib/dbus/machine-id as the machine
// UUID to a non-root user. The session runs the Library's prefix, so the
// eaapp stage pins the Library's id; both write /etc/machine-id too.
func TestEAappMachineIDMatchesLibrary(t *testing.T) {
	pin := regexp.MustCompile(`(?m)^ARG MACHINE_ID=([0-9a-f]{32})$`)
	write := `RUN mkdir -p /var/lib/dbus && printf '%s\n' "${MACHINE_ID}" | tee /etc/machine-id > /var/lib/dbus/machine-id`
	library, err := os.ReadFile("../library/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The Library's id is set in its final stage, the one its pods run.
	libStages := strings.Split(string(library), "\nFROM ")
	libFinal := libStages[len(libStages)-1]
	ids := make([]string, 0, 2)
	for name, stage := range map[string]string{"Library": libFinal, "eaapp": dockerfileStage(t, "game-session AS eaapp")} {
		m := pin.FindAllStringSubmatch(stage, -1)
		if len(m) != 1 {
			t.Fatalf("%s stage: %d MACHINE_ID pins, want 1", name, len(m))
		}
		if !strings.Contains(stage, write) {
			t.Errorf("%s stage does not write the machine id to both files", name)
		}
		ids = append(ids, m[0][1])
	}
	if ids[0] != ids[1] {
		t.Errorf("machine ids differ: %q, %q", ids[0], ids[1])
	}
}
