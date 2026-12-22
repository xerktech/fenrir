package library

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
			if err := os.WriteFile(filepath.Join(conf, "autostart"), []byte(`: >"$HOME/ran"`), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.marker != "" {
				if err := os.WriteFile(filepath.Join(runtime, tc.marker), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "root/usr/local/bin/library-autostart-check")
			cmd.Env = append(os.Environ(), "HOME="+home, "XDG_RUNTIME_DIR="+runtime,
				"PIXELFLUX_WAYLAND=true", "AUTOSTART_CHECK_SECONDS=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("library-autostart-check: %v\n%s", err, out)
			}
			_, err := os.Stat(filepath.Join(home, "ran"))
			if got := err == nil; got != tc.want {
				t.Errorf("autostart ran = %v, want %v", got, tc.want)
			}
		})
	}
}
