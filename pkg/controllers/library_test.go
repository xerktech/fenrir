package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"

	v1alpha1types "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	dwfake "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/fake"
	"games-on-whales.github.io/direwolf/pkg/generic"
)

const libraryTestNS = "streaming"

var libraryTestNow = time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)

// fakeLibraryExec answers the idle check's execs and records the rest.
type fakeLibraryExec struct {
	mu        sync.Mutex
	steam     string // steamDownloadsCommand's output
	heroic    string // download-manager.json contents
	err       error
	shutdowns int
	relinks   int
}

func (e *fakeLibraryExec) exec(_ context.Context, _, pod, container string, command []string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if pod != LibraryPodName || container != libraryContainer {
		return "", errors.New("exec into the wrong container")
	}
	script := strings.Join(command, " ")
	switch {
	case strings.Contains(script, "-shutdown"):
		e.shutdowns++
		return "", nil
	case strings.Contains(script, "readlink"):
		e.relinks++
		return "", nil
	case e.err != nil:
		return "", e.err
	case strings.Contains(script, "steamapps/downloading"):
		return e.steam, nil
	case slices.Contains(command, heroicDownloadQueue):
		return e.heroic, nil
	}
	return "", errors.New("unexpected exec: " + script)
}

type libraryFixture struct {
	k8s     *k8sfake.Clientset
	dw      *dwfake.Clientset
	exec    *fakeLibraryExec
	library *LibraryController
}

func newLibraryFixture(t *testing.T, k8sObjs []runtime.Object, dwObjs ...runtime.Object) *libraryFixture {
	t.Helper()
	f := &libraryFixture{
		k8s:  k8sfake.NewClientset(k8sObjs...),
		dw:   dwfake.NewSimpleClientset(dwObjs...),
		exec: &fakeLibraryExec{},
	}
	f.library = &LibraryController{
		Namespace:     libraryTestNS,
		K8sClient:     f.k8s,
		SessionClient: f.dw.DirewolfV1alpha1().Sessions(libraryTestNS),
		UserClient:    f.dw.DirewolfV1alpha1().Users(libraryTestNS),
		Exec:          f.exec.exec,
		now:           func() time.Time { return libraryTestNow },
		downloads:     map[types.UID]downloadProgress{},
		LibraryControllerOptions: LibraryControllerOptions{
			Image:        "library:test",
			HomePVC:      "steam-home",
			GamesPVC:     "games",
			GamesPath:    "/games",
			NodeSelector: map[string]string{"kubernetes.io/hostname": "talos04.xerktech.com"},
			Tolerations:  []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
			IdleTimeout:  DefaultLibraryIdleTimeout,
			MaxRuntime:   DefaultLibraryMaxRuntime,
		},
	}
	return f
}

func (f *libraryFixture) podExists(t *testing.T) bool {
	t.Helper()
	_, err := f.k8s.CoreV1().Pods(libraryTestNS).Get(context.Background(), LibraryPodName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// libraryPod is a Library pod created an hour ago whose last browser
// activity was lastActivity ago.
func libraryPod(lastActivity time.Duration, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              LibraryPodName,
			Namespace:         libraryTestNS,
			UID:               "library-uid",
			CreationTimestamp: metav1.NewTime(libraryTestNow.Add(-time.Hour)),
			Labels:            map[string]string{v1alpha1types.LibraryPodLabel: v1alpha1types.LibraryPodLabelValue},
			Annotations: map[string]string{
				libraryActivityAnnotation: libraryTestNow.Add(-lastActivity).Format(time.RFC3339),
			},
		},
		// The shared claims newLibraryFixture configures: other claims are drift.
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{
			{Name: libraryHomeVolume, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "steam-home"},
			}},
			{Name: libraryGamesVolume, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "games"},
			}},
		}},
		Status: corev1.PodStatus{
			PodIP:      "10.0.0.9",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
		},
	}
}

