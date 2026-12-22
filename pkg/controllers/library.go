package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"

	v1alpha1types "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	v1alpha1client "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/typed/api/v1alpha1"
	"games-on-whales.github.io/direwolf/pkg/generic"
)

const (
	// LibraryPodName is the shared library's Library pod; a User with
	// spec.library has their own (v1alpha1types.LibraryPodNameFor).
	LibraryPodName = v1alpha1types.LibraryPodName

	libraryContainer = "library"
	// libraryAuthSecret holds the password Selkies demands (basic
	// auth, user libraryAuthUser) on the pod's ports. The operator's proxy
	// adds it; nothing else knows it, so reaching the pod IP directly gets
	// nowhere even where NetworkPolicy isn't enforced. One per library
	// (libraryAuthSecretFor): every desktop runs its user's code and can
	// read its own password, which must not open another user's Library.
	libraryAuthSecret = "direwolf-library-auth"
	libraryAuthKey    = "password"
	libraryAuthUser   = "abc"
	// libraryUnixUser is the image's desktop (and Steam) user, not to be
	// confused with the basic-auth name above.
	libraryUnixUser = "abc"
	// libraryUID is abc's uid and gid (linuxserver's PUID/PGID). The Steam
	// home is shared with game sessions, whose GoW images run as retro, uid
	// and gid 1000. Left at linuxserver's default 911, the desktop can't read
	// what a session wrote there (PulseAudio fails on ~/.config/pulse, so
	// Selkies never starts and the page's websocket 404s), and its init
	// re-owns the home's top level to 911 under the sessions.
	libraryUID = "1000"
	// libraryHTTPPort is Selkies' plain-HTTP port in linuxserver images.
	libraryHTTPPort = 3000
	// libraryGPUClaim is the pod's claim from --library-gpu-claim-template.
	libraryGPUClaim = "gpu"
	// libraryGBMBackendsPath is what the session Apps set: CDI's /usr/lib/gbm
	// first, then the image's own.
	libraryGBMBackendsPath = "/usr/lib/gbm:/usr/lib/x86_64-linux-gnu/gbm"
	// libraryHome is HOME for the image's abc user, so the Steam home PVC
	// holds ~/.local/share/Steam and Heroic's ~/.config/heroic.
	libraryHome = "/config"

	// libraryActivityAnnotation holds the last time (RFC3339) a browser
	// talked to the Library through the operator. It lives on the pod, not
	// in memory, so any operator replica can serve the page while only the
	// leader runs the idle check, and a restart does not reset the clock.
	libraryActivityAnnotation = "direwolf/library-last-activity"
	// libraryVisitAnnotation holds the last time (RFC3339) a user opened the
	// page themselves (see userNavigation). An open tab keeps the WebSocket
	// busy with no one there, so MaxRuntime counts from this instead.
	libraryVisitAnnotation = "direwolf/library-last-visit"

	// DefaultLibraryIdleTimeout is how long the Library may go without
	// browser traffic before it is stopped (if nothing is downloading).
	DefaultLibraryIdleTimeout = 15 * time.Minute
	// DefaultLibraryMaxRuntime is how long the Library stays up after the
	// last user-opened page load, even with a tab still open (if nothing is
	// downloading). Reloading the page restarts it.
	DefaultLibraryMaxRuntime = 4 * time.Hour

	// libraryDownloadStallTimeout is how long a listed download may make no
	// progress before it stops keeping the Library up: a paused download, or
	// an entry Steam left behind, would otherwise hold it up forever.
	libraryDownloadStallTimeout = 15 * time.Minute
	// libraryDownloadMinBytes is how many bytes the pod must receive since a
	// download last made progress, beyond libraryStreamAckRatio of what it
	// sent, for that to count as progress.
	libraryDownloadMinBytes = 64 << 20
	// libraryStreamAckRatio: an open tab's stream makes the pod receive ACKs
	// and input in proportion to what it sends (a few percent); received
	// bytes up to this share of sent bytes are that, not a download, at
	// any stream bitrate.
	libraryStreamAckRatio = 10

	libraryCheckInterval = time.Minute
	libraryExecTimeout   = 30 * time.Second
	// libraryShutdownTimeout bounds `steam -shutdown` plus the wait for the
	// Steam process to exit, so Steam can flush the shared home cleanly.
	libraryShutdownTimeout = 90 * time.Second

	libraryBusyReason = "A game is streaming right now. Steam can only run in one place at a time, " +
		"so the Library opens once the game session has ended."
)

// heroicDownloadQueue is Heroic's persisted download manager store
// (electron-store "download-manager" under ~/.config/heroic/store). The
// download in progress stays in "queue" until it finishes.
const heroicDownloadQueue = libraryHome + "/.config/heroic/store/download-manager.json"

// PodExecutor runs command in a container and returns its stdout. A non-zero
// exit is an error.
type PodExecutor func(ctx context.Context, namespace, pod, container string, command []string) (string, error)

// maxExecOutput caps what an exec may return: the Library's desktop user can
// write the files the catalogue scan reads, and the operator has 256Mi.
const maxExecOutput = 32 << 20

