package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"

	direwolfv1alpha1 "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	"games-on-whales.github.io/direwolf/pkg/controllers"
	"games-on-whales.github.io/direwolf/pkg/generated/informers/externalversions"
	"games-on-whales.github.io/direwolf/pkg/generic"
	"games-on-whales.github.io/direwolf/pkg/util"
)

func main() {
	appContext, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	im := os.Getenv("AGENT_IMAGE")
	if im == "" {
		im = "ghcr.io/games-on-whales/wolf-agent:main"
	}
	wolfAgentImage := flag.String("wolf-agent-image", im, "Wolf Agent image")
	holderIdentity := flag.String("holder-identity", os.Getenv("POD_NAME"), "Holder identity")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "Namespace to watch")
	// Below Linux's ephemeral range (32768-60999), where an outbound socket
	// on the node could hold a port a session pod needs to bind, and below
	// the NodePort range (30000-32767).
	sessionPortRange := flag.String("session-port-range", "20000-20999",
		"Host port range (MIN-MAX) session pods get their port blocks from")
	vrPortRange := flag.String("vr-port-range", "",
		"Host port range (MIN-MAX) VR ports are allocated from, one per Session of an App with spec.vrPort; "+
			"must not overlap --session-port-range. Empty: such Apps are refused")
	sessionNodeSelector := flag.String("session-node-selector", "",
		"Node labels session pods are pinned to, e.g. kubernetes.io/hostname=talos04.xerktech.com")
	sessionTolerations := flag.String("session-tolerations", "",
		"Comma-separated taints (key[=value]:Effect) session pods tolerate, e.g. nvidia.com/gpu=present:NoSchedule")
	appPodHostDir := flag.String("app-pod-host-dir", "",
		"Absolute node directory under which each Session's App runs in a user-namespaced pod of its own, apart from Wolf "+
			"(must be on a mount with shared propagation, and used by this operator alone: it removes the directories of "+
			"Sessions it doesn't know); empty runs the App in the session pod")
	vrWheel := flag.Bool("vr-wheel", false,
		"Serve DIREWOLF_WHEEL_SOCKET to vrPort Apps: a privileged helper (the Session's input-bridge) makes the uinput "+
			"wheel wivrn-server asks for and publishes its node into the App (needs --app-pod-host-dir)")
	disconnectGracePeriod := flag.Duration("disconnect-grace-period", 10*time.Minute,
		"How long a session's pod is kept after its Moonlight client disconnects, so /resume can re-attach")
	libraryPort := flag.Int("library-port", 0,
		"Port for the Library page, reached only through the authenticating Ingress. 0 disables the Library")
	libraryTrustedProxies := flag.String("library-trusted-proxies", "",
		"Comma-separated CIDRs of the Ingress controller, the only peers allowed to the Library page. Required with --library-port")
	libraryProxySecretFile := flag.String("library-proxy-secret-file", "",
		"File holding the secret the proxy sends in "+controllers.LibraryProxySecretHeader+". Required with --library-port")
	libraryUserHeader := flag.String("library-user-header", cmp.Or(os.Getenv("LIBRARY_USER_HEADER"), controllers.DefaultLibraryUserHeader),
		"Header the trusted proxy names the signed-in user in; a User of that name with spec.library gets their own Library")
	libraryImage := flag.String("library-image", cmp.Or(os.Getenv("LIBRARY_IMAGE"), "ghcr.io/games-on-whales/fenrir/library:main"),
		"Library (Steam + Heroic desktop) image")
	maxSessions := flag.Int("max-concurrent-sessions", 1,
		"How many users may play at once; the VR page refuses further VR sessions (-1 = unlimited). Keep equal to moonlight-proxy's")
	headsetsProxySecretFile := flag.String("headsets-proxy-secret-file", "",
		"File holding the secret the VR page's own proxy (the headsets host) sends in "+controllers.LibraryProxySecretHeader+
			". It serves that page on its own host, never the Library's (the desktop runs user code there). Empty: no page; needs --library-port")
	libraryHomePVC := flag.String("library-home-pvc", "", "PVC holding the shared Steam home. Required with --library-port")
	libraryGamesPVC := flag.String("library-games-pvc", "", "PVC holding the shared game library. Required with --library-port")
	libraryGamesPath := flag.String("library-games-path", "/games", "Where the Library mounts the game library")
	libraryWoWAddons := flag.String("library-wow-addons", os.Getenv("LIBRARY_WOW_ADDONS"),
		`JSON list of WoW addons the Library installs and keeps updated, e.g. [{"name":"ConsolePort","source":{"type":"github","repo":"seblindfors/ConsolePort","asset":"ConsolePort-*.zip"},"flavors":["retail"]}]. Addons dropped from it are uninstalled`)
	libraryGPUClaimTemplate := flag.String("library-gpu-claim-template", "",
		"ResourceClaimTemplate the Library pod takes a GPU from. The EA app keys its saved sign-in to the GPU it sees, so name one that picks the card the EA app's session Apps run on. Empty: no GPU")
	libraryIdleTimeout := flag.Duration("library-idle-timeout", controllers.DefaultLibraryIdleTimeout,
		"How long the Library may go without browser traffic (and with nothing downloading) before it is stopped")
	libraryMaxRuntime := flag.Duration("library-max-runtime", controllers.DefaultLibraryMaxRuntime,
		"How long the Library stays up after the last user-opened page load, even with a tab still open (unless downloading)")
	catalogueSteamApp := flag.String("catalogue-steam-app", "",
		"App copied for each installed Steam game (its pod template runs $"+controllers.LaunchCommandEnv+"). Empty: Steam games are not catalogued. Needs --library-port")
	catalogueHeroicApp := flag.String("catalogue-heroic-app", "",
		"App copied for each installed Epic/GOG game, launched through Heroic. Empty: Heroic games are not catalogued. Needs --library-port")
	catalogueNexusApp := flag.String("catalogue-nexus-app", "",
		"App copied for each Microsoft Store game installed with Xodus Nexus. Empty: Nexus games are not catalogued. Needs --library-port")
	catalogueEAappApp := flag.String("catalogue-eaapp-app", "",
		"App copied for each EA game installed with the EA app (its pod template runs launch-eaapp, which reads $EAAPP_PRODUCT; set spec.requireAppPod). Empty: EA app games are not catalogued. Needs --library-port")
	catalogueBattlenetApp := flag.String("catalogue-battlenet-app", "",
		"App copied for each Blizzard game installed with Battle.net (its pod template runs launch-battlenet, which reads $BATTLENET_PRODUCT). Empty: Battle.net games are not catalogued. Needs --library-port")
	rommURL := flag.String("romm-url", "",
		"RomM's base URL, e.g. http://romm.games.svc:8080; its token is read from $ROMM_TOKEN. Empty: ROMs are not catalogued")
	rommApp := flag.String("romm-app", "",
		"App copied for each playable RomM ROM (a RetroArch session; its pod template mounts RomM's library at "+controllers.RomMLibraryPath+" and runs $"+controllers.LaunchCommandEnv+"). Required with --romm-url")
	rommCollection := flag.Int("romm-collection-id", 0,
		"Only catalogue the ROMs in this RomM collection. 0: every ROM")
	provisionGroup := flag.String("provision-group", os.Getenv("PROVISION_GROUP"),
		"Group whose members get a User with a library of their own on first Library sign-in. Needs --library-port")
	provisionAllowedUsers := flag.String("provision-allowed-users", os.Getenv("PROVISION_ALLOWED_USERS"),
		"Comma-separated usernames (as in --library-user-header) provisioned whatever their groups, for proxies that send none. "+
			"Off when this and --provision-group are both empty")
	libraryGroupsHeader := flag.String("library-groups-header", cmp.Or(os.Getenv("LIBRARY_GROUPS_HEADER"), controllers.DefaultLibraryGroupsHeader),
		"Header the trusted proxy lists the signed-in user's groups in")
	libraryGroupsSeparator := flag.String("library-groups-separator", cmp.Or(os.Getenv("LIBRARY_GROUPS_SEPARATOR"), controllers.DefaultLibraryGroupsSeparator),
		"Separator between the groups in --library-groups-header")
	provisionUserTemplate := flag.String("provision-user-template", os.Getenv("PROVISION_USER_TEMPLATE"),
		"JSON or YAML User spec (resources, volumes, sidecarPolicies; no library) every provisioned User gets")
	provisionHomeClass := flag.String("provision-home-storage-class", os.Getenv("PROVISION_HOME_STORAGE_CLASS"),
		"StorageClass of a provisioned User's Steam home PVC. Empty: the cluster default")
	provisionHomeSize := flag.String("provision-home-size", cmp.Or(os.Getenv("PROVISION_HOME_SIZE"), "100Gi"),
		"Size of a provisioned User's Steam home PVC")
	provisionGamesClass := flag.String("provision-games-storage-class", os.Getenv("PROVISION_GAMES_STORAGE_CLASS"),
		"StorageClass of a provisioned User's game library PVC. Empty: the cluster default")
	provisionGamesSize := flag.String("provision-games-size", cmp.Or(os.Getenv("PROVISION_GAMES_SIZE"), "1Ti"),
		"Size of a provisioned User's game library PVC")
	klog.InitFlags(nil)
	flag.Parse()

	portRange, err := controllers.ParsePortRange(*sessionPortRange)
	if err != nil {
		klog.Fatalf("--session-port-range: %v", err)
	}
	var vrRange controllers.PortRange
	if *vrPortRange != "" {
		if vrRange, err = controllers.ParseVRPortRange(*vrPortRange); err != nil {
			klog.Fatalf("--vr-port-range: %v", err)
		}
		if vrRange.Overlaps(portRange) {
			klog.Fatalf("--vr-port-range %s overlaps --session-port-range %s", *vrPortRange, *sessionPortRange)
		}
	}
	nodeSelector, err := labels.ConvertSelectorToLabelsMap(*sessionNodeSelector)
	if err != nil {
		klog.Fatalf("--session-node-selector: %v", err)
	}
	if *appPodHostDir != "" {
		if !path.IsAbs(*appPodHostDir) || path.Clean(*appPodHostDir) == "/" {
			klog.Fatalf("--app-pod-host-dir must be an absolute directory other than /, got %q", *appPodHostDir)
		}
		*appPodHostDir = path.Clean(*appPodHostDir)
	}
	if *vrWheel && *appPodHostDir == "" {
		klog.Fatal("--vr-wheel needs --app-pod-host-dir: the wheel's node is published through the Session's host directory")
	}
	tolerations, err := controllers.ParseTolerations(*sessionTolerations)
	if err != nil {
		klog.Fatalf("--session-tolerations: %v", err)
	}

	if *maxSessions == 0 || *maxSessions < -1 {
		klog.Fatal("--max-concurrent-sessions must be >= 1, or -1 for unlimited")
	}
	if *disconnectGracePeriod < 0 {
		klog.Fatalf("--disconnect-grace-period must not be negative, got %s", *disconnectGracePeriod)
	}

	libraryTrusted, err := util.ParsePrefixes(*libraryTrustedProxies)
	if err != nil {
		klog.Fatalf("--library-trusted-proxies: %v", err)
	}
	if *libraryPort != 0 && (len(libraryTrusted) == 0 || *libraryProxySecretFile == "" || *libraryHomePVC == "" || *libraryGamesPVC == "") {
		klog.Fatal("--library-port requires --library-trusted-proxies, --library-proxy-secret-file, --library-home-pvc and --library-games-pvc")
	}
	var libraryProxySecret []byte
	if *libraryPort != 0 {
		if libraryProxySecret, err = readProxySecret(*libraryProxySecretFile); err != nil {
			klog.Fatalf("--library-proxy-secret-file: %v", err)
		}
	}
	headsetsProxySecret, err := readHeadsetsProxySecret(*headsetsProxySecretFile, *libraryPort, libraryProxySecret)
	if err != nil {
		klog.Fatalf("--headsets-proxy-secret-file: %v", err)
	}
	// An invalid name ("X Bad:") never arrives, so every visitor would get
	// the shared Library.
	if *libraryPort != 0 && !httpguts.ValidHeaderFieldName(*libraryUserHeader) {
		klog.Fatalf("--library-user-header %q is not a valid header name", *libraryUserHeader)
	}
	if *libraryPort < 0 || *libraryPort > 65535 {
		klog.Fatalf("--library-port must be 0-65535, got %d", *libraryPort)
	}
	for _, p := range libraryTrusted {
		if p.Bits() == 0 {
			klog.Fatalf("--library-trusted-proxies: %s would trust every peer", p)
		}
	}
	if pathErr := controllers.ValidateLibraryGamesPath(*libraryGamesPath); *libraryPort != 0 && pathErr != nil {
		klog.Fatalf("--library-games-path: %v", pathErr)
	}
	// Not fatal: one typo in an optional Library value must not stop game
	// sessions. The Library then leaves the installed addons as they are.
	wowAddons, wowAddonsErr := controllers.ParseWoWAddons(*libraryWoWAddons)
	if wowAddonsErr != nil {
		klog.Errorf("--library-wow-addons: %v; the Library leaves WoW addons as they are", wowAddonsErr)
	}
	if *libraryPort == 0 && (*catalogueSteamApp != "" || *catalogueHeroicApp != "" || *catalogueNexusApp != "" || *catalogueBattlenetApp != "" || *catalogueEAappApp != "") {
		klog.Fatal("--catalogue-steam-app, --catalogue-heroic-app, --catalogue-nexus-app, --catalogue-battlenet-app and --catalogue-eaapp-app need --library-port: the catalogue is read from the Library")
	}
	if *libraryIdleTimeout <= 0 {
		klog.Fatalf("--library-idle-timeout must be positive, got %s", *libraryIdleTimeout)
	}
	if *libraryMaxRuntime <= 0 {
		klog.Fatalf("--library-max-runtime must be positive, got %s", *libraryMaxRuntime)
	}

	if (*rommURL == "") != (*rommApp == "") {
		klog.Fatal("--romm-url and --romm-app go together")
	}

	var provisionOpts controllers.ProvisionerOptions
	if *provisionGroup != "" || *provisionAllowedUsers != "" {
		if *libraryPort == 0 {
			klog.Fatal("--provision-group and --provision-allowed-users need --library-port: Users are provisioned on Library sign-in")
		}
		if provisionOpts, err = provisionerOptions(*provisionGroup, *provisionAllowedUsers, *libraryGroupsHeader, *libraryGroupsSeparator,
			*provisionUserTemplate, *provisionHomeClass, *provisionHomeSize, *provisionGamesClass, *provisionGamesSize); err != nil {
			klog.Fatalf("provisioning: %v", err)
		}
		provisionOpts.SharedHomePVC, provisionOpts.SharedGamesPVC = *libraryHomePVC, *libraryGamesPVC
	}

	restConfig, err := util.GetRESTConfig()
	if err != nil {
		klog.Fatal("Error getting Kubernetes config", err)
	}
	k8sClient, direwolfClient, gatewayClient, _, err := util.GetKubernetesClients()
	if err != nil {
		klog.Fatal("Error getting Kubernetes clients", err)
	}

	// Just create all the informers and warm them up before starting anything
	// to keep things simple.
	direwolfFactory := externalversions.NewSharedInformerFactoryWithOptions(
		direwolfClient, 15*time.Minute, externalversions.WithNamespace(*namespace))
	appInformer := direwolfFactory.Direwolf().V1alpha1().Apps().Informer()
	userInformer := direwolfFactory.Direwolf().V1alpha1().Users().Informer()
	sessionInformer := direwolfFactory.Direwolf().V1alpha1().Sessions().Informer()
	pairingInformer := direwolfFactory.Direwolf().V1alpha1().Pairings().Informer()
	headsetInformer := direwolfFactory.Direwolf().V1alpha1().Headsets().Informer()
	direwolfFactory.Start(appContext.Done())
	defer direwolfFactory.Shutdown()

	// Only session pods: the operator has no business caching the rest.
	k8sFactory := informers.NewSharedInformerFactoryWithOptions(
		k8sClient, 15*time.Minute, informers.WithNamespace(*namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = labels.SelectorFromSet(labels.Set{
				direwolfv1alpha1.SessionPodLabel: direwolfv1alpha1.SessionPodLabelValue,
			}).String()
		}))
	podInformer := k8sFactory.Core().V1().Pods().Informer()
	k8sFactory.Start(appContext.Done())
	defer k8sFactory.Shutdown()

	// The Library pod, apart from session pods: the nri-input plugin hands
	// input devices to anything carrying the session label.
	libraryFactory := informers.NewSharedInformerFactoryWithOptions(
		k8sClient, 15*time.Minute, informers.WithNamespace(*namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = labels.SelectorFromSet(labels.Set{
				direwolfv1alpha1.LibraryPodLabel: direwolfv1alpha1.LibraryPodLabelValue,
			}).String()
		}))
	libraryPodInformer := libraryFactory.Core().V1().Pods().Informer()
	libraryFactory.Start(appContext.Done())
	defer libraryFactory.Shutdown()

	k8sFactory.WaitForCacheSync(appContext.Done())
	direwolfFactory.WaitForCacheSync(appContext.Done())
	libraryFactory.WaitForCacheSync(appContext.Done())

	// Run a leader election so that only one instance of operator is running
	// at a time in the cluster for a single namespace.
	lock, err := resourcelock.New(
		resourcelock.LeasesResourceLock,
		*namespace,
		"direwolf-controller",
		k8sClient.CoreV1(),
		k8sClient.CoordinationV1(),
		resourcelock.ResourceLockConfig{
			Identity: *holderIdentity,
		},
	)
	if err != nil {
		klog.Fatal("Error creating resource lock", err)
	}

	// Only Warning Events on Apps, for Sessions ended over their spec.
	eventBroadcaster := record.NewBroadcaster(record.WithContext(appContext))
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: k8sClient.CoreV1().Events(*namespace)})
	defer eventBroadcaster.Shutdown()

	sessionController := controllers.NewSessionController(
		k8sClient,
		gatewayClient.GatewayV1alpha2().TCPRoutes(*namespace),
		gatewayClient.GatewayV1alpha2().UDPRoutes(*namespace),
		direwolfClient.DirewolfV1alpha1().Sessions(*namespace),
		generic.NewInformer[*direwolfv1alpha1.Session](sessionInformer),
		generic.NewInformer[*direwolfv1alpha1.App](appInformer),
		generic.NewInformer[*direwolfv1alpha1.User](userInformer),
		direwolfClient.DirewolfV1alpha1().Apps(*namespace),
		direwolfClient.DirewolfV1alpha1().Users(*namespace),
		generic.NewInformer[*corev1.Pod](podInformer),
		direwolfClient.DirewolfV1alpha1().Pairings(*namespace),
		generic.NewInformer[*direwolfv1alpha1.Pairing](pairingInformer),
		eventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "direwolf-operator"}),
		controllers.SessionControllerOptions{
			WolfAgentImage:      *wolfAgentImage,
			SessionPortRange:    portRange,
			VRPortRange:         vrRange,
			SessionNodeSelector: nodeSelector,
			AppPodHostDir:       *appPodHostDir,
			VRWheel:             *vrWheel,
			SessionTolerations:  tolerations,
			LibraryHomePVC:      *libraryHomePVC,
			LibraryGamesPVC:     *libraryGamesPVC,

			DisconnectGracePeriod: *disconnectGracePeriod,
		},
	)
	sessionController.WatchHeadsets(
		direwolfClient.DirewolfV1alpha1().Headsets(*namespace),
		generic.NewInformer[*direwolfv1alpha1.Headset](headsetInformer),
	)

	var libraryController *controllers.LibraryController
	var catalogueBaseChanged <-chan struct{}
	if *libraryPort != 0 {
		libraryController = controllers.NewLibraryController(
			*namespace,
			k8sClient,
			direwolfClient.DirewolfV1alpha1().Sessions(*namespace),
			direwolfClient.DirewolfV1alpha1().Users(*namespace),
			generic.NewInformer[*corev1.Pod](libraryPodInformer),
			controllers.NewPodExecutor(restConfig, k8sClient),
			controllers.LibraryControllerOptions{
				Image:            *libraryImage,
				HomePVC:          *libraryHomePVC,
				GamesPVC:         *libraryGamesPVC,
				GamesPath:        *libraryGamesPath,
				GPUClaimTemplate: *libraryGPUClaimTemplate,
				NodeSelector:     nodeSelector,
				Tolerations:      tolerations,
				IdleTimeout:      *libraryIdleTimeout,
				MaxRuntime:       *libraryMaxRuntime,
				WoWAddons:        wowAddons,
				WoWAddonsInvalid: wowAddonsErr != nil,
			},
		)
		if err = libraryController.WatchCloseRequests(pairingInformer, direwolfClient.DirewolfV1alpha1().Pairings(*namespace)); err != nil {
			klog.Fatalf("Library: %v", err)
		}
		if *catalogueSteamApp != "" || *catalogueHeroicApp != "" || *catalogueNexusApp != "" || *catalogueBattlenetApp != "" || *catalogueEAappApp != "" {
			libraryController.Catalogue = controllers.NewCatalogue(
				direwolfClient.DirewolfV1alpha1().Apps(*namespace),
				libraryController.Exec,
				*libraryGamesPath,
				controllers.CatalogueOptions{SteamBaseApp: *catalogueSteamApp, HeroicBaseApp: *catalogueHeroicApp, NexusBaseApp: *catalogueNexusApp, BattlenetBaseApp: *catalogueBattlenetApp, EAappBaseApp: *catalogueEAappApp},
			)
			libraryController.Catalogue.Users = direwolfClient.DirewolfV1alpha1().Users(*namespace)
			catalogueBaseChanged, err = libraryController.Catalogue.BaseAppChanges(appInformer)
			if err != nil {
				klog.Fatalf("Catalogue: %v", err)
			}
		}
		// Every replica serves the page (activity is recorded on the pod);
		// only the leader runs the idle check.
		libraryServer := controllers.NewLibraryServer(
			libraryController,
			generic.NewLister[*corev1.Pod](libraryPodInformer.GetIndexer()).Namespaced(*namespace),
			generic.NewLister[*direwolfv1alpha1.User](userInformer.GetIndexer()).Namespaced(*namespace),
			*libraryUserHeader,
			libraryTrusted,
			libraryProxySecret,
		)
		// The VR page (XERK-2670) has the headsets host: never the
		// Library's.
		libraryServer.HeadsetsSecret = headsetsProxySecret
		if headsetsProxySecret != nil && *vrPortRange != "" {
			libraryServer.VRLaunch = &controllers.VRLaunch{
				Apps:                  generic.NewLister[*direwolfv1alpha1.App](appInformer.GetIndexer()).Namespaced(*namespace),
				Headsets:              generic.NewLister[*direwolfv1alpha1.Headset](headsetInformer.GetIndexer()).Namespaced(*namespace),
				Sessions:              direwolfClient.DirewolfV1alpha1().Sessions(*namespace),
				Pods:                  k8sClient.CoreV1().Pods(*namespace),
				SessionCache:          generic.NewLister[*direwolfv1alpha1.Session](sessionInformer.GetIndexer()).Namespaced(*namespace),
				SessionPods:           generic.NewLister[*corev1.Pod](podInformer.GetIndexer()).Namespaced(*namespace),
				Status:                sessionController.ReadVRStatus,
				MaxConcurrentSessions: *maxSessions,
			}
		}
		if provisionOpts.Enabled() {
			libraryServer.Provisioner = controllers.NewProvisioner(
				*namespace,
				generic.NewLister[*direwolfv1alpha1.User](userInformer.GetIndexer()).Namespaced(*namespace),
				direwolfClient.DirewolfV1alpha1().Users(*namespace),
				k8sClient.CoreV1().PersistentVolumeClaims(*namespace),
				&provisionOpts,
			)
		}
		go func() {
			if runErr := libraryServer.Run(appContext, *libraryPort); runErr != nil {
				klog.Errorf("Library server failed: %v", runErr)
				appCancel()
			}
		}()
	}

	var romm *controllers.RomM
	var rommBaseChanged <-chan struct{}
	if *rommURL != "" {
		romm, err = controllers.NewRomM(direwolfClient.DirewolfV1alpha1().Apps(*namespace),
			*rommURL, os.Getenv("ROMM_TOKEN"), *rommApp, *rommCollection)
		if err != nil {
			klog.Fatalf("RomM: %v", err)
		}
		rommBaseChanged, err = romm.Catalogue.BaseAppChanges(appInformer)
		if err != nil {
			klog.Fatalf("RomM: %v", err)
		}
	}

	leaderelection.RunOrDie(appContext, leaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: 15 * time.Second,
		RenewDeadline: 10 * time.Second,
		RetryPeriod:   2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				klog.Info("started leading")
				if libraryController != nil {
					go func() {
						err := libraryController.Run(appContext)
						if err != nil && !errors.Is(err, context.Canceled) {
							klog.Errorf("error running library controller: %v", err)
							appCancel()
						}
					}()
				}
				if catalogueBaseChanged != nil {
					// A base App change reaches its games without a Library scan.
					go libraryController.Catalogue.RunRefresh(appContext, catalogueBaseChanged)
				}
				if romm != nil {
					// A base App change reaches the ROMs' Apps at once, and
					// also while RomM is unreachable (its scan syncs nothing).
					go romm.Catalogue.RunRefresh(appContext, rommBaseChanged)
					go func() {
						if err := romm.Run(appContext); err != nil && !errors.Is(err, context.Canceled) {
							klog.Errorf("error running RomM sync: %v", err)
						}
					}()
				}
				err := sessionController.Run(appContext)
				if err != nil && !errors.Is(err, context.Canceled) {
					klog.Errorf("error running session controller: %v", err)
					appCancel()
				}
			},
			OnStoppedLeading: func() {
				appCancel()
			},
			OnNewLeader: func(identity string) {
				klog.InfoS("new leader", "holderIdentity", identity)
			},
		},
	})
	klog.Info("Shutting down")
}