func TestLibraryAnnotatedTime(t *testing.T) {
	created := libraryTestNow.Add(-time.Hour)
	for _, tc := range []struct {
		name       string
		annotation string
		want       time.Time
	}{
		{"no browser yet", "", created},
		{"browser after start", libraryTestNow.Add(-time.Minute).Format(time.RFC3339), libraryTestNow.Add(-time.Minute)},
		{"stale annotation from before the pod", created.Add(-time.Hour).Format(time.RFC3339), created},
		{"garbage", "yesterday", created},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)}}
			if tc.annotation != "" {
				pod.Annotations = map[string]string{libraryActivityAnnotation: tc.annotation}
			}
			if got := libraryAnnotatedTime(pod, libraryActivityAnnotation); !got.Equal(tc.want) {
				t.Errorf("libraryAnnotatedTime = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHeroicQueueLen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		store   string
		want    int
		wantErr bool
	}{
		{"no store", "", 0, false},
		{"empty queue", `{"queue":[],"finished":[{"params":{"appName":"a"}}]}`, 0, false},
		{"downloading", `{"queue":[{"params":{"appName":"a"},"type":"install"}],"finished":[]}`, 1, false},
		{"no queue key", `{"finished":[]}`, 0, false},
		// A store caught mid-write must not pass for "nothing downloading".
		{"truncated", `{"queue":[{"par`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := heroicQueueLen([]byte(tc.store))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("heroicQueueLen = %d, %v; want %d, err=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// steamDownloading is steamDownloadsCommand's output for one Steam download.
const steamDownloading = "entry /games/SteamLibrary/steamapps/downloading/570\n" +
	"files /games/SteamLibrary/steamapps/downloading 1234 56\nrx 1000\n"

// The idle rule: stop only after IdleTimeout without browser traffic (or
// MaxRuntime since the user last opened the page) AND with nothing
// downloading; when in doubt, keep it up.
func TestLibraryIdleRule(t *testing.T) {
	for _, tc := range []struct {
		name         string
		lastActivity time.Duration
		lastVisit    time.Duration // 0: only the pod's start, an hour ago
		ready        bool
		steam        string
		heroic       string
		execErr      error
		phase        corev1.PodPhase
		wantStopped  bool
		wantRequeue  time.Duration
		wantShutdown bool
	}{
		{name: "browser active", lastActivity: 14 * time.Minute, ready: true, wantRequeue: time.Minute},
		// An open tab's WebSocket never goes quiet, with or without a user.
		{name: "tab open, opened 4h ago", lastActivity: 5 * time.Second, lastVisit: 4 * time.Hour, ready: true,
			wantStopped: true, wantShutdown: true},
		{name: "tab open, opened 4h ago, Steam downloading", lastActivity: 5 * time.Second, lastVisit: 4 * time.Hour, ready: true,
			steam: steamDownloading, wantRequeue: libraryCheckInterval},
		{name: "tab open, reopened recently", lastActivity: 5 * time.Second, lastVisit: 3*time.Hour + 50*time.Minute, ready: true,
			wantRequeue: 10 * time.Minute},
		{name: "idle, nothing downloading", lastActivity: 15 * time.Minute, ready: true, wantStopped: true, wantShutdown: true},
		{name: "idle, finished Heroic downloads only", lastActivity: time.Hour, ready: true,
			heroic: `{"queue":[],"finished":[{}]}`, wantStopped: true, wantShutdown: true},
		{name: "idle, Steam downloading", lastActivity: time.Hour, ready: true,
			steam: steamDownloading, wantRequeue: libraryCheckInterval},
		{name: "idle, EA app downloading", lastActivity: time.Hour, ready: true,
			steam:       "eaapp STAR WARS Battlefront II\nfiles eaapp/STAR WARS Battlefront II 1 2\nrx 1000\n",
			wantRequeue: libraryCheckInterval},
		{name: "idle, empty Steam download dir", lastActivity: time.Hour, ready: true,
			steam: "files /games/steamapps/downloading 1 0\nrx 1000\n", wantStopped: true, wantShutdown: true},
		{name: "idle, unparseable download state", lastActivity: time.Hour, ready: true,
			steam: "rx lots\n", wantRequeue: libraryCheckInterval},
		{name: "idle, Heroic downloading", lastActivity: time.Hour, ready: true,
			heroic: `{"queue":[{}],"finished":[]}`, wantRequeue: libraryCheckInterval},
		{name: "idle, Heroic store unreadable", lastActivity: time.Hour, ready: true,
			heroic: `{"queue":`, wantRequeue: libraryCheckInterval},
		{name: "idle, exec fails", lastActivity: time.Hour, ready: true,
			execErr: errors.New("container not running"), wantRequeue: libraryCheckInterval},
		// Never came up: nothing to ask, nothing to shut down cleanly.
		{name: "idle, never ready", lastActivity: time.Hour, ready: false, wantStopped: true},
		{name: "failed while browser active", lastActivity: time.Minute, phase: corev1.PodFailed, wantStopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := libraryPod(tc.lastActivity, tc.ready)
			pod.Status.Phase = tc.phase
			if tc.lastVisit > 0 {
				pod.CreationTimestamp = metav1.NewTime(libraryTestNow.Add(-tc.lastVisit - time.Minute))
				pod.Annotations[libraryVisitAnnotation] = libraryTestNow.Add(-tc.lastVisit).Format(time.RFC3339)
			}
			f := newLibraryFixture(t, []runtime.Object{pod})
			f.exec.steam, f.exec.heroic, f.exec.err = tc.steam, tc.heroic, tc.execErr

			requeue, err := f.library.reconcileIdle(context.Background(), pod, true)
			if err != nil {
				t.Fatal(err)
			}

			if stopped := !f.podExists(t); stopped != tc.wantStopped {
				t.Errorf("stopped = %v, want %v", stopped, tc.wantStopped)
			}
			if requeue != tc.wantRequeue {
				t.Errorf("requeue after %v, want %v", requeue, tc.wantRequeue)
			}
			if (f.exec.shutdowns > 0) != tc.wantShutdown {
				t.Errorf("steam -shutdown ran %d times, want ran=%v", f.exec.shutdowns, tc.wantShutdown)
			}
		})
	}
}

// A listed download keeps the Library up only while it makes progress: a
// paused download, or an entry Steam left behind, must not hold it (and the
// Steam lock) forever.
func TestLibraryDownloadStall(t *testing.T) {
	pod := libraryPod(time.Hour, true)
	f := newLibraryFixture(t, []runtime.Object{pod})
	now := libraryTestNow
	f.library.now = func() time.Time { return now }
	tx := 0
	check := func(files string, rx int) string {
		t.Helper()
		f.exec.steam = fmt.Sprintf("entry /games/steamapps/downloading/570\nfiles /games/steamapps/downloading %s\nrx %d\ntx %d\n", files, rx, tx)
		got, err := f.library.downloadsInProgress(context.Background(), pod)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	step := func(d time.Duration) { now = now.Add(d) }

	if check("a", 0) == "" {
		t.Fatal("a download seen for the first time does not count")
	}
	step(libraryDownloadStallTimeout - time.Second)
	if check("a", libraryDownloadMinBytes-1) == "" {
		t.Error("download stopped counting before the stall timeout")
	}
	step(time.Second)
	if got := check("a", libraryDownloadMinBytes-1); got != "" {
		t.Errorf("stalled download still counts: %q", got)
	}
	// An open tab's ACKs grow with its stream, at any bitrate.
	tx = 40 * libraryDownloadMinBytes
	if got := check("a", 4*libraryDownloadMinBytes); got != "" {
		t.Errorf("stream ACKs count as download progress: %q", got)
	}
	// Bytes received beyond that count (a Heroic download is invisible on disk).
	if check("a", 5*libraryDownloadMinBytes) == "" {
		t.Error("download receiving data does not count")
	}
	step(libraryDownloadStallTimeout)
	// Changing files count too (Steam patching from disk).
	if check("b", 5*libraryDownloadMinBytes) == "" {
		t.Error("download whose files changed does not count")
	}
	// A new Library pod starts the clock afresh.
	step(libraryDownloadStallTimeout)
	pod.UID = "new-library-uid"
	if check("b", 5*libraryDownloadMinBytes) == "" {
		t.Error("download in a new Library pod does not count")
	}
	// So does a new download once the last one finished.
	step(libraryDownloadStallTimeout)
	if check("b", 5*libraryDownloadMinBytes) != "" {
		t.Fatal("stalled download still counts")
	}
	f.exec.steam = "rx 0\n"
	if got, err := f.library.downloadsInProgress(context.Background(), pod); err != nil || got != "" {
		t.Fatalf("nothing listed: %q, %v", got, err)
	}
	if check("b", 5*libraryDownloadMinBytes) == "" {
		t.Error("download listed again after none was does not count")
	}
	// The ACK allowance is on bytes sent since the last progress, not ever:
	// after hours of streaming, a download must still count.
	tx = 1000 * libraryDownloadMinBytes
	step(time.Minute)
	if check("c", 5*libraryDownloadMinBytes) == "" {
		t.Fatal("new files do not count")
	}
	step(libraryDownloadStallTimeout)
	if check("c", 7*libraryDownloadMinBytes) == "" {
		t.Error("download after a long stream does not count")
	}
	// A paused EA app download (staged files unchanged, nothing received)
	// stops counting after the stall timeout too.
	ea := func(rx int) string {
		t.Helper()
		f.exec.steam = fmt.Sprintf("eaapp Game\nfiles eaapp/Game 1 2\nrx %d\ntx %d\n", rx, tx)
		got, err := f.library.downloadsInProgress(context.Background(), pod)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := ea(7 * libraryDownloadMinBytes); !strings.Contains(got, "EA app: Game") {
		t.Fatalf("EA app download = %q, want it listed", got)
	}
	step(libraryDownloadStallTimeout)
	if got := ea(7 * libraryDownloadMinBytes); got != "" {
		t.Errorf("paused EA app download still counts: %q", got)
	}
}

// steamDownloadsCommand's script, run for real: entries and file changes are
// reported, and lo (which carries the whole Selkies stream) is not counted.
func TestSteamDownloadsCommand(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("needs GNU find")
	}
	home, games, netDir := t.TempDir(), t.TempDir(), t.TempDir()
	downloading := filepath.Join(games, "SteamLibrary", "steamapps", "downloading")
	for _, dir := range []string{
		filepath.Join(downloading, "570"),
		filepath.Join(netDir, "lo", "statistics"),
		filepath.Join(netDir, "eth0", "statistics"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(netDir, "lo", "statistics", "rx_bytes"), "999999999\n")
	write(filepath.Join(netDir, "lo", "statistics", "tx_bytes"), "999999999\n")
	write(filepath.Join(netDir, "eth0", "statistics", "rx_bytes"), "1234\n")
	write(filepath.Join(netDir, "eth0", "statistics", "tx_bytes"), "5678\n")
	chunk := filepath.Join(downloading, "570", "chunk")
	write(chunk, "a")
	// EA app: a folder mid-download holds _DiP_Staged files (here one level
	// down, as __Installer's are); an installed one and a link hold none
	// that count.
	eaDownloading := filepath.Join(games, "eaapp", "STAR WARS Battlefront II")
	elsewhere := t.TempDir()
	for _, dir := range []string{filepath.Join(eaDownloading, "__Installer"), filepath.Join(games, "eaapp", "Installed")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	staged := filepath.Join(eaDownloading, "__Installer", "installerdata.xml_DiP_Staged")
	write(staged, "a")
	write(filepath.Join(games, "eaapp", "Installed", "game.exe"), "a")
	write(filepath.Join(elsewhere, "x_DiP_Staged"), "a")
	if err := os.Symlink(elsewhere, filepath.Join(games, "eaapp", "Link")); err != nil {
		t.Fatal(err)
	}
	// Names are the desktop user's: none may forge a line (dash's echo
	// expands a backslash escape; a raw newline splits a line), and a
	// directory named like a staged file is no download.
	// Held in variables: gocritic reads a backslash as a path separator.
	steamNewline, steamEscape := "x\nrx 99", `y\nrx 98`
	eaEscape, eaNewline := `bs\nrx 97`, "nl\nrx 96"
	for _, dir := range []string{
		filepath.Join(downloading, steamNewline),
		filepath.Join(downloading, steamEscape),
		filepath.Join(games, "eaapp", eaEscape),
		filepath.Join(games, "eaapp", eaNewline),
		filepath.Join(games, "eaapp", "OnlyDir", "d_DiP_Staged"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(games, "eaapp", eaEscape, "a_DiP_Staged"), "a")
	write(filepath.Join(games, "eaapp", eaNewline, "a_DiP_Staged"), "a")

	run := func() downloadState {
		t.Helper()
		command := steamDownloadsCommand(games)
		command = append(command[:len(command)-3], home, games, netDir)
		out, err := exec.CommandContext(context.Background(), command[0], command[1:]...).Output() //nolint:gosec // the code's own script
		if err != nil {
			t.Fatal(err)
		}
		state, err := parseDownloadState(string(out))
		if err != nil {
			t.Fatalf("%v in %q", err, out)
		}
		return state
	}
	before := run()
	if want := []string{downloading + "/570", downloading + "/x?rx 99", downloading + `/y\nrx 98`}; !slices.Equal(before.entries, want) {
		t.Errorf("entries = %q, want %q", before.entries, want)
	}
	if want := []string{"STAR WARS Battlefront II", `bs\nrx 97`, "nl?rx 96"}; !slices.Equal(before.eaapp, want) {
		t.Errorf("EA app downloads = %q, want %q", before.eaapp, want)
	}
	if before.rxBytes != 1234 || before.txBytes != 5678 {
		t.Errorf("rx, tx = %d, %d; want 1234, 5678 (lo excluded)", before.rxBytes, before.txBytes)
	}
	if again := run(); again.files != before.files {
		t.Errorf("files changed with nothing written: %q -> %q", before.files, again.files)
	}
	write(chunk, "ab")
	if after := run(); after.files == before.files {
		t.Error("a grown download file left the files checksum unchanged")
	}
	before = run()
	write(staged, "ab")
	if after := run(); after.files == before.files {
		t.Error("a grown EA app staged file left the files checksum unchanged")
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	if after := run(); len(after.eaapp) != 2 {
		t.Errorf("EA app folder with no staged files listed: %q", after.eaapp)
	}
	// An eaapp folder that is a link is never walked (to /, a find over the
	// node every minute).
	eaapp := filepath.Join(games, "eaapp")
	if err := os.Rename(eaapp, filepath.Join(elsewhere, "eaapp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "eaapp"), eaapp); err != nil {
		t.Fatal(err)
	}
	if after := run(); len(after.eaapp) != 0 {
		t.Errorf("EA app downloads listed through a linked eaapp folder: %q", after.eaapp)
	}
}

// A failed `steam -shutdown` must not keep the pod (and the Steam lock).
func TestLibraryStopDeletesEvenIfShutdownFails(t *testing.T) {
	pod := libraryPod(time.Hour, true)
	f := newLibraryFixture(t, []runtime.Object{pod})
	f.library.Exec = func(_ context.Context, _, _, _ string, command []string) (string, error) {
		if strings.Contains(strings.Join(command, " "), "-shutdown") {
			return "", errors.New("steam still running after 60s")
		}
		return "", nil
	}

	if _, err := f.library.reconcileIdle(context.Background(), pod, true); err != nil {
		t.Fatal(err)
	}
	if f.podExists(t) {
		t.Error("Library pod kept after a failed Steam shutdown")
	}
}

// The Library's Valve launcher leaves absolute /config links in ~/.steam;
// session pods mount the home at /home/retro, where they dangle and GoW's
// cont-init dies (XERK-1916). Runs the real script against a temp home.
func TestSteamRelinkCommand(t *testing.T) {
	root := t.TempDir()
	home, sessionHome := filepath.Join(root, "config"), filepath.Join(root, "home-retro")
	steamDir := filepath.Join(home, ".steam")
	if err := os.MkdirAll(filepath.Join(steamDir, "debian-installation", "ubuntu12_32"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, sessionHome); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"steam": home + "/.steam/debian-installation",
		"root":  home + "/.steam/debian-installation",
		"sdk32": home + "/.steam/debian-installation/ubuntu12_32",
		"other": "/elsewhere/x",                    // not under the home: kept
		"rel":   "debian-installation/ubuntu12_32", // relative: kept
		"pfx":   home + "x/y",                      // shares the prefix only: kept
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(steamDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{
		"steam": sessionHome + "/.steam/debian-installation",
		"root":  sessionHome + "/.steam/debian-installation",
		"sdk32": sessionHome + "/.steam/debian-installation/ubuntu12_32",
		"other": links["other"],
		"rel":   links["rel"],
		"pfx":   links["pfx"],
	}
	// Root would follow links planted in the home.
	if want := []string{"s6-setuidgid", "abc"}; !slices.Equal(steamRelinkCommand[:2], want) {
		t.Fatalf("relink runs as %q, want %q", steamRelinkCommand[:2], want)
	}
	// Drop s6-setuidgid (not on the test host) and the real homes.
	command := append(slices.Clone(steamRelinkCommand[2:len(steamRelinkCommand)-3]), home, home, sessionHome)
	for range 2 { // idempotent
		if out, err := exec.CommandContext(context.Background(), command[0], command[1:]...).CombinedOutput(); err != nil { //nolint:gosec // the code's own script
			t.Fatalf("%v: %s", err, out)
		}
		for name, target := range want {
			if got, err := os.Readlink(filepath.Join(steamDir, name)); err != nil || got != target {
				t.Errorf("%s -> %q (%v), want %q", name, got, err, target)
			}
		}
	}
	if fi, err := os.Stat(filepath.Join(steamDir, "steam")); err != nil || !fi.IsDir() {
		t.Errorf("~/.steam/steam does not resolve to a directory: %v", err)
	}
}

// A failed relink must exit non-zero so stop() logs it.
func TestSteamRelinkCommandFails(t *testing.T) {
	root := t.TempDir()
	home, bin := filepath.Join(root, "config"), filepath.Join(root, "bin")
	steamDir := filepath.Join(home, ".steam")
	for _, dir := range []string{steamDir, bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(home+"/.steam/debian-installation", filepath.Join(steamDir, "steam")); err != nil {
		t.Fatal(err)
	}
	// A later non-link, so the loop's own status doesn't carry ln's failure.
	if err := os.WriteFile(filepath.Join(steamDir, "zz"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ln"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}
	command := append(slices.Clone(steamRelinkCommand[2:len(steamRelinkCommand)-3]), home, home, filepath.Join(root, "home-retro"))
	cmd := exec.CommandContext(context.Background(), command[0], command[1:]...) //nolint:gosec // the code's own script
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := cmd.Run(); err == nil {
		t.Error("relink exited 0 although ln failed")
	}
}

func TestLibraryStopRelinksSteamForSessions(t *testing.T) {
	pod := libraryPod(time.Hour, true)
	f := newLibraryFixture(t, []runtime.Object{pod})

	if _, err := f.library.reconcileIdle(context.Background(), pod, true); err != nil {
		t.Fatal(err)
	}
	if f.exec.shutdowns != 1 || f.exec.relinks != 1 {
		t.Errorf("shutdowns, relinks = %d, %d; want 1, 1", f.exec.shutdowns, f.exec.relinks)
	}
	if f.podExists(t) {
		t.Error("Library pod kept")
	}
}

func TestLibraryEnsurePodStartsLibrary(t *testing.T) {
	f := newLibraryFixture(t, nil)

	pod, busy, err := f.library.EnsurePod(context.Background(), f.library.LibraryFor(nil))
	if err != nil || busy != "" {
		t.Fatalf("EnsurePod = busy %q, err %v", busy, err)
	}

	if pod.Labels[v1alpha1types.LibraryPodLabel] != v1alpha1types.LibraryPodLabelValue {
		t.Error("Library pod lacks the label moonlight-proxy's busy check selects on")
	}
	// Its programs' loopback listeners (Steam's, Battle.net's client and
	// Agent, XERK-2362) must stay the pod's own, not the node's.
	if pod.Spec.HostNetwork {
		t.Error("Library pod is host-networked")
	}
	if pod.Spec.NodeSelector["kubernetes.io/hostname"] != "talos04.xerktech.com" || len(pod.Spec.Tolerations) != 1 {
		t.Errorf("Library pod not pinned to the session node: %v %v", pod.Spec.NodeSelector, pod.Spec.Tolerations)
	}
	mounts := map[string]string{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.MountPath] = m.Name
	}
	claims := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		switch {
		case v.PersistentVolumeClaim != nil:
			claims[v.Name] = v.PersistentVolumeClaim.ClaimName
		case v.EmptyDir != nil && v.EmptyDir.Medium == corev1.StorageMediumMemory:
			claims[v.Name] = "memory"
		}
	}
	for path, want := range map[string]string{libraryHome: "steam-home", "/games": "games", "/dev/shm": "memory"} {
		if got := claims[mounts[path]]; got != want {
			t.Errorf("%s is backed by %q, want %q", path, got, want)
		}
	}
	var passwordFrom *corev1.SecretKeySelector
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
		if e.Name == "PASSWORD" && e.ValueFrom != nil {
			passwordFrom = e.ValueFrom.SecretKeyRef
		}
	}
	// The Steam home is the game sessions' too: same uid/gid as GoW's retro.
	if env["SELKIES_DESKTOP"] != "true|locked" {
		t.Errorf("Library SELKIES_DESKTOP = %q, want true|locked (the taskbar, always)", env["SELKIES_DESKTOP"])
	}
	if env["BATTLENET_GAMES"] != "/games/battlenet" {
		t.Errorf("Library BATTLENET_GAMES = %q, want the games volume's /games/battlenet", env["BATTLENET_GAMES"])
	}
	if env["EAAPP_GAMES"] != "/games/eaapp" {
		t.Errorf("Library EAAPP_GAMES = %q, want the games volume's /games/eaapp", env["EAAPP_GAMES"])
	}
	// Set even with no addons listed, so the last one listed is uninstalled.
	if env["WOW_ADDONS"] != "[]" {
		t.Errorf("Library WOW_ADDONS = %q, want [] with no addons configured", env["WOW_ADDONS"])
	}
	if _, ok := env["CURSEFORGE_API_KEY"]; ok {
		t.Error("Library has CURSEFORGE_API_KEY with no curseforge addon listed")
	}
	// A curseforge addon brings the API key, optional, from its Secret.
	f.library.WoWAddons = []WoWAddon{{Name: "Baganator", Source: WoWAddonSource{Type: "curseforge", Project: 914482}, Flavors: []string{"retail"}}}
	var keyFrom *corev1.SecretKeySelector
	for _, e := range f.library.buildPod(f.library.LibraryFor(nil)).Spec.Containers[0].Env {
		if e.Name == "CURSEFORGE_API_KEY" && e.ValueFrom != nil {
			keyFrom = e.ValueFrom.SecretKeyRef
		}
	}
	if keyFrom == nil || keyFrom.Name != wowAddonsCurseForgeSecret || keyFrom.Key != "apiKey" || keyFrom.Optional == nil || !*keyFrom.Optional {
		t.Errorf("Library CURSEFORGE_API_KEY from %+v, want optional %s/apiKey", keyFrom, wowAddonsCurseForgeSecret)
	}
	// An unreadable list leaves it unset: read as none, it would uninstall them all.
	f.library.WoWAddonsInvalid = true
	for _, e := range f.library.buildPod(f.library.LibraryFor(nil)).Spec.Containers[0].Env {
		if e.Name == "WOW_ADDONS" {
			t.Errorf("Library WOW_ADDONS = %q with an unreadable list, want it unset", e.Value)
		}
	}
	if env["PUID"] != "1000" || env["PGID"] != "1000" {
		t.Errorf("Library runs as PUID %q PGID %q, want the sessions' 1000:1000", env["PUID"], env["PGID"])
	}
	if passwordFrom == nil || passwordFrom.Name != libraryAuthSecret {
		t.Error("Library pod's Selkies login is not set from the auth secret")
	} else if secret, getErr := f.k8s.CoreV1().Secrets(libraryTestNS).Get(context.Background(), libraryAuthSecret, metav1.GetOptions{}); getErr != nil || len(secret.Data[passwordFrom.Key]) < 32 {
		t.Errorf("auth secret = %v, %v; want a generated password", secret, getErr)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("Library pod gets a service account token")
	}

	// A second visit finds the same pod rather than creating another.
	again, _, err := f.library.EnsurePod(context.Background(), f.library.LibraryFor(nil))
	if err != nil || again.UID != pod.UID {
		t.Errorf("second EnsurePod = %v, %v; want the existing pod", again, err)
	}
}

// The Steam lock, operator side: no Library while a game holds Steam.
func TestLibraryEnsurePodRefusedWhileGameRuns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		k8sObjs []runtime.Object
		dwObjs  []runtime.Object
	}{
		{name: "session", dwObjs: []runtime.Object{&v1alpha1types.Session{
			ObjectMeta: metav1.ObjectMeta{Name: "alex-game-x", Namespace: libraryTestNS},
		}}},
		// Its Session is gone but the pod (and Steam in it) is still stopping.
		{name: "terminating session pod", k8sObjs: []runtime.Object{&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "alex-game-x", Namespace: libraryTestNS,
			Labels: map[string]string{v1alpha1types.SessionPodLabel: v1alpha1types.SessionPodLabelValue},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLibraryFixture(t, tc.k8sObjs, tc.dwObjs...)

			pod, busy, err := f.library.EnsurePod(context.Background(), f.library.LibraryFor(nil))
			if err != nil {
				t.Fatal(err)
			}
			if busy == "" || pod != nil {
				t.Errorf("EnsurePod = %v, busy %q; want refused", pod, busy)
			}
			if f.podExists(t) {
				t.Error("Library pod created while a game runs")
			}
		})
	}
}

// A launch that passed moonlight-proxy's check before the Library pod existed
// creates its Session after: the Library must back out.
func TestLibraryEnsurePodBacksOutOfRacingLaunch(t *testing.T) {
	f := newLibraryFixture(t, nil)
	f.k8s.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		_, err := f.dw.DirewolfV1alpha1().Sessions(libraryTestNS).Create(context.Background(),
			&v1alpha1types.Session{ObjectMeta: metav1.ObjectMeta{Name: "racer", Namespace: libraryTestNS}}, metav1.CreateOptions{})
		return false, nil, err //nolint:wrapcheck // test reactor
	})

	pod, busy, err := f.library.EnsurePod(context.Background(), f.library.LibraryFor(nil))
	if err != nil {
		t.Fatal(err)
	}
	if busy == "" || pod != nil {
		t.Errorf("EnsurePod = %v, busy %q; want backed out", pod, busy)
	}
	if f.podExists(t) {
		t.Error("Library pod left running beside a game session")
	}
}

func (f *libraryFixture) server(t *testing.T, pods ...*corev1.Pod) *LibraryServer {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, p := range pods {
		if err := indexer.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	lister := generic.NewLister[*corev1.Pod](indexer).Namespaced(libraryTestNS)
	// The Users the page resolves the username header to: the fixture's.
	userIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	users, err := f.dw.DirewolfV1alpha1().Users(libraryTestNS).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range users.Items {
		if err := userIndexer.Add(&users.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
	return NewLibraryServer(f.library, lister,
		generic.NewLister[*v1alpha1types.User](userIndexer).Namespaced(libraryTestNS), DefaultLibraryUserHeader,
		[]netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")}, []byte(testLibrarySecret))
}

const testLibrarySecret = "0123456789abcdef0123456789abcdef"

// userVisit is what a browser sends on a page load the user asked for.
var userVisit = http.Header{"Sec-Fetch-User": {"?1"}, "Sec-Fetch-Mode": {"navigate"}}

func serveLibrary(s *LibraryServer, peer string, header http.Header) *httptest.ResponseRecorder {
	return serveLibraryRequest(s, http.MethodGet, "/", peer, header)
}

func serveLibraryRequest(s *LibraryServer, method, target, peer string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, target, http.NoBody)
	req.RemoteAddr = peer
	// What the authenticating proxy sends; a test's header can override it.
	req.Header.Set(LibraryProxySecretHeader, testLibrarySecret)
	maps.Copy(req.Header, header)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestLibraryServer(t *testing.T) {
	t.Run("untrusted peer", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibrary(f.server(t), "10.2.0.5:5555", nil)
		if rec.Code != http.StatusForbidden || f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 403 and no pod", rec.Code, f.podExists(t))
		}
	})
	// The source check admits every pod in the trusted range where the CNI
	// does not enforce NetworkPolicy; only the proxy knows the secret.
	for name, secret := range map[string]string{"missing": "", "wrong": "x" + testLibrarySecret[1:]} {
		t.Run(name+" proxy secret", func(t *testing.T) {
			f := newLibraryFixture(t, nil)
			rec := serveLibrary(f.server(t), "10.1.0.5:5555", http.Header{"Sec-Fetch-User": {"?1"}, LibraryProxySecretHeader: {secret}})
			if rec.Code != http.StatusForbidden || f.podExists(t) {
				t.Errorf("HTTP %d, pod created %v; want 403 and no pod", rec.Code, f.podExists(t))
			}
		})
	}
	t.Run("no configured secret refuses everything", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		s := f.server(t)
		s.secret = nil
		rec := serveLibrary(s, "10.1.0.5:5555", http.Header{"Sec-Fetch-User": {"?1"}, LibraryProxySecretHeader: {""}})
		if rec.Code != http.StatusForbidden || f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 403 and no pod", rec.Code, f.podExists(t))
		}
	})
	t.Run("visit starts the Library", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibrary(f.server(t), "10.1.0.5:5555", userVisit)
		if !f.podExists(t) || !strings.Contains(rec.Body.String(), "Starting") {
			t.Errorf("HTTP %d %q, pod created %v; want the Starting page", rec.Code, rec.Body.String(), f.podExists(t))
		}
	})
	// Selkies reloads its tab (location.reload(), no Sec-Fetch-User) when the
	// stream drops: a tab left open across an idle shutdown would otherwise
	// restart the Library at once and hold the Steam lock indefinitely.
	t.Run("script reload does not start the Library", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibrary(f.server(t), "10.1.0.5:5555", http.Header{"Sec-Fetch-Mode": {"navigate"}})
		if f.podExists(t) || !strings.Contains(rec.Body.String(), libraryStartPath) {
			t.Errorf("HTTP %d %q, pod created %v; want the stopped page with a Start button", rec.Code, rec.Body.String(), f.podExists(t))
		}
	})
	t.Run("Start button starts the Library", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibraryRequest(f.server(t), http.MethodPost, libraryStartPath, "10.1.0.5:5555", http.Header{"Sec-Fetch-Site": {"same-origin"}})
		if rec.Code != http.StatusSeeOther || !f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 303 and a pod", rec.Code, f.podExists(t))
		}
	})
	t.Run("GET on the start path is refused", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibraryRequest(f.server(t), http.MethodGet, libraryStartPath, "10.1.0.5:5555", userVisit)
		if rec.Code != http.StatusForbidden || f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 403 and no pod", rec.Code, f.podExists(t))
		}
	})
	t.Run("cross-site start is refused", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibraryRequest(f.server(t), http.MethodPost, libraryStartPath, "10.1.0.5:5555", http.Header{"Sec-Fetch-Site": {"cross-site"}})
		if rec.Code != http.StatusForbidden || f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 403 and no pod", rec.Code, f.podExists(t))
		}
	})
	// A tab left open after an idle shutdown keeps reconnecting its
	// WebSocket; that must not restart the Library.
	t.Run("websocket does not start the Library", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		rec := serveLibrary(f.server(t), "10.1.0.5:5555", http.Header{"Upgrade": {"websocket"}})
		if rec.Code != http.StatusServiceUnavailable || f.podExists(t) {
			t.Errorf("HTTP %d, pod created %v; want 503 and no pod", rec.Code, f.podExists(t))
		}
	})
	t.Run("game running", func(t *testing.T) {
		f := newLibraryFixture(t, nil, &v1alpha1types.Session{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: libraryTestNS}})
		rec := serveLibrary(f.server(t), "10.1.0.5:5555", userVisit)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "one place") || f.podExists(t) {
			t.Errorf("HTTP %d %q; want 409 with the Steam lock message", rec.Code, rec.Body.String())
		}
	})
	t.Run("ready pod is proxied", func(t *testing.T) {
		f := newLibraryFixture(t, nil)
		wantPassword, err := f.library.AuthPassword(context.Background(), "")
		if err != nil || wantPassword == "" {
			t.Fatalf("AuthPassword = %q, %v", wantPassword, err)
		}
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Selkies' nginx demands the operator-held password.
			if user, pass, ok := r.BasicAuth(); !ok || user != libraryAuthUser || pass != wantPassword {
				w.Header().Set("WWW-Authenticate", `Basic realm="Login"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// The desktop never sees the proxy secret.
			if r.Header.Get(LibraryProxySecretHeader) != "" {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			_, _ = w.Write([]byte("selkies"))
		}))
		defer backend.Close()
		pod := libraryPod(time.Hour, true)
		s := f.server(t, pod)
		// Point the proxy's dialer at the test backend whatever the pod IP.
		transport, ok := s.proxy.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("proxy transport is %T", s.proxy.Transport)
		}
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, backend.Listener.Addr().String())
			if err != nil {
				return nil, err //nolint:wrapcheck // test dialer
			}
			return &activityConn{Conn: conn, touch: s.state("").touch}, nil
		}

		rec := serveLibrary(s, "10.1.0.5:5555", http.Header{"Authorization": {"Basic YWJjOndyb25n"}})
		if rec.Body.String() != "selkies" {
			t.Errorf("HTTP %d %q, want the pod's page", rec.Code, rec.Body.String())
		}
		if s.state("").lastSeen.Load() == 0 {
			t.Error("proxied traffic not counted as activity")
		}
		if s.state("").lastVisit.Load() != 0 {
			t.Error("a request the user did not open counted as a visit")
		}
		// A page load the user asked for restarts the MaxRuntime clock.
		if rec = serveLibrary(s, "10.1.0.5:5555", userVisit); rec.Body.String() != "selkies" {
			t.Errorf("user visit: HTTP %d %q, want the pod's page", rec.Code, rec.Body.String())
		}
		if s.state("").lastVisit.Load() == 0 {
			t.Error("user-opened page load not counted as a visit")
		}
		if _, err = f.k8s.CoreV1().Pods(libraryTestNS).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		s.flushActivity(context.Background())
		stored, err := f.k8s.CoreV1().Pods(libraryTestNS).Get(context.Background(), LibraryPodName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if stored.Annotations[libraryVisitAnnotation] == "" || stored.Annotations[libraryActivityAnnotation] == "" {
			t.Errorf("flushed annotations = %v, want activity and visit", stored.Annotations)
		}

		visitAnnotation := func() string {
			t.Helper()
			stored, getErr := f.k8s.CoreV1().Pods(libraryTestNS).Get(context.Background(), LibraryPodName, metav1.GetOptions{})
			if getErr != nil {
				t.Fatal(getErr)
			}
			return stored.Annotations[libraryVisitAnnotation]
		}
		// Another replica records a later visit; this one's traffic must not
		// write its older visit back over it.
		later := time.Now().Add(time.Hour)
		if err = f.library.RecordActivity(context.Background(), "", later, later); err != nil {
			t.Fatal(err)
		}
		s.state("").lastSeen.Add(1)
		s.flushActivity(context.Background())
		if got, want := visitAnnotation(), later.UTC().Format(time.RFC3339); got != want {
			t.Errorf("visit after a stale replica's flush = %s, want %s", got, want)
		}
		// A new visit with no new traffic is still flushed.
		newer := later.Add(time.Hour)
		s.state("").lastVisit.Store(newer.UnixNano())
		s.flushActivity(context.Background())
		if got, want := visitAnnotation(), newer.UTC().Format(time.RFC3339); got != want {
			t.Errorf("visit-only flush = %s, want %s", got, want)
		}

		// A pod started with another password: the stale cache is dropped on
		// the 401 and the next request re-reads the Secret.
		stale := "stale"
		s.state("").password.Store(&stale)
		rec = serveLibrary(s, "10.1.0.5:5555", nil)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("stale password: HTTP %d, WWW-Authenticate %q; want a 401 without a browser prompt", rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if rec = serveLibrary(s, "10.1.0.5:5555", nil); rec.Body.String() != "selkies" {
			t.Errorf("after a 401: HTTP %d %q, want the pod's page with the re-read password", rec.Code, rec.Body.String())
		}
	})
}

// The idle decision is made on the informer's copy; a browser that came back
// since (activity already on the pod) must not have Steam killed under it.
func TestLibraryStopRechecksFreshActivity(t *testing.T) {
	stale := libraryPod(time.Hour, true)
	fresh := libraryPod(time.Minute, true)
	f := newLibraryFixture(t, []runtime.Object{fresh})

	requeue, err := f.library.reconcileIdle(context.Background(), stale, true)
	if err != nil {
		t.Fatal(err)
	}
	if !f.podExists(t) || f.exec.shutdowns != 0 {
		t.Errorf("stopped a Library whose browser came back (shutdowns=%d)", f.exec.shutdowns)
	}
	if requeue <= 0 {
		t.Errorf("requeue = %v, want the rest of the idle timeout", requeue)
	}
}

func TestValidateLibraryGamesPath(t *testing.T) {
	for path, ok := range map[string]bool{
		"/games": true, "/mnt/games": true,
		"games": false, "/": false, "/config": false, "/config/games": false, "/dev/shm": false, "/dev": false,
	} {
		if err := ValidateLibraryGamesPath(path); (err == nil) != ok {
			t.Errorf("ValidateLibraryGamesPath(%q) = %v, want ok=%v", path, err, ok)
		}
	}
}

// The first exec into a just-started Library pod fails its stream upgrade
// (XERK-1546); the command never ran, so it is retried once. Any other
// failure is not retried: the command may have run.
func TestRetryUpgradeFailure(t *testing.T) {
	defer func(d time.Duration) { execUpgradeRetryDelay = d }(execUpgradeRetryDelay)
	execUpgradeRetryDelay = time.Millisecond
	upgradeErr := fmt.Errorf("%w: ", &httpstream.UpgradeFailureError{Cause: errors.New("use of closed network connection")})
	exitErr := errors.New("command terminated with exit code 1")

	for _, tc := range []struct {
		name      string
		errs      []error
		wantCalls int
		wantErr   error
	}{
		{"ok", []error{nil}, 1, nil},
		{"upgrade failure then ok", []error{upgradeErr, nil}, 2, nil},
		{"upgrade failure twice", []error{upgradeErr, upgradeErr}, 2, upgradeErr},
		{"command failed", []error{exitErr}, 1, exitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			exec := retryUpgradeFailure(func(context.Context, string, string, string, []string) (string, error) {
				err := tc.errs[calls]
				calls++
				if err != nil {
					return "", err
				}
				return "out", nil
			})
			out, err := exec(context.Background(), libraryTestNS, LibraryPodName, libraryContainer, []string{"true"})
			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) || (err == nil && out != "out") {
				t.Errorf("calls %d, out %q, err %v; want calls %d, err %v", calls, out, err, tc.wantCalls, tc.wantErr)
			}
		})
	}

	// A cancelled context ends the wait without a retry.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	exec := retryUpgradeFailure(func(context.Context, string, string, string, []string) (string, error) {
		calls++
		return "", upgradeErr
	})
	execUpgradeRetryDelay = time.Hour
	if _, err := exec(ctx, libraryTestNS, LibraryPodName, libraryContainer, nil); calls != 1 || !errors.Is(err, upgradeErr) {
		t.Errorf("cancelled: calls %d, err %v; want 1 call, the upgrade error", calls, err)
	}
}

// The real executor: the API server's 500 for a failed kubelet dial must
// reach retryUpgradeFailure as an upgrade failure (client-go's type, not
// apimachinery's same-named one), and NewPodExecutor must be wrapped in it.
func TestPodExecutorRetriesUpgradeFailure(t *testing.T) {
	defer func(d time.Duration) { execUpgradeRetryDelay = d }(execUpgradeRetryDelay)
	execUpgradeRetryDelay = time.Millisecond
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":500,` +
			`"message":"error dialing backend: write tcp 10.10.10.33:47188->10.10.10.34:10250: use of closed network connection"}`))
	}))
	defer srv.Close()
	config := &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}

	_, err = NewPodExecutor(config, client)(context.Background(), libraryTestNS, LibraryPodName, libraryContainer, []string{"true"})
	if !httpstream.IsUpgradeFailure(err) || requests.Load() != 2 {
		t.Errorf("err %v (upgrade failure: %v), %d requests; want an upgrade failure after 2", err, httpstream.IsUpgradeFailure(err), requests.Load())
	}
}