// cappedBuffer collects output and fails writes past max bytes. It wraps
// rather than embeds bytes.Buffer: an embedded ReadFrom or WriteString would
// let io.Copy and friends skip the cap. The overflow is also recorded:
// client-go only logs a failed stdout/stderr copy and returns no error, so
// the caller must check Overflowed or get silently truncated output.
type cappedBuffer struct {
	buf        bytes.Buffer
	max        int
	overflowed bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.overflowed || b.buf.Len()+len(p) > b.max {
		b.overflowed = true
		return 0, fmt.Errorf("exec output over %d bytes", b.max)
	}
	return b.buf.Write(p) //nolint:wrapcheck // bytes.Buffer only fails on OOM
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// Overflowed reports whether output was dropped past max.
func (b *cappedBuffer) Overflowed() bool { return b.overflowed }

// execResult is an exec's stdout, or an error if it failed or either stream
// went over its cap (truncated output must never pass for the whole of it).
func execResult(stdout, stderr *cappedBuffer, err error) (string, error) {
	if err == nil && (stdout.Overflowed() || stderr.Overflowed()) {
		err = fmt.Errorf("exec output over its cap (stdout %d, stderr %d bytes)", stdout.max, stderr.max)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// execUpgradeRetryDelay is the pause before retrying an exec whose stream
// upgrade failed.
var execUpgradeRetryDelay = 2 * time.Second

// NewPodExecutor execs through the API server (pods/exec).
func NewPodExecutor(config *rest.Config, client kubernetes.Interface) PodExecutor {
	return retryUpgradeFailure(func(ctx context.Context, namespace, pod, container string, command []string) (string, error) {
		req := client.CoreV1().RESTClient().Post().
			Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: container,
				Command:   command,
				Stdout:    true,
				Stderr:    true,
			}, scheme.ParameterCodec)
		executor, err := remotecommand.NewWebSocketExecutor(config, "GET", req.URL().String())
		if err != nil {
			return "", fmt.Errorf("creating exec stream: %w", err)
		}
		return streamCapped(func(opts remotecommand.StreamOptions) error {
			return executor.StreamWithContext(ctx, opts)
		})
	})
}

// retryUpgradeFailure retries an exec once when its stream upgrade failed.
// The first exec into a just-started Library pod fails that way
// (XERK-1546: the API server's dial to the kubelet hits "use of closed
// network connection"), and a retry seconds later works. An upgrade failure
// is almost always a non-101 reply, so the command never ran (client-go also
// reports a 101 with an unexpected subprotocol as one); every Library command
// is safe to run twice anyway. Any other error (a non-zero exit, output over
// its cap, a timeout) is returned as is: the command may have run.
func retryUpgradeFailure(exec PodExecutor) PodExecutor {
	return func(ctx context.Context, namespace, pod, container string, command []string) (string, error) {
		out, err := exec(ctx, namespace, pod, container, command)
		if !httpstream.IsUpgradeFailure(err) {
			return out, err
		}
		klog.V(2).Infof("Retrying exec into %s/%s: %v", namespace, pod, err)
		select {
		case <-ctx.Done():
			return out, err
		case <-time.After(execUpgradeRetryDelay):
		}
		return exec(ctx, namespace, pod, container, command)
	}
}

// streamCapped runs an exec stream into capped buffers and returns its
// stdout through execResult.
func streamCapped(stream func(remotecommand.StreamOptions) error) (string, error) {
	stdout := &cappedBuffer{max: maxExecOutput}
	stderr := &cappedBuffer{max: 64 << 10}
	return execResult(stdout, stderr, stream(remotecommand.StreamOptions{Stdout: stdout, Stderr: stderr}))
}

type LibraryControllerOptions struct {
	Image string
	// HomePVC is the shared Steam home (also mounted by Steam game sessions),
	// mounted at /config. A User with spec.library has their own instead.
	HomePVC string
	// GamesPVC is the shared game library, mounted at GamesPath; likewise.
	GamesPVC  string
	GamesPath string

	// The Library runs on the session node (talos04), next to the local game
	// library volume.
	NodeSelector map[string]string
	Tolerations  []corev1.Toleration

	// GPUClaimTemplate, if set, names the ResourceClaimTemplate the Library
	// pod takes its GPU from (XERK-4878). The EA app keys its saved sign-in to
	// the GPU Wine reports: without one the Library's Wine reports none, so a
	// session on a GPU can't read the sign-in made here. The template must
	// pick the card the EA app's sessions run on.
	GPUClaimTemplate string

	IdleTimeout time.Duration
	MaxRuntime  time.Duration

	// WoWAddons are the WoW addons the Library installs and keeps updated.
	WoWAddons []WoWAddon
	// WoWAddonsInvalid: the configured list could not be read. The pod then
	// gets no WOW_ADDONS, and the Library leaves installed addons alone
	// rather than read it as none and uninstall them.
	WoWAddonsInvalid bool
}

// LibraryController owns the on-demand Library pods, one per library (the
// shared one, and each User with spec.library): a pod is created by a visit
// to the Library page (LibraryServer), and stopped once the browser has been
// gone for IdleTimeout (or nobody opened the page for MaxRuntime) and
// nothing is downloading.
//
// A Library and its library's game sessions are mutually exclusive (Steam's
// single-writer lock on the home): the Library is not started while a Session
// or a session pod of a User playing from it exists, and moonlight-proxy
// refuses those Users' launches while the Library pod exists. Both sides
// check, create, then check again, so two racing starts can't both survive.
type LibraryController struct {
	Namespace     string
	K8sClient     kubernetes.Interface
	SessionClient v1alpha1client.SessionInterface
	// UserClient maps a Session's User to its library for the Steam lock,
	// read live like the Sessions themselves.
	UserClient  v1alpha1client.UserInterface
	PodInformer generic.Informer[*corev1.Pod]
	// Pairings, if set (WatchCloseRequests), carry moonlight-proxy's "Close
	// Library" requests (v1alpha1types.LibraryCloseAnnotation).
	Pairings generic.NamespacedLister[*v1alpha1types.Pairing]
	// PairingClient clears refused close requests.
	PairingClient v1alpha1client.PairingInterface
	Exec          PodExecutor
	// Catalogue, if set, is scanned while the Library runs and as it stops.
	Catalogue *Catalogue

	controller generic.Controller[*corev1.Pod]
	now        func() time.Time
	// downloads is the progress last seen on a listed download, per Library
	// pod. Only the idle check (one worker) touches it; a new leader starts
	// it afresh.
	downloads map[types.UID]downloadProgress
	LibraryControllerOptions
}

// The Library pod's volumes of its library's home and games claims.
const (
	libraryHomeVolume  = "steam-home"
	libraryGamesVolume = "games"
)

// LibraryRef is one library: the shared one (Owner "") or a User's own.
type LibraryRef struct {
	Owner    string
	HomePVC  string
	GamesPVC string
}

// LibraryFor is the library user plays from; a nil user (no User of that
// name) gets the shared one.
func (c *LibraryController) LibraryFor(user *v1alpha1types.User) LibraryRef {
	if user == nil || user.Spec.Library == nil {
		return LibraryRef{HomePVC: c.HomePVC, GamesPVC: c.GamesPVC}
	}
	return LibraryRef{
		Owner:    user.Name,
		HomePVC:  user.Spec.Library.HomeClaimName,
		GamesPVC: user.Spec.Library.GamesClaimName,
	}
}

// libraryAuthSecretFor is the basic-auth Secret of owner's Library.
func libraryAuthSecretFor(owner string) string {
	if owner == "" {
		return libraryAuthSecret
	}
	return libraryAuthSecret + "-" + owner
}

func NewLibraryController(
	namespace string,
	k8sClient kubernetes.Interface,
	sessionClient v1alpha1client.SessionInterface,
	userClient v1alpha1client.UserInterface,
	podInformer generic.Informer[*corev1.Pod],
	exec PodExecutor,
	options LibraryControllerOptions, //nolint:gocritic // built once at startup
) *LibraryController {
	if options.IdleTimeout <= 0 {
		options.IdleTimeout = DefaultLibraryIdleTimeout
	}
	if options.MaxRuntime <= 0 {
		options.MaxRuntime = DefaultLibraryMaxRuntime
	}
	c := &LibraryController{
		Namespace:                namespace,
		K8sClient:                k8sClient,
		SessionClient:            sessionClient,
		UserClient:               userClient,
		PodInformer:              podInformer,
		Exec:                     exec,
		now:                      time.Now,
		downloads:                map[types.UID]downloadProgress{},
		LibraryControllerOptions: options,
	}
	c.controller = generic.NewController(podInformer, c.Reconcile, generic.ControllerOptions{
		Name:    "library-controller",
		Workers: 1,
	})
	return c
}

func (c *LibraryController) Run(ctx context.Context) error {
	return c.controller.Run(ctx) //nolint:wrapcheck // the caller names the controller
}

// Reconcile runs the idle check on a Library pod and requeues itself, so
// the check keeps running without pod events.
func (c *LibraryController) Reconcile(namespace, name string, pod *corev1.Pod) error {
	// Load bearing: a missing pod arrives as a typed nil.
	if pod == nil || pod.DeletionTimestamp != nil {
		return nil
	}
	// Only the pod its owner label names: the label decides which library
	// the catalogue scan syncs.
	owner := v1alpha1types.LibraryOwnerOf(pod.Labels)
	if name != v1alpha1types.LibraryPodNameFor(owner) {
		return nil
	}
	ctx := context.Background()
	orphaned, ownerErr := c.ownerGone(ctx, pod, owner)
	if orphaned {
		klog.Infof("Library %s's User is gone or plays from another library, or its claims moved, stopping it", name)
		return c.stopWithoutScan(ctx, pod)
	}
	closing, closeErr := c.closeRequested(ctx, pod, owner)
	if closing {
		klog.Infof("Library %s closed from Moonlight, stopping it", name)
		return c.stop(ctx, pod)
	}
	// An owner we couldn't check gets no scan, periodic or final: it would
	// re-create a removed library's Apps. The idle check still runs, so an
	// API fault can't keep an idle Library up.
	if c.Catalogue != nil && ownerErr == nil && podReady(pod) && c.Catalogue.ScanDue(owner) {
		c.scanCatalogue(ctx, pod, catalogueArtBudget)
	}
	requeueAfter, err := c.reconcileIdle(ctx, pod, ownerErr == nil)
	if c.Catalogue != nil && requeueAfter > catalogueScanInterval {
		requeueAfter = catalogueScanInterval
	}
	if requeueAfter > 0 {
		c.controller.EnqueueAfter(namespace, name, requeueAfter)
	}
	// A close we couldn't check is retried (rate-limited): the user was told
	// the Library is closing. The idle check and scan still ran meanwhile.
	return stderrors.Join(ownerErr, closeErr, err)
}

// ownerGone reports whether a Library pod has lost its library: an own
// library's User is deleted or no longer has spec.library (XERK-2641), or the
// pod mounts other home or games claims than its library names now
// (XERK-2646): spec.library's claims, or for the shared library (owner "")
// the --library-*-pvc flags, which a restarted operator may have changed
// under a pod that outlived it. Nobody can reach such a pod as their library
// (the page picks the library as it is now), and its scans would re-create
// Apps Catalogue.Refresh deletes, or sync Apps from a games volume sessions
// no longer mount. The User is read live, as in closeRequested: a lagging
// watch would stop a new User's Library.
func (c *LibraryController) ownerGone(ctx context.Context, pod *corev1.Pod, owner string) (bool, error) {
	if owner == "" {
		return libraryClaimsMoved(pod, c.LibraryFor(nil)), nil
	}
	user, err := c.UserClient.Get(ctx, owner, metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("reading Library %s's User: %w", owner, err)
	}
	return user.LibraryOwner() != owner || libraryClaimsMoved(pod, c.LibraryFor(user)), nil
}

// libraryClaimsMoved reports whether pod mounts other home or games claims
// than lib. The volume names are those of every Library pod ever built
// (TestLibraryPodClaimVolumeNames): renaming them would stop every Library.
func libraryClaimsMoved(pod *corev1.Pod, lib LibraryRef) bool {
	return libraryPodClaim(pod, libraryHomeVolume) != lib.HomePVC ||
		libraryPodClaim(pod, libraryGamesVolume) != lib.GamesPVC
}

// libraryPodClaim is the claim a Library pod mounts as volume, "" for none.
func libraryPodClaim(pod *corev1.Pod, volume string) string {
	for _, v := range pod.Spec.Volumes {
		if v.Name == volume && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

// WatchCloseRequests acts on moonlight-proxy's "Close Library" requests,
// which it records on the requester's Pairing: it may not delete pods itself
// (it is internet-facing), and a close then also goes through stop().
func (c *LibraryController) WatchCloseRequests(pairings cache.SharedIndexInformer, client v1alpha1client.PairingInterface) error {
	c.Pairings = generic.NewLister[*v1alpha1types.Pairing](pairings.GetIndexer()).Namespaced(c.Namespace)
	c.PairingClient = client
	_, err := pairings.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.enqueueCloseRequest,
		UpdateFunc: func(_, obj any) { c.enqueueCloseRequest(obj) },
	})
	if err != nil {
		return fmt.Errorf("watching Pairings for Library close requests: %w", err)
	}
	return nil
}

// enqueueCloseRequest queues the Library pod a Pairing asks to close, so
// Reconcile stops it now rather than at its next idle check.
func (c *LibraryController) enqueueCloseRequest(obj any) {
	pairing, ok := obj.(*v1alpha1types.Pairing)
	if !ok {
		return
	}
	uid := pairing.Annotations[v1alpha1types.LibraryCloseAnnotation]
	if uid == "" {
		return
	}
	pods, err := c.PodInformer.Namespaced(c.Namespace).List(labels.Everything())
	if err != nil {
		klog.Errorf("Listing Library pods for a close request: %v", err)
		return
	}
	for _, pod := range pods {
		if string(pod.UID) == uid {
			c.controller.Enqueue(pod.Namespace, pod.Name)
		}
	}
}

// closeRequested reports whether a User of owner's library asked, from
// Moonlight, to close this Library pod. Requests name the pod's UID, so one
// left on a Pairing never closes a later Library. A request from a Pairing
// whose User plays from another library (or is gone) is refused and cleared,
// so it can't take effect if that User later moves to this library. A failed
// User read is an error, so the caller retries.
func (c *LibraryController) closeRequested(ctx context.Context, pod *corev1.Pod, owner string) (bool, error) {
	if c.Pairings == nil {
		return false, nil
	}
	pairings, err := c.Pairings.List(labels.Everything())
	if err != nil {
		return false, fmt.Errorf("listing Pairings for Library close requests: %w", err)
	}
	for _, pairing := range pairings {
		if pairing.Annotations[v1alpha1types.LibraryCloseAnnotation] != string(pod.UID) {
			continue
		}
		// Live, like the Steam lock's reads: spec.library may just have changed.
		user, err := c.UserClient.Get(ctx, pairing.Spec.UserReference.Name, metav1.GetOptions{})
		switch {
		case errors.IsNotFound(err):
			klog.Infof("Refusing Pairing %s's request to close Library %s: its User is gone", pairing.Name, pod.Name)
		case err != nil:
			return false, fmt.Errorf("reading the User of Pairing %s for a Library close request: %w", pairing.Name, err)
		case user.LibraryOwner() == owner:
			return true, nil
		default:
			klog.Infof("Refusing Pairing %s's request to close Library %s: User %s plays from another library", pairing.Name, pod.Name, user.Name)
		}
		c.clearCloseRequest(ctx, pairing.Name, string(pod.UID))
	}
	return false, nil
}

// clearCloseRequest removes a refused close request from a Pairing, only if
// it still names uid: a newer request written meanwhile is kept.
func (c *LibraryController) clearCloseRequest(ctx context.Context, pairing, uid string) {
	if c.PairingClient == nil {
		return
	}
	path := "/metadata/annotations/" + strings.ReplaceAll(strings.ReplaceAll(v1alpha1types.LibraryCloseAnnotation, "~", "~0"), "/", "~1")
	patch, err := json.Marshal([]map[string]string{
		{"op": "test", "path": path, "value": uid},
		{"op": "remove", "path": path},
	})
	if err == nil {
		_, err = c.PairingClient.Patch(ctx, pairing, types.JSONPatchType, patch, metav1.PatchOptions{})
	}
	if err != nil && !errors.IsNotFound(err) && !errors.IsInvalid(err) && !errors.IsConflict(err) {
		klog.Errorf("Clearing Pairing %s's refused Library close request: %v", pairing, err)
	}
}

// reconcileIdle stops the Library once it is idle, and otherwise says when to
// look again. finalScan false skips stop()'s last catalogue scan (an owner
// that couldn't be checked).
func (c *LibraryController) reconcileIdle(ctx context.Context, pod *corev1.Pod, finalScan bool) (time.Duration, error) {
	stop := c.stop
	if !finalScan {
		stop = c.stopWithoutScan
	}
	// A failed or evicted Library serves nobody but would hold the Steam lock
	// (and block launches) until it idled out.
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		klog.Infof("Library pod is %s, removing it", pod.Status.Phase)
		return 0, stop(ctx, pod)
	}

	if wait, _ := c.untilIdle(pod); wait > 0 {
		return wait, nil
	}

	// A Library that never came up (or is crash-looping) serves nobody and
	// can't be downloading; only a ready one is asked.
	if podReady(pod) {
		downloading, err := c.downloadsInProgress(ctx, pod)
		if err != nil {
			// Fail safe: never stop it over a check we couldn't make.
			klog.Errorf("Library idle check failed, keeping it up: %v", err)
			return libraryCheckInterval, nil
		}
		if downloading != "" {
			klog.V(2).Infof("Library idle but still downloading (%s)", downloading)
			return libraryCheckInterval, nil
		}
	}

	// The informer copy may predate a browser coming back; ask the API server
	// before killing Steam under them.
	fresh, err := c.K8sClient.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to re-read Library pod: %w", err)
	}
	if fresh.UID != pod.UID {
		return 0, nil
	}
	wait, why := c.untilIdle(fresh)
	if wait > 0 {
		return wait, nil
	}

	klog.Infof("Library %s with no downloads, stopping it", why)
	return 0, stop(ctx, fresh)
}

