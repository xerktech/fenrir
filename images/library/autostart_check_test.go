package library

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Selkies sometimes loses the desktop's autostart; the session script then
// runs it, unless wrapped-steam's marker says it ran.
func TestAutostartCheckRunsALostAutostartOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		marker string
		want   bool
	}{
		"lost": {want: true},
		"ran":  {marker: "library-autostart"},
	} {
		t.Run(name, func(t *testing.T) {
			home, runtime := t.TempDir(), t.TempDir()
			conf := filepath.Join(home, ".config", "labwc")
			if err := os.MkdirAll(conf, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(conf, "autostart"), []byte(`echo "$DISPLAY" >"$HOME/ran"`), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.marker != "" {
				if err := os.WriteFile(filepath.Join(runtime, tc.marker), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Selkies' desktop shell, whose environment the autostart must get.
			shell := filepath.Join(home, "selkies-desktop")
			writeStub(t, shell, "sleep 30\nexit 0")
			desktop := exec.CommandContext(t.Context(), shell)
			desktop.Env = append(os.Environ(), "HOME="+home, "DISPLAY=:77", "MULTILINE=a\nb")
			if err := desktop.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = desktop.Process.Kill(); _ = desktop.Wait() })
			time.Sleep(200 * time.Millisecond) // let it exec, so pgrep sees its name
			cmd := exec.CommandContext(t.Context(), "bash", "root/usr/local/bin/library-autostart-check")
			cmd.Env = append(os.Environ(), "HOME="+home, "XDG_RUNTIME_DIR="+runtime,
				"DISPLAY=", "PIXELFLUX_WAYLAND=true", "AUTOSTART_CHECK_SECONDS=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("library-autostart-check: %v\n%s", err, out)
			}
			display, err := os.ReadFile(filepath.Join(home, "ran"))
			if got := err == nil; got != tc.want {
				t.Fatalf("autostart ran = %v, want %v", got, tc.want)
			}
			_, err = os.Stat(filepath.Join(home, ".local", "state", "library", "autostart-check.log"))
			if got := err == nil; got != tc.want {
				t.Errorf("recovery logged = %v, want %v", got, tc.want)
			}
			if tc.want && string(display) != ":77\n" {
				t.Errorf("autostart got DISPLAY %q, want the desktop shell's :77", display)
			}
		})
	}
}