// A delete that skips stop() (manual, drain, eviction) leaves the pod itself
// to shut Steam down and relink its home first, and the kubelet must wait for
// that before SIGKILL.
func TestLibraryPodShutsSteamDownOnAnyDelete(t *testing.T) {
	f := newLibraryFixture(t, nil)
	pod := f.library.buildPod(f.library.LibraryFor(nil))

	if g := pod.Spec.TerminationGracePeriodSeconds; g == nil || time.Duration(*g)*time.Second < 60*time.Second+libraryExecTimeout {
		t.Errorf("terminationGracePeriodSeconds = %v, want room for the 60s Steam shutdown and the relink", g)
	}
	lc := pod.Spec.Containers[0].Lifecycle
	if lc == nil || lc.PreStop == nil || lc.PreStop.Exec == nil {
		t.Fatal("Library container has no preStop exec hook")
	}

	// Run the hook with Steam not running and a stub s6-setuidgid recording
	// the relink it is asked to run: the shutdown's early exit must not skip it.
	dir := t.TempDir()
	record := filepath.Join(dir, "relink-args")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(dir, "s6-setuidgid"), []byte(stub), 0o755); err != nil { //nolint:gosec // test stub must be executable
		t.Fatal(err)
	}
	command := lc.PreStop.Exec.Command
	cmd := exec.CommandContext(context.Background(), command[0], command[1:]...) //nolint:gosec // the code's own script
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("preStop: %v: %s", err, out)
	}
	got, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("preStop never ran the relink: %v", err)
	}
	want := strings.Join(append(slices.Clone(steamRelinkCommand[1:]), ""), "\n")
	if string(got) != want {
		t.Errorf("preStop relink args = %q, want %q", got, want)
	}
}