// untilIdle returns how long until the Library counts as idle: no browser
// traffic for IdleTimeout, or no user-opened page load for MaxRuntime (an
// open tab never goes quiet). Once idle, it returns 0 and why.
func (c *LibraryController) untilIdle(pod *corev1.Pod) (wait time.Duration, why string) {
	now := c.now()
	idleFor := now.Sub(libraryAnnotatedTime(pod, libraryActivityAnnotation))
	if idleFor >= c.IdleTimeout {
		return 0, fmt.Sprintf("idle for %s", idleFor.Round(time.Second))
	}
	visitedFor := now.Sub(libraryAnnotatedTime(pod, libraryVisitAnnotation))
	if visitedFor >= c.MaxRuntime {
		return 0, fmt.Sprintf("last opened %s ago", visitedFor.Round(time.Second))
	}
	return min(c.IdleTimeout-idleFor, c.MaxRuntime-visitedFor), ""
}

// stop asks Steam to shut down cleanly (it writes to the shared home), waits
// for it to exit, then deletes the pod. A failed shutdown still deletes the
// pod: SIGTERM is the fallback, and leaving it up would hold the Steam lock.
func (c *LibraryController) stop(ctx context.Context, pod *corev1.Pod) error {
	return c.shutDown(ctx, pod, c.Catalogue != nil)
}