// readProxySecret reads a proxy shared secret, trimmed of surrounding
// whitespace, refusing one shorter than controllers.MinLibraryProxySecretLen
// so a placeholder or truncated file fails at startup.
func readProxySecret(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the flag
	}
	secret := bytes.TrimSpace(raw)
	if len(secret) < controllers.MinLibraryProxySecretLen {
		return nil, fmt.Errorf("secret is %d bytes, want at least %d", len(secret), controllers.MinLibraryProxySecretLen)
	}
	return secret, nil
}

// readHeadsetsProxySecret reads the headset page's proxy secret; nil for no
// page (no file).
func readHeadsetsProxySecret(path string, libraryPort int, librarySecret []byte) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	if libraryPort == 0 {
		return nil, errors.New("needs --library-port: the library server serves the page")
	}
	secret, err := readProxySecret(path)
	if err != nil {
		return nil, err
	}
	// The secret is what tells the two hosts apart.
	if bytes.Equal(secret, librarySecret) {
		return nil, errors.New("must differ from --library-proxy-secret-file")
	}
	return secret, nil
}

// provisionerOptions validates the provisioning flags.
func provisionerOptions(group, allowedUsers, groupsHeader, separator, userTemplate, homeClass, homeSize, gamesClass, gamesSize string) (controllers.ProvisionerOptions, error) {
	opts := controllers.ProvisionerOptions{Group: group, GroupsHeader: groupsHeader, GroupsSeparator: separator}
	if strings.TrimSpace(group) != group {
		return opts, fmt.Errorf("--provision-group %q has surrounding spaces, so no group would ever match", group)
	}
	userNames := map[string]string{}
	// Spaces around a name are the list's formatting, never part of a
	// username; empty entries (a trailing comma) are dropped.
	for u := range strings.SplitSeq(allowedUsers, ",") {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		// Ensure refuses such a username at every sign-in, and a second
		// username mapping to the same User; say so now.
		name, err := direwolfv1alpha1.UserNameFor(u)
		if err != nil {
			return opts, fmt.Errorf("--provision-allowed-users: %q can never be provisioned: %w", u, err)
		}
		if other, dup := userNames[name]; dup {
			return opts, fmt.Errorf("--provision-allowed-users: %q and %q both map to User %s; only one could ever sign in", other, u, name)
		}
		userNames[name] = u
		opts.AllowedUsers = append(opts.AllowedUsers, u)
	}
	if allowedUsers != "" && len(opts.AllowedUsers) == 0 {
		return opts, fmt.Errorf("--provision-allowed-users %q names no one", allowedUsers)
	}
	if groupsHeader == "" || separator == "" {
		return opts, errors.New("--library-groups-header and --library-groups-separator must not be empty")
	}
	// An invalid name ("X Bad:") never arrives, so no member would match.
	if !httpguts.ValidHeaderFieldName(groupsHeader) {
		return opts, fmt.Errorf("--library-groups-header %q is not a valid header name", groupsHeader)
	}
	var err error
	if opts.UserTemplate, err = controllers.ParseProvisionUserTemplate(userTemplate); err != nil {
		return opts, fmt.Errorf("--provision-user-template: %w", err)
	}
	opts.Home.StorageClassName, opts.Games.StorageClassName = homeClass, gamesClass
	for _, c := range []struct {
		flag, value string
		into        *resource.Quantity
	}{{"--provision-home-size", homeSize, &opts.Home.Size}, {"--provision-games-size", gamesSize, &opts.Games.Size}} {
		q, parseErr := resource.ParseQuantity(c.value)
		if parseErr != nil || q.Sign() <= 0 {
			return opts, fmt.Errorf("%s: want a positive quantity, got %q", c.flag, c.value)
		}
		*c.into = q
	}
	return opts, nil
}