// A request naming no user gets the shared Library, as documented, but a
// misspelt --library-user-header would silently do that to everyone: the
// first such request logs one warning naming the flag.
func TestLibraryWarnsOnceWithoutUserHeader(t *testing.T) {
	out := captureKlog(t)
	s := newLibraryFixture(t, nil).server(t)
	const warning = "named no user"

	// Refused requests never reach the library choice.
	serveLibrary(s, "10.2.0.5:5555", nil)
	serveLibrary(s, "10.1.0.5:5555", http.Header{LibraryProxySecretHeader: {"nope"}})
	// The header present, even empty, names the (no) user.
	serveLibrary(s, "10.1.0.5:5555", http.Header{http.CanonicalHeaderKey(DefaultLibraryUserHeader): {""}})
	klog.Flush()
	if strings.Contains(out.String(), warning) {
		t.Fatalf("warned before a request without the header:\n%s", out)
	}

	// klog writes a warning once per severity at or below it, so count
	// lines after the first request rather than expecting exactly one.
	serveLibrary(s, "10.1.0.5:5555", userVisit)
	klog.Flush()
	first := strings.Count(out.String(), warning)
	if first == 0 {
		t.Fatalf("no warning for a request without the header:\n%s", out)
	}
	for range 3 {
		serveLibrary(s, "10.1.0.5:5555", userVisit)
	}
	klog.Flush()
	if n := strings.Count(out.String(), warning); n != first {
		t.Fatalf("warned again: %d lines, want %d:\n%s", n, first, out)
	}
	if !strings.Contains(out.String(), "--library-user-header") {
		t.Errorf("warning does not name the flag:\n%s", out)
	}
}