// stopWithoutScan is stop for a Library whose owner lost their library: its
// Apps are no longer anyone's, so it skips the last scan.
func (c *LibraryController) stopWithoutScan(ctx context.Context, pod *corev1.Pod) error {
	return c.shutDown(ctx, pod, false)
}

func (c *LibraryController) shutDown(ctx context.Context, pod *corev1.Pod, scan bool) error {
	if podReady(pod) {
		shutdownCtx, cancel := context.WithTimeout(ctx, libraryShutdownTimeout)
		_, err := c.Exec(shutdownCtx, pod.Namespace, pod.Name, libraryContainer, steamShutdownCommand)
		cancel()
		if err != nil {
			klog.Errorf("Steam did not shut down cleanly, deleting the Library pod anyway: %v", err)
		}
		relinkCtx, cancel := context.WithTimeout(ctx, libraryExecTimeout)
		_, err = c.Exec(relinkCtx, pod.Namespace, pod.Name, libraryContainer, steamRelinkCommand)
		cancel()
		if err != nil {
			klog.Errorf("Failed to repoint the Library's Steam links for game sessions: %v", err)
		}
		// Last look, now Steam has written its manifests out. No art: the
		// Steam lock is held until the pod is gone; the next run fetches it.
		if scan {
			c.scanCatalogue(ctx, pod, 0)
		}
	}
	delete(c.downloads, pod.UID)
	err := c.K8sClient.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &pod.UID},
	})
	if err != nil && !errors.IsNotFound(err) && !errors.IsConflict(err) {
		return fmt.Errorf("failed to delete Library pod: %w", err)
	}
	return nil
}

// scanCatalogue syncs the catalogue from the Library. A failed scan changes
// nothing and holds up the Library (or its shutdown) for a bounded time only.
func (c *LibraryController) scanCatalogue(ctx context.Context, pod *corev1.Pod, artBudget time.Duration) {
	if err := c.Catalogue.Scan(ctx, pod, artBudget); err != nil {
		klog.Errorf("Catalogue scan failed: %v", err)
	}
}

// steamShutdownCommand runs `steam -shutdown` as the desktop user (only if
// Steam is running: on a stopped Steam it would start one) and waits for the
// Steam process to exit. Plain sh and /proc only, so it needs no extra tools.
var steamShutdownCommand = []string{"sh", "-c", steamShutdownScript}

const steamShutdownScript = `
running() { grep -qx steam /proc/[0-9]*/comm 2>/dev/null; }
running || exit 0
HOME=` + libraryHome + ` s6-setuidgid abc /usr/bin/steam -shutdown >/dev/null 2>&1 &
i=0
while running; do
  i=$((i+1)); [ "$i" -ge 60 ] && { echo "steam still running after 60s" >&2; exit 1; }
  sleep 1
done
`

// steamRelinkScript repoints every link in $1/.steam that Steam made
// absolute under the Library's home ($2, /config) at the same path under the
// sessions' home ($3, /home/retro), which the Library image links to /config.
// Valve's launcher leaves ~/.steam/steam -> /config/.steam/debian-installation,
// which dangles in session pods, and GoW's cont-init dies on that dangling
// link (`mkdir -p ~/.steam/steam/`) while ~/homebrew/services/PluginLoader is
// missing (XERK-1916). Run it as the desktop user: root would follow links
// planted in the home. Idempotent, so safe to retry.
const steamRelinkScript = `
for l in "$1"/.steam/*; do
  [ -L "$l" ] || continue
  t=$(readlink "$l")
  case "$t" in "$2"/*) ln -sfn "$3/${t#"$2"/}" "$l" || exit 1 ;; esac
done
`

// steamRelinkCommand runs steamRelinkScript in the Library pod as it stops.
// Session pods run it too (steamRelinkContainer), as a Library pod that ends
// without stop() never gets here (XERK-1951).
var steamRelinkCommand = []string{"s6-setuidgid", "abc", "sh", "-c", steamRelinkScript, "sh", libraryHome, libraryHome, AppHomePath}

// libraryPreStopCommand runs stop()'s shutdown and relink on any delete that
// skips stop(): a manual delete, a drain or an eviction. After stop() both are
// no-ops.
var libraryPreStopCommand = []string{"sh", "-c",
	"(" + steamShutdownScript + "); s6-setuidgid abc sh -c \"$1\" sh " + libraryHome + " " + libraryHome + " " + AppHomePath,
	"sh", steamRelinkScript,
}

// libraryTerminationGracePeriod covers the preStop hook: Steam's 60s shutdown
// wait plus the relink, with room to spare before the kubelet's SIGKILL.
const libraryTerminationGracePeriod = int64(120)

// downloadsInProgress returns what is still downloading, or "" when nothing
// is: any entry in a Steam library's steamapps/downloading, any EA app game
// folder holding staged files, or anything in Heroic's download queue, that
// made progress within libraryDownloadStallTimeout.
func (c *LibraryController) downloadsInProgress(ctx context.Context, pod *corev1.Pod) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, libraryExecTimeout)
	defer cancel()

	out, err := c.Exec(ctx, pod.Namespace, pod.Name, libraryContainer, steamDownloadsCommand(c.GamesPath))
	if err != nil {
		return "", fmt.Errorf("listing Steam downloads: %w", err)
	}
	state, err := parseDownloadState(out)
	if err != nil {
		return "", err
	}

	heroic, err := c.Exec(ctx, pod.Namespace, pod.Name, libraryContainer,
		[]string{"sh", "-c", `[ ! -f "$1" ] || cat "$1"`, "sh", heroicDownloadQueue})
	if err != nil {
		return "", fmt.Errorf("reading Heroic download queue: %w", err)
	}
	queued, err := heroicQueueLen([]byte(heroic))
	if err != nil {
		return "", fmt.Errorf("parsing %s: %w", heroicDownloadQueue, err)
	}

	var what []string
	if len(state.entries) > 0 {
		what = append(what, "Steam: "+strings.Join(state.entries, ", "))
	}
	if len(state.eaapp) > 0 {
		what = append(what, "EA app: "+strings.Join(state.eaapp, ", "))
	}
	if queued > 0 {
		what = append(what, fmt.Sprintf("Heroic: %d queued", queued))
	}
	if len(what) == 0 {
		delete(c.downloads, pod.UID)
		return "", nil
	}
	downloading := strings.Join(what, "; ")
	if !c.downloadProgressing(pod.UID, state.files+"\n"+heroic, state.rxBytes, state.txBytes) {
		klog.Infof("Library download made no progress for %s, not counting it (%s)", libraryDownloadStallTimeout, downloading)
		return "", nil
	}
	return downloading, nil
}

// downloadProgress is a listed download's state as last seen changing.
type downloadProgress struct {
	uid   types.UID
	files string // download dirs' file listing and the Heroic store
	rx    uint64 // bytes the pod had received
	tx    uint64 // and sent
	at    time.Time
}