// The EA app keys its saved sign-in to the GPU Wine reports, so the Library
// takes the sessions' card from --library-gpu-claim-template (XERK-4878).
func TestLibraryPodGPUClaim(t *testing.T) {
	f := newLibraryFixture(t, nil)
	pod := f.library.buildPod(f.library.LibraryFor(nil))
	if len(pod.Spec.ResourceClaims) != 0 || len(pod.Spec.Containers[0].Resources.Claims) != 0 {
		t.Fatalf("Library without a template has claims %+v / %+v", pod.Spec.ResourceClaims, pod.Spec.Containers[0].Resources.Claims)
	}
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "GBM_BACKENDS_PATH" {
			t.Errorf("Library without a GPU sets GBM_BACKENDS_PATH=%q", e.Value)
		}
	}

	f.library.GPUClaimTemplate = "library-gpu"
	pod = f.library.buildPod(f.library.LibraryFor(nil))
	want := []corev1.PodResourceClaim{{Name: libraryGPUClaim, ResourceClaimTemplateName: new("library-gpu")}}
	if !reflect.DeepEqual(pod.Spec.ResourceClaims, want) {
		t.Errorf("Library pod claims %+v, want %+v", pod.Spec.ResourceClaims, want)
	}
	if got := pod.Spec.Containers[0].Resources.Claims; len(got) != 1 || got[0].Name != libraryGPUClaim {
		t.Errorf("Library container claims %+v, want only %q", got, libraryGPUClaim)
	}
	gbm := ""
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "GBM_BACKENDS_PATH" {
			gbm = e.Value
		}
	}
	// Without CDI's /usr/lib/gbm first, Selkies drops to an X11 desktop.
	if want := "/usr/lib/gbm:/usr/lib/x86_64-linux-gnu/gbm"; gbm != want {
		t.Errorf("Library GBM_BACKENDS_PATH = %q, want %q (CDI's first, as the session Apps)", gbm, want)
	}
	// Each library's pod gets its own claim from the template, never a shared one.
	own := f.library.buildPod(LibraryRef{Owner: "sam", HomePVC: "home-sam", GamesPVC: "games-sam"})
	if len(own.Spec.ResourceClaims) != 1 || own.Spec.ResourceClaims[0].ResourceClaimName != nil {
		t.Errorf("own Library claims %+v, want one from the template", own.Spec.ResourceClaims)
	}
}