// downloadProgressing reports whether a listed download has progressed
// within libraryDownloadStallTimeout: its files (or Heroic's store) changed,
// or the pod received libraryDownloadMinBytes more than its stream's ACKs
// (see libraryStreamAckRatio) would explain. Files catch Steam patching
// from disk; received bytes catch launchers whose files we can't see (a
// Heroic download lands in the game's own folder). First sight counts as
// progress, so a restarted operator waits a full stall timeout.
func (c *LibraryController) downloadProgressing(uid types.UID, files string, rx, tx uint64) bool {
	now, last := c.now(), c.downloads[uid]
	if last.uid != uid || last.files != files || rx < last.rx || tx < last.tx ||
		rx-last.rx >= libraryDownloadMinBytes+(tx-last.tx)/libraryStreamAckRatio {
		c.downloads[uid] = downloadProgress{uid: uid, files: files, rx: rx, tx: tx, at: now}
		return true
	}
	return now.Sub(last.at) < libraryDownloadStallTimeout
}

// steamDownloadsCommand reports the Library's download state, a line each:
// "entry <path>" for every entry of steamapps/downloading in the default
// Steam library and in library folders on the games volume (at its root or
// one directory down, e.g. <games>/SteamLibrary); "files <dir> <checksum>"
// over each such dir's file names, sizes and mtimes; and "rx <bytes>" and
// "tx <bytes>" per network interface but lo. The pod has its own network
// namespace, so those are its bytes alone; lo carries the desktop's own local
// traffic, so it must stay excluded or that would count as download progress.
//
// An EA app game folder (<games>/eaapp/<game>) still downloading holds
// `<file>_DiP_Staged` files until its install completes (seen live,
// XERK-4878): each such folder gets "eaapp <name>" and a "files" line over
// its staged files. Names are printed with unprintable bytes as ?, through
// printf, never echo, so none can forge a line.
func steamDownloadsCommand(gamesPath string) []string {
	return []string{"sh", "-c", `
# Names come from the user-writable home and games volume: print them with
# printf '%s' (dash's echo expands backslash escapes) and unprintable bytes
# as ?, so no name can forge or swallow a line.
clean() { printf '%s' "$1" | tr -c '[:print:]' '?'; }
for d in "$1/.local/share/Steam/steamapps/downloading" "$2/steamapps/downloading" "$2"/*/steamapps/downloading; do
  [ -d "$d" ] || continue
  for e in "$d"/* "$d"/.[!.]* "$d"/..?*; do
    [ -e "$e" ] || [ -L "$e" ] || continue
    printf 'entry %s\n' "$(clean "$e")"
  done
  printf 'files %s %s\n' "$(clean "$d")" "$(find "$d" -printf '%P %s %T@\n' | cksum)"
done
# The folder is the desktop user's: never walk it through a link (to /, a
# find over the whole node every minute).
if [ -d "$2/eaapp" ] && [ ! -L "$2/eaapp" ]; then
  for d in "$2"/eaapp/*/; do
    d=${d%/}
    [ -d "$d" ] && [ ! -L "$d" ] || continue
    [ -n "$(find "$d" -type f -name '*_DiP_Staged' -print -quit)" ] || continue
    n=$(clean "${d##*/}")
    printf 'eaapp %s\n' "$n"
    printf 'files eaapp/%s %s\n' "$n" "$(find "$d" -type f -name '*_DiP_Staged' -printf '%P %s %T@\n' | cksum)"
  done
fi
for f in "$3"/*/statistics; do
  case "$f" in */lo/*) continue ;; esac
  printf 'rx %s\n' "$(cat "$f/rx_bytes")"
  printf 'tx %s\n' "$(cat "$f/tx_bytes")"
done
exit 0
`, "sh", libraryHome, gamesPath, "/sys/class/net"}
}

type downloadState struct {
	entries []string // Steam download entries
	eaapp   []string // EA app game folders with staged files
	files   string
	rxBytes uint64
	txBytes uint64
}

func parseDownloadState(out string) (downloadState, error) {
	var state downloadState
	var files []string
	for _, line := range nonEmptyLines(out) {
		kind, value, _ := strings.Cut(line, " ")
		switch kind {
		case "entry":
			state.entries = append(state.entries, value)
		case "eaapp":
			state.eaapp = append(state.eaapp, value)
		case "files":
			files = append(files, value)
		case "rx", "tx":
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return state, fmt.Errorf("parsing %s bytes %q: %w", kind, value, err)
			}
			if kind == "rx" {
				state.rxBytes += n
			} else {
				state.txBytes += n
			}
		default:
			return state, fmt.Errorf("unexpected download state line %q", line)
		}
	}
	state.files = strings.Join(files, "\n")
	return state, nil
}

func nonEmptyLines(s string) []string {
	var lines []string
	for line := range strings.Lines(s) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// heroicQueueLen counts the downloads in Heroic's download manager store. A
// missing (empty) store is an empty queue; an unparseable one is an error, so
// a store read mid-write never passes for "nothing downloading".
func heroicQueueLen(data []byte) (int, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return 0, nil
	}
	var store struct {
		Queue []json.RawMessage `json:"queue"`
	}
	if err := json.Unmarshal(data, &store); err != nil {
		return 0, fmt.Errorf("decoding download queue: %w", err)
	}
	return len(store.Queue), nil
}

// libraryAnnotatedTime is the latest of the pod's creation (a user started
// it) and the time in annotation: the last browser traffic or user-opened
// page load recorded on it.
func libraryAnnotatedTime(pod *corev1.Pod, annotation string) time.Time {
	last := pod.CreationTimestamp.Time
	if v, ok := pod.Annotations[annotation]; ok {
		if t, err := time.Parse(time.RFC3339, v); err == nil && t.After(last) {
			last = t
		}
	}
	return last
}

// RecordActivity stamps owner's Library pod with the time of the last
// browser traffic (see libraryActivityAnnotation) and, unless visit is zero,
// of the last user-opened page load (libraryVisitAnnotation).
func (c *LibraryController) RecordActivity(ctx context.Context, owner string, at, visit time.Time) error {
	annotations := map[string]string{libraryActivityAnnotation: at.UTC().Format(time.RFC3339)}
	if !visit.IsZero() {
		annotations[libraryVisitAnnotation] = visit.UTC().Format(time.RFC3339)
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": annotations},
	})
	if err != nil {
		return fmt.Errorf("encoding activity patch: %w", err)
	}
	_, err = c.K8sClient.CoreV1().Pods(c.Namespace).Patch(ctx, v1alpha1types.LibraryPodNameFor(owner), types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("patching Library pod: %w", err)
	}
	return nil
}

// EnsurePod returns lib's Library pod, creating it unless one of its games is
// running, in which case it returns a non-empty reason and no pod.
func (c *LibraryController) EnsurePod(ctx context.Context, lib LibraryRef) (*corev1.Pod, string, error) {
	pods := c.K8sClient.CoreV1().Pods(c.Namespace)
	name := v1alpha1types.LibraryPodNameFor(lib.Owner)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return pod, "", nil
	}
	if !errors.IsNotFound(err) {
		return nil, "", fmt.Errorf("failed to get Library pod: %w", err)
	}

	if lib.HomePVC == "" || lib.GamesPVC == "" {
		return nil, "", fmt.Errorf("library %q has no home or games claim", lib.Owner)
	}
	if lib.Owner != "" {
		users, listErr := c.UserClient.List(ctx, metav1.ListOptions{})
		if listErr != nil {
			return nil, "", fmt.Errorf("failed to list users: %w", listErr)
		}
		if conflict := libraryClaimsConflict(lib, c.HomePVC, c.GamesPVC, users.Items); conflict != nil {
			return nil, "", conflict
		}
	}
	if busy, checkErr := c.gameRunning(ctx, lib); checkErr != nil || busy {
		return nil, libraryBusyReasonIf(busy), checkErr
	}
	if _, authErr := c.AuthPassword(ctx, lib.Owner); authErr != nil {
		return nil, "", authErr
	}

	pod, err = pods.Create(ctx, c.buildPod(lib), metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		// A concurrent visit created it; that one ran the lock checks.
		pod, err = pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, "", fmt.Errorf("failed to get Library pod: %w", err)
		}
		return pod, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to create Library pod: %w", err)
	}
	klog.Infof("Started the Library pod %s", name)

	// A launch may have passed moonlight-proxy's check before our pod
	// existed. Whichever side looks second sees the other and backs off.
	busy, err := c.gameRunning(ctx, lib)
	if err != nil || busy {
		delErr := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
		if delErr != nil && !errors.IsNotFound(delErr) {
			klog.Errorf("Failed to back out the Library pod: %v", delErr)
		}
		return nil, libraryBusyReasonIf(busy), err
	}
	return pod, "", nil
}

func libraryBusyReasonIf(busy bool) string {
	if busy {
		return libraryBusyReason
	}
	return ""
}

// errLibraryClaims: a User's library is configured on a claim it can't have.
var errLibraryClaims = stderrors.New("library misconfigured")

// libraryClaimsConflict refuses an own library (lib.Owner set) on a claim of
// the shared library's or of another User's own library: each library's lock
// sees only its own Users' sessions and Library, so two libraries on one
// claim would let two Steams write one home. Of two Users on one claim, the
// one created first keeps it, so a misconfigured newcomer can't lock out a
// working User.
func libraryClaimsConflict(lib LibraryRef, sharedHome, sharedGames string, users []v1alpha1types.User) error {
	var self *v1alpha1types.User
	for i := range users {
		if users[i].Name == lib.Owner {
			self = &users[i]
		}
	}
	precedes := func(other *v1alpha1types.User) bool {
		if self == nil {
			return true
		}
		a, b := other.CreationTimestamp.Time, self.CreationTimestamp.Time
		return a.Before(b) || (a.Equal(b) && other.Name < self.Name)
	}
	taken := map[string]string{sharedHome: "the shared library", sharedGames: "the shared library"}
	for i := range users {
		if l := users[i].Spec.Library; l != nil && users[i].Name != lib.Owner && precedes(&users[i]) {
			taken[l.HomeClaimName] = "user " + users[i].Name
			taken[l.GamesClaimName] = "user " + users[i].Name
		}
	}
	if lib.HomePVC == lib.GamesPVC {
		return fmt.Errorf("%w: user %s's library uses claim %s for both its home and its games", errLibraryClaims, lib.Owner, lib.HomePVC)
	}
	for _, claim := range []string{lib.HomePVC, lib.GamesPVC} {
		if other, ok := taken[claim]; ok && claim != "" {
			return fmt.Errorf("%w: user %s's library uses claim %s, which is %s's", errLibraryClaims, lib.Owner, claim, other)
		}
	}
	return nil
}

// gameRunning reports whether a game session holds lib's Steam: a Session of
// a User playing from lib, or a session (or App) pod, still terminating or
// not, of such a User or mounting lib's home or games claim. The claims
// count whatever the User's library is now: it may have changed under a
// running pod. Read from the API server, not the informer, so a Session
// created a moment ago counts. A session whose User can't be found counts for
// every library: its library is unknown.
func (c *LibraryController) gameRunning(ctx context.Context, lib LibraryRef) (bool, error) {
	owner := lib.Owner
	sessions, err := c.SessionClient.List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list sessions: %w", err)
	}
	ownerOf := map[string]string{}
	holds := func(userName string) (bool, error) {
		if userName == "" {
			return true, nil
		}
		userOwner, ok := ownerOf[userName]
		if !ok {
			user, getErr := c.UserClient.Get(ctx, userName, metav1.GetOptions{})
			switch {
			case errors.IsNotFound(getErr):
				return true, nil
			case getErr != nil:
				return false, fmt.Errorf("failed to get user %s: %w", userName, getErr)
			}
			userOwner = user.LibraryOwner()
			ownerOf[userName] = userOwner
		}
		return userOwner == owner, nil
	}
	for i := range sessions.Items {
		if busy, holdErr := holds(sessions.Items[i].Spec.UserReference.Name); holdErr != nil || busy {
			return busy, holdErr
		}
	}
	// Session pods, and every pod built for a User's session (the App pod
	// beside a session pod, --app-pod-host-dir, carries only the User's name).
	var pods []corev1.Pod
	for _, selector := range []string{v1alpha1types.SessionPodLabel + "=" + v1alpha1types.SessionPodLabelValue, "direwolf/user"} {
		list, listErr := c.K8sClient.CoreV1().Pods(c.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if listErr != nil {
			return false, fmt.Errorf("failed to list session pods: %w", listErr)
		}
		pods = append(pods, list.Items...)
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[v1alpha1types.LibraryPodLabel] != "" {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			if pvc := v.PersistentVolumeClaim; pvc != nil && (pvc.ClaimName == lib.HomePVC || pvc.ClaimName == lib.GamesPVC) {
				return true, nil
			}
		}
		if busy, holdErr := holds(pod.Labels["direwolf/user"]); holdErr != nil || busy {
			return busy, holdErr
		}
	}
	return false, nil
}

func (c *LibraryController) buildPod(lib LibraryRef) *corev1.Pod {
	volumes := []corev1.Volume{
		{Name: libraryHomeVolume, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: lib.HomePVC},
		}},
		{Name: libraryGamesVolume, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: lib.GamesPVC},
		}},
		// Steam's CEF and Heroic's Electron fall over on the 64Mi default.
		{Name: "dshm", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: new(resource.MustParse("1Gi")),
			},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      v1alpha1types.LibraryPodNameFor(lib.Owner),
			Namespace: c.Namespace,
			Labels: map[string]string{
				v1alpha1types.LibraryPodLabel: v1alpha1types.LibraryPodLabelValue,
			},
		},
		Spec: corev1.PodSpec{
			// The desktop has no business talking to the Kubernetes API.
			AutomountServiceAccountToken:  new(false),
			EnableServiceLinks:            new(false),
			TerminationGracePeriodSeconds: new(libraryTerminationGracePeriod),
			NodeSelector:                  c.NodeSelector,
			Tolerations:                   c.Tolerations,
			Volumes:                       volumes,
			Containers: []corev1.Container{{
				Name:  libraryContainer,
				Image: c.Image,
				Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: libraryHTTPPort, Protocol: corev1.ProtocolTCP}},
				Env: []corev1.EnvVar{
					{Name: "PUID", Value: libraryUID},
					{Name: "PGID", Value: libraryUID},
					{Name: "CUSTOM_USER", Value: libraryAuthUser},
					// The image's own desktop shell (selkies-desktop): a
					// taskbar listing every window with minimize, maximize
					// and close, launchers and a wallpaper. Without it a
					// window covering the screen has no way out
					// (XERK-1878). Locked: the right-click menu otherwise
					// offers to turn it off, which the home remembers.
					{Name: "SELKIES_DESKTOP", Value: "true|locked"},
					// Where the image's Battle.net installs games: on the games
					// volume, which steam-backup-saves does not copy.
					{Name: "BATTLENET_GAMES", Value: path.Join(c.GamesPath, "battlenet")},
					// Likewise for the image's EA app.
					{Name: "EAAPP_GAMES", Value: path.Join(c.GamesPath, "eaapp")},
					{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: libraryAuthSecretFor(lib.Owner)},
						Key:                  libraryAuthKey,
					}}},
				},
				Lifecycle: &corev1.Lifecycle{
					PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: libraryPreStopCommand}},
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(libraryHTTPPort)},
					},
					PeriodSeconds: 2,
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: libraryHomeVolume, MountPath: libraryHome},
					{Name: libraryGamesVolume, MountPath: c.GamesPath},
					{Name: "dshm", MountPath: "/dev/shm"},
				},
			}},
		},
	}
	if lib.Owner != "" {
		pod.Labels[v1alpha1types.LibraryOwnerLabel] = lib.Owner
	}
	if c.GPUClaimTemplate != "" {
		addLibraryGPU(&pod.Spec, c.GPUClaimTemplate)
	}
	// What the image's wow-addons-update keeps installed in WoW there. Left
	// unset when the operator's list is unreadable: the Library then leaves
	// installed addons alone.
	if !c.WoWAddonsInvalid {
		env := &pod.Spec.Containers[0].Env
		*env = append(*env, corev1.EnvVar{Name: "WOW_ADDONS", Value: wowAddonsEnv(c.WoWAddons)})
		// Only with a curseforge addon: every process in the desktop sees it.
		// Read at container start: a Secret added later needs a new Library pod.
		if usesCurseForge(c.WoWAddons) {
			*env = append(*env, corev1.EnvVar{Name: "CURSEFORGE_API_KEY", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: wowAddonsCurseForgeSecret},
					Key:                  "apiKey",
					Optional:             new(true),
				},
			}})
		}
	}
	return pod
}

// addLibraryGPU gives the Library container a GPU from template, a claim
// generated per pod and deleted with it.
func addLibraryGPU(spec *corev1.PodSpec, template string) {
	spec.ResourceClaims = append(spec.ResourceClaims, corev1.PodResourceClaim{
		Name:                      libraryGPUClaim,
		ResourceClaimTemplateName: new(template),
	})
	container := &spec.Containers[0]
	container.Resources.Claims = append(container.Resources.Claims, corev1.ResourceClaim{Name: libraryGPUClaim})
	// Without NVIDIA's GBM backend (CDI puts it in /usr/lib/gbm) Selkies' Wayland
	// compositor can't allocate buffers on the card and falls back to an X11
	// desktop (Xvfb), a different stack from the one the Library is built on.
	container.Env = append(container.Env, corev1.EnvVar{Name: "GBM_BACKENDS_PATH", Value: libraryGBMBackendsPath})
}

// AuthPassword returns owner's Library's basic-auth password (see
// libraryAuthSecret), creating it on first use. It is never rotated by the
// operator: a running pod keeps the value it started with.
func (c *LibraryController) AuthPassword(ctx context.Context, owner string) (string, error) {
	secrets := c.K8sClient.CoreV1().Secrets(c.Namespace)
	secretName := libraryAuthSecretFor(owner)
	secret, err := secrets.Get(ctx, secretName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		raw := make([]byte, 32)
		if _, err = rand.Read(raw); err != nil {
			return "", fmt.Errorf("generating Library password: %w", err)
		}
		secret, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: c.Namespace},
			Data:       map[string][]byte{libraryAuthKey: []byte(hex.EncodeToString(raw))},
		}, metav1.CreateOptions{})
		if errors.IsAlreadyExists(err) {
			secret, err = secrets.Get(ctx, secretName, metav1.GetOptions{})
		}
	}
	if err != nil {
		return "", fmt.Errorf("failed to get Library auth secret: %w", err)
	}
	password := string(secret.Data[libraryAuthKey])
	if password == "" {
		return "", fmt.Errorf("library auth secret %s has no %q key", secretName, libraryAuthKey)
	}
	return password, nil
}

// ValidateLibraryGamesPath rejects a games mount the pod spec can't hold: it
// must be absolute and clear of the Library's other mounts.
func ValidateLibraryGamesPath(p string) error {
	if !path.IsAbs(p) || path.Clean(p) == "/" {
		return fmt.Errorf("%q must be an absolute path below /", p)
	}
	p = path.Clean(p)
	for _, other := range []string{libraryHome, "/dev/shm"} {
		if p == other || strings.HasPrefix(p, other+"/") || strings.HasPrefix(other, p+"/") {
			return fmt.Errorf("%q overlaps the Library's %s mount", p, other)
		}
	}
	return nil
}
