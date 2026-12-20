package controllers

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/webp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	v1alpha1types "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
	v1alpha1client "games-on-whales.github.io/direwolf/pkg/generated/clientset/versioned/typed/api/v1alpha1"
)

const (
	// catalogueScanInterval is how often the Library is scanned while it runs.
	// Games are only installed or uninstalled from the Library, so its pod is
	// the only place the catalogue can change (plus one last scan as it stops).
	catalogueScanInterval = 2 * time.Minute
	// catalogueRefreshInterval is how often the catalogue Apps are re-copied
	// from their base Apps with no base App change seen: it heals a missed
	// event or a refresh that lost a write conflict.
	catalogueRefreshInterval = 10 * time.Minute
	// catalogueRefreshPageSize is how many Apps one page of Refresh's LIST
	// holds; each carries up to catalogueMaxArtBytes of cover.
	catalogueRefreshPageSize = 20

	// catalogueIDAnnotation is the store's own ID of the game (Steam appid,
	// Heroic appName); App names are derived from it and may be lossy.
	catalogueIDAnnotation = "direwolf/catalogue-id"
	// catalogueArtAnnotation is the URL appAssetWebP was fetched from, so art
	// is fetched once, not on every scan.
	catalogueArtAnnotation = "direwolf/catalogue-art"

	// LaunchCommandEnv is set on every container of a catalogue App: the
	// shell command line that starts the game. The base App's container runs
	// it once the session is up (e.g. `exec sh -c "$DIREWOLF_LAUNCH_COMMAND"`).
	LaunchCommandEnv = "DIREWOLF_LAUNCH_COMMAND"
	// battlenetProductEnv names a Battle.net catalogue App's game for the
	// battlenet image's launch-battlenet, which never runs a shell line.
	battlenetProductEnv = "BATTLENET_PRODUCT"
	// eaappProductEnv names an EA app catalogue App's game for the eaapp
	// image's launch-eaapp, as BATTLENET_PRODUCT does for Battle.net.
	eaappProductEnv = "EAAPP_PRODUCT"

	// A Library that reports more games than this is not believed: every one
	// becomes an App CR.
	catalogueMaxGames = 1000
	// Box art is stored in the App CR (etcd's object limit is 1.5MiB).
	catalogueMaxArtBytes = 1 << 20
	// A game whose art could not be fetched is retried this much later.
	catalogueArtRetry = 6 * time.Hour
	// Moonlight's app title limit (App.spec.title MaxLength).
	catalogueMaxTitle = 63
	// Biggest cover accepted, per side: moonlight-proxy decodes it in full
	// on every /appasset request.
	catalogueMaxArtSide = 4096
	// logoCoverWidth and logoCoverHeight bound a cover withLogo draws: the
	// box art size moonlight-proxy serves.
	logoCoverWidth  = 600
	logoCoverHeight = 800
	// logoCoverMaxPixels caps each image withLogo decodes: 32 MiB decoded at
	// 16 bits per channel. Forever's art is 960x1880, its logo 882x718.
	logoCoverMaxPixels = 2048 * 2048

	// Size caps on what the Library (user-writable) may hand the operator,
	// whose memory limit is 256Mi: an appmanifest is ~1KiB, Heroic's library
	// caches a few MiB. A file over its cap fails the scan, never drops a game.
	catalogueMaxManifestBytes = 64 << 10
	catalogueMaxStoreBytes    = 8 << 20
	// The art fetched in one periodic scan shares this budget, so new games
	// delay the idle check by at most this. The final scan in stop() fetches
	// none: it runs while the Library holds the Steam lock.
	catalogueArtBudget  = 20 * time.Second
	catalogueArtTimeout = 10 * time.Second
	// A Nexus game's Store catalog entry (its image list) is looked up again
	// this much later; the reply is capped at storeCatalogMaxBytes.
	storeCatalogTTL      = 24 * time.Hour
	storeCatalogMaxBytes = 4 << 20
	storeArtMaxURLs      = 4
	// catalogueScanTimeout ends the scan script in the pod (coreutils
	// timeout), inside libraryExecTimeout.
	catalogueScanTimeout = "25"
	// vdfMaxDepth bounds the parser's recursion; appmanifests nest 3 deep.
	vdfMaxDepth = 16
)

// Heroic's stores under the Library's ~/.config/heroic (the .deb build).
const (
	heroicLegendaryInstalled = libraryHome + "/.config/heroic/legendaryConfig/legendary/installed.json"
	heroicGOGInstalled       = libraryHome + "/.config/heroic/gog_store/installed.json"
	heroicLegendaryLibrary   = libraryHome + "/.config/heroic/store_cache/legendary_library.json"
	heroicGOGLibrary         = libraryHome + "/.config/heroic/store_cache/gog_library.json"
)

// nexusState is Xodus Nexus's launcher state (installed games, downloads,
// settings), written atomically (temp file + rename). The directory is
// Electron's userData, named after the packaged app.asar's package.json
// "name" (xodus-nexus): it has no productName, so not "Xodus Nexus".
const nexusState = libraryHome + "/.config/xodus-nexus/launcher-state.json"

// nexusGameID is what a Nexus game ID must look like to be launched: it goes
// into a shell line. Nexus itself accepts exactly this for --launch-game
// (game-shortcuts.ts validId).
var nexusGameID = regexp.MustCompile(`^[a-f0-9]{16}$`)

// battlenetProductDB is the Battle.net Agent's record of installed products
// (protobuf), in the prefix the Library's battlenet wrapper runs the client in.
const battlenetProductDB = libraryHome + "/.local/share/battlenet/pfx/drive_c/ProgramData/Battle.net/Agent/product.db"

// battlenetProduct is a Blizzard game the catalogue makes an App for.
type battlenetProduct struct {
	title string
	art   []string // fixed URLs on artHosts, best first: never from the Library's files
	// logo, if set, is a fixed URL on artHosts of the game's logo, drawn over
	// the top of its art: for a game whose only portrait art is textless.
	logo string
}

// battlenetProducts are the games catalogued, by their uid in product.db.
// Only the uids launch-battlenet accepts (its case list, held equal by
// TestBattlenetProductsLaunchable): any other would be an App that only
// ends its session. The uid goes into a shell line and BATTLENET_PRODUCT.
var battlenetProducts = map[string]battlenetProduct{
	// Blizzard's Midnight box art, which carries the game's logo (Wikipedia's
	// copy: Blizzard's sites only publish it landscape or without the logo),
	// then Blizzard's textless 12.0 key art if that copy moves.
	"wow": {"World of Warcraft", []string{
		"https://upload.wikimedia.org/wikipedia/en/e/e1/World_of_Warcraft_Midnight_cover_art.jpg",
		"https://blz-contentstack-images.akamaized.net/v3/assets/blta8f9a8e092360c6c/blt32d88afeaf869b25/68a34c30a317901872445d82/WoW_12.0_600x800.png",
	}, ""},
	// WoW Forever installs as its own product (_forever_). Its tile must not
	// reuse retail's cover, or Moonlight shows two identical WoW tiles.
	// Blizzard publishes no portrait Forever cover with its title, so its
	// Forever page's portrait key art (960x1880, textless) gets the page's
	// logo drawn on; then that page's near-square cut of the same painting.
	"wowf": {"World of Warcraft: Forever", []string{
		"https://blz-contentstack-images.akamaized.net/v3/assets/blt9c12f249ac15c7ec/blt09d4f876d494a584/6aa1ead14b66aa844291d284/masthead-bg-sm.jpg",
		"https://blz-contentstack-images.akamaized.net/v3/assets/blt9c12f249ac15c7ec/blt27ce9eca34bd523d/6aa1eb902c0580208d273e42/masthead-art-md.jpg",
	}, "https://blz-contentstack-images.akamaized.net/v3/assets/blt9c12f249ac15c7ec/blt527dd61848a757c7/6aa3316cad92093ee45628fd/camelot-logo-gamepage.png"},
}

// battlenetUID is what a product.db uid may look like to be logged by name.
var battlenetUID = regexp.MustCompile(`^[a-z0-9_.-]{1,32}$`)

// eaappInstallerData is where an EA app game folder on the games volume
// keeps its installer manifest (<games>/eaapp/<folder>/__Installer/...): the
// EA app takes the game's contentID from it (XERK-4873). The scan reads these,
// not an EA app record in the prefix: where the client lists installed games
// is unrecorded until XERK-4900 signs in.
const eaappInstallerData = "/__Installer/installerdata.xml"

// eaappExes is the folder, in the scan's archive, of one file per EA app game
// folder (named after it) listing the folder's top-level .exe files, each
// ending in a NUL: a game gets an App only once its executable is there, so a download
// whose manifest arrived first gets none.
const eaappExes = "/direwolf-eaapp-exes/"

// eaappProduct is an EA app game the catalogue makes an App for.
type eaappProduct struct {
	offer string   // the contentID its installerdata.xml lists, and launch-eaapp's offer id
	exe   string   // its executable in the game folder, any case
	title string   // Moonlight title
	art   []string // fixed URLs on artHosts, best first: never from the Library's files
}

// eaappProducts are the games catalogued, by launch-eaapp's product name.
// Only the products launch-eaapp accepts, with its offer ids and executables
// (held equal by TestEAappProductsLaunchable): any other would be an App that
// only ends its session. The name goes into a shell line and EAAPP_PRODUCT.
// swbf2's offer id and executable are unverified until XERK-4900 (eaapp.md).
var eaappProducts = map[string]eaappProduct{
	// Steam's 600x900 library capsule of the same game (Steam app 1237950).
	"swbf2": {"1035052", "starwarsbattlefrontii.exe", "STAR WARS Battlefront II", []string{
		"https://shared.steamstatic.com/store_item_assets/steam/apps/1237950/library_600x900_2x.jpg",
		"https://steamcdn-a.akamaihd.net/steam/apps/1237950/library_600x900_2x.jpg",
	}},
}

// storeProductID is a Microsoft Store product ID (9P8MK4NC0LJB). It goes into
// the Store catalog lookup's query string.
var storeProductID = regexp.MustCompile(`^[0-9A-Z]{12}$`)

// storeCatalogURL is the public Microsoft Store catalog; %s is a product ID.
const storeCatalogURL = "https://displaycatalog.mp.microsoft.com/v7.0/products?bigIds=%s&market=US&languages=en-us"

// storeArtPurposes are the Store catalog image kinds used for a Nexus game's
// Moonlight art, best first. Nexus's own cover is the square BoxArt, which
// Moonlight's portrait tiles squash; Poster is 2:3 and BrandedKeyArt ~3:4.
// Poster is asked for at 600x900 (the image service scales on request): full
// size can exceed catalogueMaxArtBytes.
var storeArtPurposes = []struct{ purpose, query string }{
	{"Poster", "?w=600&h=900"},
	{"BrandedKeyArt", ""},
}

// heroicAppName is what a Heroic appName may look like to be launched: it is
// put into a shell command line and a heroic:// URL.
var heroicAppName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// steamTools matches the names of Steam appmanifests that are not games
// (Proton builds, runtimes, redistributables), not games named "Proton ...".
var steamTools = regexp.MustCompile(`^(Proton( [0-9].*| Experimental| Hotfix| Next| EasyAntiCheat Runtime| BattlEye Runtime)?|Steam Linux Runtime( .*)?|Steamworks Common Redistributables|SteamVR)$`)

// steamFullyInstalled is the StateFlags bit Steam sets once a game is
// installed and not mid-download or mid-update-from-scratch.
const steamFullyInstalled = 4

// artHosts are the only hosts box art is fetched from (https, every redirect
// too). The URLs come from files in the Library, which its desktop user can
// write, so anything else would let them point the operator at in-cluster
// services and read the reply back as an App's box art.
// RomM's covers come from its metadata sources (IGDB, SteamGridDB, libretro
// thumbnails, MobyGames); Nexus's from the Microsoft Store and Xbox image CDNs;
// Battle.net's from Blizzard's and Wikipedia's (battlenetProducts, fixed in code);
// the EA app's from Steam's (eaappProducts, fixed in code).
var artHosts = []string{
	"steamstatic.com", "akamaihd.net", "epicgames.com", "unrealengine.com", "gog-statics.com", "gog.com",
	"igdb.com", "steamgriddb.com", "libretro.com", "mobygames.com",
	"s-microsoft.com", "xboxlive.com",
	"blz-contentstack-images.akamaized.net", "upload.wikimedia.org",
}

type CatalogueOptions struct {
	// SteamBaseApp and HeroicBaseApp name the Apps whose spec (pod template,
	// Wolf config, volumes, GPU default) catalogue Apps of that launcher are
	// copied from. Empty: that launcher's games are not catalogued, and its
	// existing catalogue Apps are left alone.
	SteamBaseApp  string
	HeroicBaseApp string
	// NexusBaseApp names the App Xodus Nexus (Microsoft Store) games are
	// copied from.
	NexusBaseApp string
	// BattlenetBaseApp names the App Battle.net (Blizzard) games are copied
	// from.
	BattlenetBaseApp string
	// EAappBaseApp names the App EA app games are copied from.
	EAappBaseApp string
	// RomMBaseApp names the App RomM ROM entries are copied from. Only ever
	// set on RomM's own Catalogue: a Catalogue syncs every store it has a
	// base for, so the Library's would delete every RomM App as uninstalled.
	RomMBaseApp string
}

// catalogueGame is one installed game found in the Library.
type catalogueGame struct {
	Store  string // v1alpha1types.CatalogueStore*
	ID     string // Steam appid, Heroic appName, Nexus game ID, Battle.net uid or EA app product
	Title  string
	ArtURL []string // tried in order
	// Logo is a Battle.net game's logo URL, drawn over the top of its art.
	Logo string
	// StoreID is a Nexus game's Store product ID: its Store catalog art is
	// tried ahead of ArtURL.
	StoreID string
	// Launch is the launch command line of a RomM game (core and ROM path);
	// the other stores' are derived from Store and ID.
	Launch string
	// Owner is the User whose own library the game is installed in; "" for
	// the shared library (and RomM).
	Owner string
}

// Catalogue keeps one App per installed game in sync with the Library's Steam
// and Heroic installs. Scan is driven by the LibraryController (one worker);
// Sync and Refresh may run concurrently with it.
type Catalogue struct {
	Apps v1alpha1client.AppInterface
	// Users, when set, lets Refresh delete the Apps of a User's own library
	// once that User or their spec.library is gone (XERK-2502).
	Users     v1alpha1client.UserInterface
	Exec      PodExecutor
	GamesPath string
	// FetchArt returns the image at url; fetchArt by default.
	FetchArt func(ctx context.Context, url string) ([]byte, error)
	// StoreArt returns a Store product's portrait art URLs, best first;
	// storeArt by default.
	StoreArt func(ctx context.Context, storeID string) ([]string, error)
	CatalogueOptions

	now func() time.Time
	// lastScan is per library owner ("" the shared one). Only the
	// LibraryController's one worker touches it.
	lastScan  map[string]time.Time
	artFailed map[string]time.Time
	// storeArt caches StoreArt per product: its last good URLs and when to
	// look again (storeCatalogTTL after a success, catalogueArtRetry after a
	// failure, which keeps the last good URLs).
	storeArt map[string]storeArtEntry
	// mu serialises Sync and Refresh (artFailed, storeArt, and their App writes).
	mu sync.Mutex
}

func NewCatalogue(apps v1alpha1client.AppInterface, exec PodExecutor, gamesPath string, options CatalogueOptions) *Catalogue {
	client := newArtClient()
	return &Catalogue{
		Apps:             apps,
		Exec:             exec,
		GamesPath:        gamesPath,
		FetchArt:         func(ctx context.Context, u string) ([]byte, error) { return fetchArt(ctx, client, u) },
		StoreArt:         func(ctx context.Context, id string) ([]string, error) { return storeArt(ctx, client, id) },
		CatalogueOptions: options,
		now:              time.Now,
		lastScan:         map[string]time.Time{},
		artFailed:        map[string]time.Time{},
		storeArt:         map[string]storeArtEntry{},
	}
}

type storeArtEntry struct {
	urls []string
	next time.Time
}

// nonPublicPrefixes are routable-looking ranges that are not the public
// internet: carrier-grade NAT (often cluster/VPN space), benchmarking, and
// IPv6 translations that can reach private IPv4 (NAT64, 6to4).
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("::/96"),        // IPv4-compatible (deprecated)
	netip.MustParsePrefix("2001::/32"),    // Teredo
	netip.MustParsePrefix("240.0.0.0/4"),  // reserved
	netip.MustParsePrefix("192.0.0.0/24"), // IETF protocol assignments
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

// publicAddressOnly is a net.Dialer Control refusing non-public peers.
func publicAddressOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("box art address %q: %w", address, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("box art address %q: %w", address, err)
	}
	if ip = ip.Unmap(); !ip.IsGlobalUnicast() || ip.IsPrivate() || slices.ContainsFunc(nonPublicPrefixes, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return fmt.Errorf("box art host resolves to non-public address %s", ip)
	}
	return nil
}

// newArtClient fetches box art from artHosts only: every redirect is
// re-checked, and it only connects to public addresses, so an allowed name
// resolving to a cluster or metadata address gets nowhere either.
func newArtClient() *http.Client {
	dialer := &net.Dialer{Timeout: catalogueArtTimeout, Control: publicAddressOnly}
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // net/http's own type
	transport.DialContext = dialer.DialContext
	transport.Proxy = nil // the address check must see the real peer
	return &http.Client{Timeout: catalogueArtTimeout, Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return checkArtURL(req.URL)
	}}
}

// ScanDue reports whether a periodic scan of owner's library is due.
func (c *Catalogue) ScanDue(owner string) bool {
	return c.now().Sub(c.lastScan[owner]) >= catalogueScanInterval
}

// Scan reads the installed games from the running Library pod and syncs the
// catalogue Apps to them, fetching box art for at most artBudget (0: none).
// A scan that can't read or parse every file changes nothing, so a
// half-written store never uninstalls a game.
func (c *Catalogue) Scan(ctx context.Context, pod *corev1.Pod, artBudget time.Duration) error {
	owner := v1alpha1types.LibraryOwnerOf(pod.Labels)
	c.lastScan[owner] = c.now()
	ctx, cancel := context.WithTimeout(ctx, libraryExecTimeout+artBudget+30*time.Second)
	defer cancel()
	execCtx, execCancel := context.WithTimeout(ctx, libraryExecTimeout)
	out, err := c.Exec(execCtx, pod.Namespace, pod.Name, libraryContainer, catalogueScanCommand(c.GamesPath))
	execCancel()
	if err != nil {
		return fmt.Errorf("reading the Library's installs: %w", err)
	}
	files, err := readTar(out)
	if err != nil {
		return err
	}
	games, err := parseInstalls(files)
	if err != nil {
		return err
	}
	return c.syncLibrary(ctx, owner, games, artBudget)
}

// catalogueScanCommand tars every appmanifest in the default Steam library
// and in library folders on the games volume (as steamDownloadsCommand looks
// for downloads), plus Heroic's installed-games and library stores, Nexus's
// launcher state, Battle.net's product.db, and each EA app game folder's
// installerdata.xml with a list of the folder's .exe files. tar frames
// each file with its size, and fails (exit 1) on a file that changed while
// read, so a torn read fails the scan rather than parsing as fewer games.
// Symlinks are followed (-h; tar would otherwise archive an empty entry); a
// dangling one, an unreadable one, or a file over its size cap fails the scan.
// Nexus's state is archived from a copy without its inline covers.
func catalogueScanCommand(gamesPath string) []string {
	// As the desktop user (exec runs as root): -h follows symlinks that user
	// planted, which must not reach files only root can read.
	// A path the user can't reach must fail the scan, not read as missing (no
	// games, Apps deleted): reachable checks the deepest existing directory
	// on the way to it can be read and searched. It covers the stores, the
	// default libraries and every library in Steam's libraryfolders.vdf.
	// timeout: cancelling an exec does not kill its process in the pod, so a
	// stuck scan must end itself before libraryExecTimeout.
	return []string{"s6-setuidgid", libraryUnixUser, "timeout", catalogueScanTimeout, "sh", "-c", `
reachable() {
  p=$1
  case $p in /*) ;; *) echo "reachable: $p is not absolute" >&2; exit 1 ;; esac
  while [ ! -e "$p" ] && [ ! -L "$p" ] && [ "$p" != / ]; do
    p=${p%/*}; [ -n "$p" ] || p=/
  done
  if [ -d "$p" ] && { [ ! -r "$p" ] || [ ! -x "$p" ]; }; then
    echo "$p is not readable by $(id -un)" >&2; exit 1
  fi
}
# tmpdir makes the scratch directory for copies archived in place of a file.
tmp=
tmpdir() {
  [ -n "$tmp" ] && return
  tmp=$(mktemp -d) || exit 1
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' HUP INT TERM
}
# $5, Nexus's state, stays in "$@" with the other stores.
max_manifest=$1 max_store=$2 home=$3 games=$4 nexus=$5; shift 4
for f in "$@" "$home/.local/share/Steam/steamapps/x" "$games/x" "$games/steamapps/x" "$games/eaapp/x"; do reachable "$f"; done
# Every EA app game folder's manifest: the glob below silently skips one it
# cannot reach, which would read as the game uninstalled. stat says why it
# is missing, at any link or depth (the kernel resolves every link on the
# way): only no such file (no game, a dangling link), not a directory (a
# plain file) or a link loop read as no game there; anything else, such as
# Permission denied or an I/O error, fails the scan. The error ends stat's
# message, after the quoted path, so a folder's name cannot fake it.
for d in "$games"/eaapp/*; do
  f=$d/__Installer/installerdata.xml
  [ -e "$f" ] && continue
  err=$(LC_ALL=C stat -L -- "$f" 2>&1 >/dev/null)
  case $err in
    *": No such file or directory" | *": Not a directory" | *": Too many levels of symbolic links") ;;
    *) echo "$f is not reachable by $(id -un)" >&2; exit 1 ;;
  esac
done
# Only folders Steam lists as libraries must be readable: an unrelated one
# (ext4's root-only lost+found) is none of the scan's business.
# Steam keeps the list in config/ and copies it to steamapps/; read both, in
# the current format ("path" "<dir>") and the pre-2021 one ("1" "<dir>").
# Only absolute paths: Steam on Linux can't use anything else (e.g. a copied
# Windows "D:\\Games"), so they are not libraries to check.
for lf in "$home/.local/share/Steam/config/libraryfolders.vdf" "$home/.local/share/Steam/steamapps/libraryfolders.vdf"; do
  reachable "$lf" # an unreadable config/ must not hide its list
  if [ ! -f "$lf" ]; then
    [ -L "$lf" ] && { echo "$lf is a symlink to no readable file" >&2; exit 1; }
    continue
  fi
  n=$(wc -c < "$lf") || exit 1
  [ "$n" -gt "$max_store" ] && { echo "$lf is $n bytes, over $max_store" >&2; exit 1; }
  libs=$(sed -n -e 's/^[[:space:]]*"path"[[:space:]]*"\(\/.*\)"[[:space:]]*$/\1/p' \
    -e 's/^[[:space:]]*"[0-9][0-9]*"[[:space:]]*"\(\/.*\)"[[:space:]]*$/\1/p' "$lf") || exit 1
  set -f; IFS='
'
  for lib in $libs; do reachable "$lib/steamapps/x"; done
  set +f; unset IFS
done
set -- "$@" "$home"/.local/share/Steam/steamapps/appmanifest_*.acf "$games"/steamapps/appmanifest_*.acf "$games"/*/steamapps/appmanifest_*.acf "$games"/eaapp/*/__Installer/installerdata.xml
for f do
  shift
  if [ ! -f "$f" ]; then
    [ -L "$f" ] && { echo "$f is a dangling symlink" >&2; exit 1; }
    # A FIFO or directory planted at a store path is not "no games".
    [ -e "$f" ] && { echo "$f is not a regular file" >&2; exit 1; }
    continue
  fi
  case $f in *.acf) max=$max_manifest ;; *) max=$max_store ;; esac
  if [ "$f" = "$nexus" ]; then
    # Nexus inlines each game's logo (coverDataUrl, up to ~4 MB of base64),
    # which a few dozen games take past the store cap. The scan never reads
    # it, so blank it in a copy and archive that; the copy keeps the path's
    # tail, which is how the operator finds the file. Only a value with no
    # quote or escape is blanked, so the JSON stays as valid as it was.
    tmpdir
    mkdir -p "$tmp/.config/xodus-nexus" || exit 1
    # LC_ALL=C and no capture group: GNU sed under the image's UTF-8 locale
    # took ~20s on 40 covers at the cap, and the scan has 25.
    # head: a state still over the cap fails below without first filling
    # the pod's /tmp. A sed that fails leaves a cut copy, which fails to parse.
    LC_ALL=C sed 's/"coverDataUrl":[[:space:]]*"[^"\\]*"/"coverDataUrl": ""/g' "$f" | head -c $((max + 1)) > "$tmp/.config/xodus-nexus/launcher-state.json" || exit 1
    archived=$tmp/.config/xodus-nexus/launcher-state.json
  else
    archived=$f
  fi
  n=$(wc -c < "$archived") || exit 1
  [ "$n" -gt "$max" ] && { echo "$f is $n bytes, over $max" >&2; exit 1; }
  set -- "$@" "$archived"
  case $f in "$games"/eaapp/*/__Installer/installerdata.xml)
    # The game folder's top-level .exe files (regular, or links to one), so a
    # game whose manifest arrived before its executable (a download) gets no
    # App. NUL-separated: a file name may hold a newline. The list is named
    # after the folder; find fails on an unreadable folder. No -L: a link
    # loop in a game folder is no reason to fail every store's scan.
    dir=${f%/__Installer/installerdata.xml}
    tmpdir
    mkdir -p "$tmp/direwolf-eaapp-exes" || exit 1
    exes=$tmp/direwolf-eaapp-exes/${dir##*/}
    find "$dir" -mindepth 1 -maxdepth 1 -xtype f -iname '*.exe' -printf '%f\0' > "$exes" || exit 1
    n=$(wc -c < "$exes") || exit 1
    [ "$n" -gt "$max_manifest" ] && { echo "$dir lists $n bytes of .exe names, over $max_manifest" >&2; exit 1; }
    set -- "$@" "$exes"
    ;;
  esac
done
[ $# -eq 0 ] && exit 0
# --hard-dereference: a file archived twice (two links, or one reached through
# a linked folder) would otherwise be a hard-link entry, which readTar refuses.
tar -ch --hard-dereference -f - -- "$@"
`, "sh", strconv.Itoa(catalogueMaxManifestBytes), strconv.Itoa(catalogueMaxStoreBytes), libraryHome, gamesPath,
		nexusState, heroicLegendaryInstalled, heroicGOGInstalled, heroicLegendaryLibrary, heroicGOGLibrary, battlenetProductDB}
}

// readTar returns the archive's files by name (tar drops the leading /).
// Only regular files within the store size cap are accepted.
func readTar(data string) (map[string][]byte, error) {
	files := map[string][]byte{}
	if data == "" {
		return files, nil
	}
	tr := tar.NewReader(strings.NewReader(data))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the Library's installs: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size > catalogueMaxStoreBytes {
			return nil, fmt.Errorf("%s is not a regular file within %d bytes", hdr.Name, catalogueMaxStoreBytes)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", hdr.Name, err)
		}
		files["/"+strings.TrimPrefix(hdr.Name, "/")] = body
	}
}

// parseInstalls turns the scanned files into the installed games. Any file
// that does not parse fails the whole scan.
func parseInstalls(files map[string][]byte) ([]catalogueGame, error) {
	var games []catalogueGame
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !strings.HasPrefix(path.Base(name), "appmanifest_") {
			continue
		}
		game, ok, err := parseAppManifest(files[name])
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", name, err)
		}
		if ok {
			games = append(games, game)
		}
	}

	heroic, err := parseHeroic(files)
	if err != nil {
		return nil, err
	}
	games = append(games, heroic...)
	nexus, err := parseNexus(files)
	if err != nil {
		return nil, err
	}
	games = append(games, nexus...)
	battlenet, err := parseBattlenet(files)
	if err != nil {
		return nil, err
	}
	games = append(games, battlenet...)
	eaapp, err := parseEAapp(files)
	if err != nil {
		return nil, err
	}
	games = append(games, eaapp...)
	if len(games) > catalogueMaxGames {
		return nil, fmt.Errorf("the Library reports %d games, more than the %d catalogued", len(games), catalogueMaxGames)
	}
	return games, nil
}

// parseAppManifest reads a Steam appmanifest_<id>.acf. ok is false for one
// that is not a fully installed game.
func parseAppManifest(data []byte) (game catalogueGame, ok bool, err error) {
	root, err := parseVDF(data)
	if err != nil {
		return game, false, err
	}
	state, _ := root["appstate"].(map[string]any)
	if state == nil {
		return game, false, errors.New("no AppState")
	}
	id, _ := state["appid"].(string)
	// Canonical only: "0570" would be a second App for game 570.
	if n, convErr := strconv.ParseUint(id, 10, 32); convErr != nil || n == 0 || strconv.FormatUint(n, 10) != id {
		return game, false, errors.New("appid is not a canonical non-zero number")
	}
	flags, _ := strconv.ParseUint(fmt.Sprint(state["stateflags"]), 10, 32)
	name, _ := state["name"].(string)
	if flags&steamFullyInstalled == 0 || name == "" {
		return game, false, nil
	}
	if steamTools.MatchString(name) {
		return game, false, nil
	}
	return catalogueGame{
		Store: v1alpha1types.CatalogueStoreSteam,
		ID:    id,
		Title: name,
		ArtURL: []string{
			"https://cdn.cloudflare.steamstatic.com/steam/apps/" + id + "/library_600x900.jpg",
			"https://cdn.cloudflare.steamstatic.com/steam/apps/" + id + "/header.jpg",
		},
	}, true, nil
}

// parseVDF parses Valve's KeyValues text format (what .acf files are) into
// nested maps, keys lowercased (Steam's own lookups are case-insensitive).
func parseVDF(data []byte) (map[string]any, error) {
	p := vdfParser{data: data}
	root, err := p.object(0)
	if err != nil {
		return nil, fmt.Errorf("vdf: %w at byte %d", err, p.pos)
	}
	return root, nil
}

type vdfParser struct {
	data []byte
	pos  int
}

// object parses keys and values up to the closing brace (depth > 0) or the
// end of input (depth 0).
func (p *vdfParser) object(depth int) (map[string]any, error) {
	if depth > vdfMaxDepth {
		return nil, errors.New("nested too deep")
	}
	nested := depth > 0
	obj := map[string]any{}
	for {
		tok, quoted, err := p.token()
		if err != nil {
			return nil, err
		}
		switch {
		case tok == "" && !quoted:
			if nested {
				return nil, errors.New("unexpected end of file")
			}
			return obj, nil
		case tok == "}" && !quoted:
			if !nested {
				return nil, errors.New("unexpected }")
			}
			return obj, nil
		case tok == "{" && !quoted:
			return nil, errors.New("unexpected {")
		}
		key := strings.ToLower(tok)
		val, valQuoted, err := p.token()
		if err != nil {
			return nil, err
		}
		switch {
		case val == "{" && !valQuoted:
			child, err := p.object(depth + 1)
			if err != nil {
				return nil, err
			}
			obj[key] = child
		case (val == "" || val == "}") && !valQuoted:
			// Never quote the file: errors are logged, and the file may be
			// a symlink to something the operator's log must not show.
			return nil, errors.New("key without a value")
		default:
			obj[key] = val
		}
	}
}

// token returns the next token: a quoted or bare string, "{" or "}" (quoted
// false), or "" at the end of input.
func (p *vdfParser) token() (tok string, quoted bool, err error) {
	for p.pos < len(p.data) {
		switch ch := p.data[p.pos]; {
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			p.pos++
		case ch == '/' && p.pos+1 < len(p.data) && p.data[p.pos+1] == '/':
			for p.pos < len(p.data) && p.data[p.pos] != '\n' {
				p.pos++
			}
		case ch == '{' || ch == '}':
			p.pos++
			return string(ch), false, nil
		case ch == '"':
			p.pos++
			var sb strings.Builder
			for p.pos < len(p.data) {
				c := p.data[p.pos]
				p.pos++
				switch {
				case c == '"':
					return sb.String(), true, nil
				case c == '\\' && p.pos < len(p.data):
					next := p.data[p.pos]
					p.pos++
					switch next {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					default:
						sb.WriteByte(next)
					}
				default:
					sb.WriteByte(c)
				}
			}
			return "", false, errors.New("unterminated string")
		default:
			start := p.pos
			for p.pos < len(p.data) && !strings.ContainsRune(" \t\r\n{}\"", rune(p.data[p.pos])) {
				p.pos++
			}
			return string(p.data[start:p.pos]), true, nil
		}
	}
	return "", false, nil
}

// heroicLibraryGame is the part of Heroic's cached GameInfo the catalogue
// uses: the title (GOG's installed store has none) and the portrait cover.
type heroicLibraryGame struct {
	AppName   string `json:"app_name"`
	Title     string `json:"title"`
	ArtSquare string `json:"art_square"`
	ArtCover  string `json:"art_cover"`
}

// parseHeroic reads Heroic's Epic (legendary) and GOG installed-games stores,
// titled and illustrated from its library caches. A missing store means no
// games from it; one that does not parse fails the scan.
func parseHeroic(files map[string][]byte) ([]catalogueGame, error) {
	var epicInstalled map[string]struct {
		AppName string `json:"app_name"`
		Title   string `json:"title"`
		IsDLC   bool   `json:"is_dlc"`
	}
	var gogInstalled struct {
		Installed []struct {
			AppName string `json:"appName"`
			IsDLC   bool   `json:"is_dlc"`
		} `json:"installed"`
	}
	var epicLibrary struct {
		Library []heroicLibraryGame `json:"library"`
	}
	var gogLibrary struct {
		Games []heroicLibraryGame `json:"games"`
	}
	for name, into := range map[string]any{
		heroicLegendaryInstalled: &epicInstalled,
		heroicGOGInstalled:       &gogInstalled,
		heroicLegendaryLibrary:   &epicLibrary,
		heroicGOGLibrary:         &gogLibrary,
	} {
		data, ok := heroicFile(files, name)
		if !ok {
			continue // not there: no games from that store
		}
		// Present but empty is not "no games": electron-store writes
		// atomically, so it is a torn or truncated file.
		if err := json.Unmarshal(data, into); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", name, err)
		}
	}

	byName := func(lib []heroicLibraryGame) map[string]heroicLibraryGame {
		m := make(map[string]heroicLibraryGame, len(lib))
		for _, g := range lib {
			m[g.AppName] = g
		}
		return m
	}
	// Logged as a count and a few names, not a line each: the files are the
	// desktop user's, and 8 MiB of bad appNames logged ~41 MB every scan.
	unusable := map[string][]string{}
	game := func(store, appName, title string, lib map[string]heroicLibraryGame) (catalogueGame, bool) {
		if !heroicAppName.MatchString(appName) {
			unusable[store] = append(unusable[store], appName)
			return catalogueGame{}, false
		}
		info := lib[appName]
		g := catalogueGame{Store: store, ID: appName, Title: firstNonEmpty(title, info.Title, appName)}
		for _, u := range []string{info.ArtSquare, info.ArtCover} {
			if u != "" {
				g.ArtURL = append(g.ArtURL, u)
			}
		}
		return g, true
	}

	var games []catalogueGame
	epicLib := byName(epicLibrary.Library)
	for key, g := range epicInstalled {
		if g.IsDLC {
			continue
		}
		if c, ok := game(v1alpha1types.CatalogueStoreEpic, firstNonEmpty(g.AppName, key), g.Title, epicLib); ok {
			games = append(games, c)
		}
	}
	gogLib := byName(gogLibrary.Games)
	for _, g := range gogInstalled.Installed {
		if g.IsDLC {
			continue
		}
		if c, ok := game(v1alpha1types.CatalogueStoreGOG, g.AppName, "", gogLib); ok {
			games = append(games, c)
		}
	}
	for store, names := range unusable {
		logUnusableIDs(store+" game appName", names)
	}
	sort.Slice(games, func(i, j int) bool { return games[i].Store+games[i].ID < games[j].Store+games[j].ID })
	return games, nil
}

// logUnusableIDs logs one line for IDs a scan skipped: their count and the
// first few, each cut to 64 characters, as the store files are user-written.
func logUnusableIDs(what string, ids []string) {
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	shown := make([]string, 0, 5)
	for _, id := range ids[:min(len(ids), 5)] {
		shown = append(shown, fmt.Sprintf("%.64q", id))
	}
	klog.Warningf("Catalogue: skipping %d games with an unusable %s (%s)", len(ids), what, strings.Join(shown, ", "))
}

// parseNexus reads the games Xodus Nexus has installed from its launcher
// state. No state file means no Nexus games; one without a games list fails
// the scan (Nexus always writes the list, even empty). Only fully installed
// games ("ready") get an App: "incomplete" is a download in progress.
func parseNexus(files map[string][]byte) ([]catalogueGame, error) {
	data, ok := heroicFile(files, nexusState)
	if !ok {
		return nil, nil
	}
	var state struct {
		Games *[]struct {
			ID           string `json:"id"`
			Title        string `json:"title"`
			InstallState string `json:"installState"`
			CoverURL     string `json:"coverUrl"`
			HeroURL      string `json:"heroUrl"`
			StoreID      string `json:"storeId"`
		} `json:"games"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", nexusState, err)
	}
	if state.Games == nil {
		return nil, fmt.Errorf("parsing %s: no games list", nexusState)
	}
	var games []catalogueGame
	var unusable []string
	defer func() { logUnusableIDs("Nexus game ID", unusable) }()
	for _, g := range *state.Games {
		if g.InstallState != "ready" {
			continue
		}
		if !nexusGameID.MatchString(g.ID) {
			unusable = append(unusable, g.ID)
			continue
		}
		c := catalogueGame{Store: v1alpha1types.CatalogueStoreNexus, ID: g.ID, Title: firstNonEmpty(g.Title, g.ID)}
		if storeProductID.MatchString(g.StoreID) {
			c.StoreID = g.StoreID
		}
		for _, u := range []string{g.CoverURL, g.HeroURL} {
			// The Store's image URLs are often scheme-relative.
			if strings.HasPrefix(u, "//") {
				u = "https:" + u
			}
			if u != "" {
				c.ArtURL = append(c.ArtURL, u)
			}
		}
		games = append(games, c)
	}
	sort.Slice(games, func(i, j int) bool { return games[i].ID < games[j].ID })
	return games, nil
}

// parseBattlenet reads the Blizzard games installed with Battle.net from its
// Agent's product.db: no file means no games; an empty or malformed one fails
// the scan. Only products whose install has completed, and whose uid is in
// battlenetProducts, get an App.
//
// The layout (Blizzard's ProductDb.proto, as Lutris reads it): Database has
// product_install = 1 (repeated); ProductInstall has uid = 1 and
// cached_product_state = 4; CachedProductState has base_product_state = 1;
// BaseProductState has installed = 1 (bool).
func parseBattlenet(files map[string][]byte) ([]catalogueGame, error) {
	data, ok := heroicFile(files, battlenetProductDB)
	if !ok {
		return nil, nil
	}
	// An installed client always lists itself (agent, battle.net), so an
	// empty file is a torn or truncated one, not "no games".
	if len(data) == 0 {
		return nil, fmt.Errorf("parsing %s: empty", battlenetProductDB)
	}
	installed := map[string]bool{}
	err := protoWalk(data, func(num, wire, _ uint64, field []byte) error {
		if num != 1 {
			return nil
		}
		if wire != protoBytes {
			return errors.New("product_install is not a message")
		}
		uid, done, err := parseBattlenetInstall(field)
		if err != nil {
			return err
		}
		installed[uid] = installed[uid] || done
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", battlenetProductDB, err)
	}
	var games []catalogueGame
	// Logged as a few names and a count: the file is the desktop user's, and
	// one line per entry let 8 MiB of uids log ~120 MB every scan.
	var skipped []string
	unusable := 0
	for uid, done := range installed {
		product, known := battlenetProducts[uid]
		switch {
		case !done || uid == "agent" || uid == "battle.net":
		case !known && battlenetUID.MatchString(uid):
			skipped = append(skipped, uid)
		case !known:
			unusable++
		default:
			games = append(games, catalogueGame{Store: v1alpha1types.CatalogueStoreBattlenet, ID: uid, Title: product.title, ArtURL: product.art, Logo: product.logo})
		}
	}
	if len(skipped) > 0 || unusable > 0 {
		sort.Strings(skipped)
		klog.Infof("Catalogue: skipping %d installed Battle.net products launch-battlenet does not play (%q) and %d with an unusable uid",
			len(skipped), skipped[:min(len(skipped), 5)], unusable)
	}
	sort.Slice(games, func(i, j int) bool { return games[i].ID < games[j].ID })
	return games, nil
}

// parseEAapp reads the EA app games on the games volume from each game
// folder's installerdata.xml (eaappInstallerData) and its .exe list
// (eaappExes). A folder whose manifest lists a product's offer id as a
// contentID, and that holds the product's executable, gets that product's
// App; any other is skipped. A manifest that is not XML fails the scan.
func parseEAapp(files map[string][]byte) ([]catalogueGame, error) {
	exes := map[string][]byte{}
	for name, data := range files {
		if i := strings.LastIndex(name, eaappExes); i >= 0 && !strings.Contains(name[i+len(eaappExes):], "/") {
			exes[name[i+len(eaappExes):]] = data
		}
	}
	found := map[string]bool{}
	var unknown, incomplete int
	for name, data := range files {
		folder, ok := strings.CutSuffix(name, eaappInstallerData)
		if !ok || path.Base(path.Dir(folder)) != "eaapp" {
			continue
		}
		folder = path.Base(folder)
		ids, err := parseInstallerData(data)
		if err != nil {
			return nil, fmt.Errorf("parsing the EA app installerdata.xml of a game folder: %w", err)
		}
		list, listed := exes[folder]
		if !listed {
			return nil, errors.New("an EA app game folder has no .exe list")
		}
		matched := false
		for id, p := range eaappProducts {
			if !slices.Contains(ids, p.offer) {
				continue
			}
			matched = true
			if slices.ContainsFunc(strings.Split(string(list), "\x00"), func(e string) bool { return strings.EqualFold(e, p.exe) }) {
				found[id] = true
			} else {
				incomplete++
			}
		}
		if !matched {
			unknown++
		}
	}
	if unknown > 0 || incomplete > 0 {
		klog.Infof("Catalogue: skipping %d EA app game folders launch-eaapp does not play and %d without their game's executable", unknown, incomplete)
	}
	var games []catalogueGame
	for _, id := range slices.Sorted(maps.Keys(found)) {
		p := eaappProducts[id]
		games = append(games, catalogueGame{Store: v1alpha1types.CatalogueStoreEAapp, ID: id, Title: p.title, ArtURL: p.art})
	}
	return games, nil
}

// eaappMaxContentID bounds a contentID the parser keeps: offer ids are a few
// digits, and appending a hostile file's many small text tokens without a
// bound is quadratic (an 8 MiB file ran for an hour, QA).
const eaappMaxContentID = 64

// parseInstallerData returns the contentID values of an EA installerdata.xml
// (DiPManifest: contentIDs/contentID, wherever they sit). It walks tokens
// without recursing, so nesting cannot overflow the stack. Its errors give a
// line number only: Go's XML errors quote names and text from the file.
func parseInstallerData(data []byte) ([]string, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Entity = xml.HTMLEntity
	d.CharsetReader = func(charset string, r io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf-8", "utf8", "us-ascii":
			return r, nil
		}
		return nil, errors.New("not UTF-8")
	}
	var ids []string
	var id []byte
	in, root, over := false, false, false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if line, _ := d.InputPos(); line > 0 {
				return nil, fmt.Errorf("not well-formed UTF-8 XML (line %d)", line)
			}
			return nil, errors.New("not well-formed UTF-8 XML")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			root = true
			in = strings.EqualFold(t.Name.Local, "contentID")
			id, over = id[:0], false
		case xml.CharData:
			// A value over the bound is dropped whole, never cut to fit.
			if in && !over {
				if over = len(id)+len(t) > eaappMaxContentID; !over {
					id = append(id, t...)
				}
			}
		case xml.EndElement:
			if in && !over {
				ids = append(ids, strings.TrimSpace(string(id)))
			}
			in = false
		}
	}
	if !root {
		return nil, errors.New("no root element")
	}
	return ids, nil
}

// parseBattlenetInstall reads a ProductInstall's uid and whether its
// install has completed (cached_product_state.base_product_state.installed).
// A known field in another wire type than the schema's is a file this parser
// doesn't understand, so it fails the scan.
func parseBattlenetInstall(msg []byte) (uid string, installed bool, err error) {
	// field returns fn for a message's field num, of the given wire type.
	field := func(num, want uint64, fn func(v uint64, field []byte) error) func(n, wire, v uint64, f []byte) error {
		return func(n, wire, v uint64, f []byte) error {
			if n != num {
				return nil
			}
			if wire != want {
				return fmt.Errorf("field %d has wire type %d, want %d", num, wire, want)
			}
			return fn(v, f)
		}
	}
	installedFlag := field(1, protoVarint, func(v uint64, _ []byte) error { installed = v != 0; return nil })
	baseState := field(1, protoBytes, func(_ uint64, f []byte) error { return protoWalk(f, installedFlag) })
	cachedState := field(4, protoBytes, func(_ uint64, f []byte) error { return protoWalk(f, baseState) })
	uidField := field(1, protoBytes, func(_ uint64, f []byte) error { uid = string(f); return nil })
	err = protoWalk(msg, func(n, wire, v uint64, f []byte) error {
		if uidErr := uidField(n, wire, v, f); uidErr != nil {
			return uidErr
		}
		return cachedState(n, wire, v, f)
	})
	if err == nil && uid == "" {
		err = errors.New("a product_install has no uid")
	}
	return uid, installed, err
}

// Protobuf wire types protoWalk passes on.
const (
	protoVarint = 0
	protoBytes  = 2
)

// protoWalk calls fn with each field of a protobuf message: its number, wire
// type and value (a varint's in v, a length-delimited field's bytes in
// field). It reads only within msg and never recurses on its own, so a
// hostile file can neither overrun it nor nest it to death. Groups (wire
// types 3 and 4, long deprecated) are an error.
func protoWalk(msg []byte, fn func(num, wire, v uint64, field []byte) error) error {
	for len(msg) > 0 {
		key, n := binary.Uvarint(msg)
		if n <= 0 {
			return errors.New("bad field key")
		}
		msg = msg[n:]
		num, wire := key>>3, key&7
		if num == 0 || num > 1<<29-1 {
			return errors.New("field number out of range")
		}
		var v uint64
		var field []byte
		switch wire {
		case protoVarint:
			if v, n = binary.Uvarint(msg); n <= 0 {
				return errors.New("bad varint")
			}
			msg = msg[n:]
		case 1, 5: // fixed64, fixed32
			size := 8
			if wire == 5 {
				size = 4
			}
			if len(msg) < size {
				return errors.New("truncated fixed-width field")
			}
			msg = msg[size:]
		case protoBytes:
			size, n := binary.Uvarint(msg)
			if n <= 0 {
				return errors.New("bad length")
			}
			msg = msg[n:]
			if size > uint64(len(msg)) {
				return errors.New("truncated length-delimited field")
			}
			end := int(size) //nolint:gosec // at most len(msg), checked above
			field, msg = msg[:end:end], msg[end:]
		default:
			return fmt.Errorf("unsupported wire type %d", wire)
		}
		if err := fn(num, wire, v, field); err != nil {
			return err
		}
	}
	return nil
}

// heroicFile finds a Heroic store among the scanned files by its path below
// the home directory (tar keeps the path relative to /).
func heroicFile(files map[string][]byte, store string) ([]byte, bool) {
	rel := strings.TrimPrefix(store, libraryHome)
	for name, data := range files {
		if strings.HasSuffix(name, rel) {
			return data, true
		}
	}
	return nil, false
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// catalogueAppName is the App's name for a game: <store>-<id>, with a hash
// of the real ID appended when the ID had to be changed to be a valid name
// (Heroic appNames are case-sensitive and may hold '.' or '_').
func catalogueAppName(store, id string) string {
	return catalogueOwnedAppName("", store, id)
}

// catalogueOwnedAppName is catalogueAppName for a game in owner's own
// library: <owner>-<store>-<id>, so two Users' copies of a game never share
// a name. The User CRD caps an owner at 40 characters, leaving room for the
// store and the hash.
func catalogueOwnedAppName(owner, store, id string) string {
	prefix := store
	if owner != "" {
		prefix = owner + "-" + store
	}
	var sb strings.Builder
	for _, r := range strings.ToLower(id) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	safe := strings.Trim(sb.String(), "-")
	if safe == id && len(prefix)+1+len(safe) <= 63 {
		return prefix + "-" + safe
	}
	h := fnv.New32a()
	h.Write([]byte(id))
	safe = strings.TrimRight(safe[:min(len(safe), max(0, 63-len(prefix)-10))], "-")
	return fmt.Sprintf("%s-%s-%08x", prefix, safe, h.Sum32())
}

// catalogueMoonlightID is the game's Moonlight app ID: stable, and in
// 2^30..2^31-1, clear of the small IDs hand-written Apps use.
func catalogueMoonlightID(store, id string) int {
	h := fnv.New32a()
	h.Write([]byte(store + ":" + id))
	return int(h.Sum32()&(1<<30-1) | 1<<30)
}

// launchCommand is the shell command line that starts the game. IDs are
// checked (numeric, heroicAppName, nexusGameID, battlenetProducts, eaappProducts) before they get here.
func launchCommand(game *catalogueGame) string {
	switch game.Store {
	case v1alpha1types.CatalogueStoreRomM:
		return game.Launch
	case v1alpha1types.CatalogueStoreSteam:
		return "steam -applaunch " + game.ID
	case v1alpha1types.CatalogueStoreNexus:
		// Starts the game without the launcher window; Nexus quits when the
		// game exits, which ends the session.
		return "xodus-nexus --launch-game " + game.ID
	case v1alpha1types.CatalogueStoreBattlenet:
		// For the record: the battlenet image's startup reads the uid from
		// BATTLENET_PRODUCT (set by syncApp), so it never joins a shell line.
		return "/opt/direwolf/launch-battlenet " + game.ID
	case v1alpha1types.CatalogueStoreEAapp:
		// As Battle.net's: launch-eaapp reads EAAPP_PRODUCT (set by syncApp).
		return "/opt/direwolf/launch-eaapp " + game.ID
	}
	runner := "legendary"
	if game.Store == v1alpha1types.CatalogueStoreGOG {
		runner = "gog"
	}
	return "heroic 'heroic://launch?appName=" + url.QueryEscape(game.ID) + "&runner=" + runner + "'"
}

func truncateTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.TrimSpace(s)
	for utf8.RuneCountInString(s) > catalogueMaxTitle {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

// Sync makes the catalogue Apps match games: creates the missing, updates
// the changed and deletes those whose game is gone, for each launcher whose
// base App is set and readable. Box art is fetched for at most artBudget.
func (c *Catalogue) Sync(ctx context.Context, games []catalogueGame, artBudget time.Duration) error {
	return c.syncLibrary(ctx, "", games, artBudget)
}

// syncLibrary is Sync for the games of owner's library ("" the shared one):
// only that library's Apps are created, updated or deleted.
func (c *Catalogue) syncLibrary(ctx context.Context, owner string, games []catalogueGame, artBudget time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	bases, errs := c.bases(ctx)
	if len(bases) == 0 {
		return errors.Join(errs...)
	}
	existing, err := c.catalogueApps(ctx, owner, bases)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	artCtx, cancel := context.WithTimeout(ctx, artBudget)
	defer cancel()
	wanted := map[string]bool{}
	ids := map[int]string{}
	for i := range games {
		game := games[i]
		game.Owner = owner
		base := bases[game.Store]
		if base == nil {
			continue
		}
		name := catalogueOwnedAppName(owner, game.Store, game.ID)
		if wanted[name] {
			continue // the same game in two Steam library folders
		}
		wanted[name] = true
		// Moonlight launches by ID; two games on one ID would launch one.
		id := catalogueMoonlightID(game.Store, game.ID)
		if other, dup := ids[id]; dup {
			errs = append(errs, fmt.Errorf("%s and %s hash to Moonlight ID %d; not cataloguing %s", other, name, id, name))
			continue
		}
		ids[id] = name
		if err := c.syncApp(ctx, artCtx, base, &game, name, existing[name]); err != nil {
			errs = append(errs, err)
		}
	}
	for name, app := range existing {
		if wanted[name] {
			continue
		}
		klog.Infof("Catalogue: %s (%s) is no longer installed, deleting its App", app.Spec.Title, name)
		err := c.Apps.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &app.UID}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			errs = append(errs, fmt.Errorf("deleting App %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// baseApps is every launcher's base App name (empty: not configured) and the
// stores copied from it. Both bases and BaseAppChanges read it, so a launcher
// added here is both synced and watched.
func (o CatalogueOptions) baseApps() []struct {
	name   string
	stores []string
} {
	return []struct {
		name   string
		stores []string
	}{
		{o.SteamBaseApp, []string{v1alpha1types.CatalogueStoreSteam}},
		{o.HeroicBaseApp, []string{v1alpha1types.CatalogueStoreEpic, v1alpha1types.CatalogueStoreGOG}},
		{o.RomMBaseApp, []string{v1alpha1types.CatalogueStoreRomM}},
		{o.NexusBaseApp, []string{v1alpha1types.CatalogueStoreNexus}},
		{o.BattlenetBaseApp, []string{v1alpha1types.CatalogueStoreBattlenet}},
		{o.EAappBaseApp, []string{v1alpha1types.CatalogueStoreEAapp}},
	}
}

// bases reads each configured launcher's base App, by store. A launcher whose
// base App is missing or unusable is left out, with an error.
func (c *Catalogue) bases(ctx context.Context) (map[string]*v1alpha1types.App, []error) {
	bases := map[string]*v1alpha1types.App{}
	var errs []error
	for _, b := range c.baseApps() {
		if b.name == "" {
			continue
		}
		base, err := c.Apps.Get(ctx, b.name, metav1.GetOptions{})
		if err == nil && (base.Spec.Template == nil || len(base.Spec.Template.Spec.Containers) == 0) {
			err = errors.New("it has no pod template containers to launch the game in")
		}
		if err != nil {
			// Its launcher's Apps are left as they are, not deleted.
			errs = append(errs, fmt.Errorf("base App %s: %w", b.name, err))
			continue
		}
		for _, s := range b.stores {
			bases[s] = base
		}
	}
	return bases, errs
}

// catalogueSelector selects the catalogue Apps of the stores in bases, of
// every library.
func catalogueSelector(bases map[string]*v1alpha1types.App) (string, error) {
	stores := make([]string, 0, len(bases))
	for s := range bases {
		stores = append(stores, s)
	}
	req, err := labels.NewRequirement(v1alpha1types.CatalogueLabel, selection.In, stores)
	if err != nil {
		return "", fmt.Errorf("building catalogue selector: %w", err)
	}
	return labels.NewSelector().Add(*req).String(), nil
}

// catalogueApps lists, by name, the catalogue Apps of the stores in bases
// made from owner's library ("" the shared one). Another library's are never
// touched: its games are not in this scan.
func (c *Catalogue) catalogueApps(ctx context.Context, owner string, bases map[string]*v1alpha1types.App) (map[string]*v1alpha1types.App, error) {
	selector, err := catalogueSelector(bases)
	if err != nil {
		return nil, err
	}
	op, values := selection.DoesNotExist, []string(nil)
	if owner != "" {
		op, values = selection.Equals, []string{owner}
	}
	ownerReq, err := labels.NewRequirement(v1alpha1types.LibraryOwnerLabel, op, values)
	if err != nil {
		return nil, fmt.Errorf("building catalogue selector: %w", err)
	}
	selector += "," + ownerReq.String()
	// From the API server, not a cache: a stale list would recreate or keep
	// Apps the last scan already handled.
	list, err := c.Apps.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("listing catalogue Apps: %w", err)
	}
	existing := make(map[string]*v1alpha1types.App, len(list.Items))
	for i := range list.Items {
		existing[list.Items[i].Name] = &list.Items[i]
	}
	return existing, nil
}

// Refresh re-copies each base App onto the catalogue Apps made from it,
// without a scan, so a base App change reaches the games before the Library
// next runs (XERK-1963). Each App's game is read back from the App itself
// (store label, ID annotation, title, launch command); it creates nothing
// and fetches no art. It deletes only the Apps of a User's own library whose
// User is gone or no longer has spec.library (XERK-2502): no scan of that
// library will ever run again to remove them.
func (c *Catalogue) Refresh(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	bases, errs := c.bases(ctx)
	if len(bases) == 0 {
		return errors.Join(errs...)
	}
	selector, err := catalogueSelector(bases)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	// In pages, unlike a scan: every App carries its cover, so one LIST of
	// them all held every cover twice over (JSON and decoded) on top of the
	// App informer's copy, every catalogueRefreshInterval.
	opts := metav1.ListOptions{LabelSelector: selector, Limit: catalogueRefreshPageSize}
	ownerGone := map[string]bool{}
	for {
		list, err := c.Apps.List(ctx, opts)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("listing catalogue Apps: %w", err))...)
		}
		for i := range list.Items {
			app := &list.Items[i]
			if owner := v1alpha1types.LibraryOwnerOf(app.Labels); owner != "" && c.Users != nil {
				gone, known := ownerGone[owner]
				if !known {
					gone, err = c.libraryGone(ctx, owner)
					if err != nil {
						// Fail closed: keep the App, and re-copy the base onto it.
						errs = append(errs, err)
					} else {
						ownerGone[owner] = gone
					}
				}
				if gone {
					klog.Infof("Catalogue: %s (%s) is from %s's own library, which is gone; deleting its App", app.Spec.Title, app.Name, owner)
					err := c.Apps.Delete(ctx, app.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &app.UID}})
					if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
						errs = append(errs, fmt.Errorf("deleting App %s: %w", app.Name, err))
					}
					continue
				}
			}
			game, err := catalogueGameOf(app)
			if err != nil {
				errs = append(errs, fmt.Errorf("catalogue App %s: %w", app.Name, err))
				continue
			}
			// No ArtURL: art() fetches nothing and the App keeps its cover.
			if err := c.syncApp(ctx, ctx, bases[game.Store], &game, app.Name, app); err != nil {
				errs = append(errs, err)
			}
		}
		if list.Continue == "" {
			return errors.Join(errs...)
		}
		opts.Continue = list.Continue
	}
}

// libraryGone reports whether owner's own library is gone: no User owner, or
// one without spec.library. Read live, not from a cache: a lagging User watch
// would delete the Apps of a User just created or given a library.
func (c *Catalogue) libraryGone(ctx context.Context, owner string) (bool, error) {
	user, err := c.Users.Get(ctx, owner, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up library owner %s: %w", owner, err)
	}
	return user.LibraryOwner() != owner, nil
}

// catalogueGameOf is the game a catalogue App was made for, as a scan would
// have found it. The ID annotation goes into a shell line, so it is checked
// as a scan checks an ID, and must still give the App's name.
func catalogueGameOf(app *v1alpha1types.App) (catalogueGame, error) {
	game := catalogueGame{
		Store: app.Labels[v1alpha1types.CatalogueLabel],
		ID:    app.Annotations[catalogueIDAnnotation],
		Title: app.Spec.Title,
		Owner: v1alpha1types.LibraryOwnerOf(app.Labels),
	}
	switch game.Store {
	case v1alpha1types.CatalogueStoreSteam, v1alpha1types.CatalogueStoreRomM:
		if n, err := strconv.ParseUint(game.ID, 10, 32); err != nil || n == 0 || strconv.FormatUint(n, 10) != game.ID {
			return game, errors.New("its catalogue ID is not a canonical non-zero number")
		}
	case v1alpha1types.CatalogueStoreNexus:
		if !nexusGameID.MatchString(game.ID) {
			return game, errors.New("its catalogue ID is not a valid Nexus game ID")
		}
	case v1alpha1types.CatalogueStoreBattlenet:
		if _, ok := battlenetProducts[game.ID]; !ok {
			return game, errors.New("its catalogue ID is not a catalogued Battle.net product")
		}
	case v1alpha1types.CatalogueStoreEAapp:
		if _, ok := eaappProducts[game.ID]; !ok {
			return game, errors.New("its catalogue ID is not a catalogued EA app product")
		}
	default:
		if !heroicAppName.MatchString(game.ID) {
			return game, errors.New("its catalogue ID is not a valid Heroic appName")
		}
	}
	if catalogueOwnedAppName(game.Owner, game.Store, game.ID) != app.Name {
		return game, errors.New("its catalogue ID does not match its name")
	}
	if game.Store == v1alpha1types.CatalogueStoreRomM {
		// A ROM's launch line (core and ROM path) comes from RomM, not its ID.
		if app.Spec.Template != nil {
			for _, ctr := range app.Spec.Template.Spec.Containers {
				for _, e := range ctr.Env {
					if e.Name == LaunchCommandEnv && e.Value != "" {
						game.Launch = e.Value
					}
				}
			}
		}
		if game.Launch == "" {
			return game, errors.New("it has no launch command")
		}
	}
	return game, nil
}

// RunRefresh calls Refresh now, on every signal from changed, and every
// catalogueRefreshInterval, until ctx is done. A failed refresh is logged.
func (c *Catalogue) RunRefresh(ctx context.Context, changed <-chan struct{}) {
	for {
		if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("Catalogue refresh: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-time.After(catalogueRefreshInterval):
		}
	}
}

// BaseAppChanges signals (coalesced, never blocking the informer) when one of
// the Catalogue's base Apps is added or its spec changes.
func (c *Catalogue) BaseAppChanges(informer cache.SharedIndexInformer) (<-chan struct{}, error) {
	var names []string
	for _, b := range c.baseApps() {
		if b.name != "" {
			names = append(names, b.name)
		}
	}
	return baseAppChanges(informer, names...)
}

func baseAppChanges(informer cache.SharedIndexInformer, names ...string) (<-chan struct{}, error) {
	changed := make(chan struct{}, 1)
	signal := func(obj any) {
		if app, ok := obj.(*v1alpha1types.App); ok && slices.Contains(names, app.Name) {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: signal,
		UpdateFunc: func(oldObj, newObj any) {
			// Not on a resync: only a spec change needs re-copying.
			o, ok1 := oldObj.(*v1alpha1types.App)
			n, ok2 := newObj.(*v1alpha1types.App)
			if ok1 && ok2 && !reflect.DeepEqual(o.Spec, n.Spec) {
				signal(n)
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("watching base Apps: %w", err)
	}
	return changed, nil
}

// syncApp creates or updates one game's App from its launcher's base App.
// The per-game settings (hidden, gpu) are the user's once the App exists;
// everything else follows the base App and the scan. Box art is the
// scanner's: the fetched cover, or the base App's until one is fetched.
func (c *Catalogue) syncApp(ctx, artCtx context.Context, base *v1alpha1types.App, game *catalogueGame, name string, existing *v1alpha1types.App) error {
	if existing == nil {
		// A hand-made App may hold the name; never overwrite it (and don't
		// fetch art for an App that can't be created).
		_, err := c.Apps.Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			return fmt.Errorf("an App named %s exists but is not a catalogue App; not cataloguing %s over it", name, game.Title)
		case !apierrors.IsNotFound(err):
			return fmt.Errorf("getting App %s: %w", name, err)
		}
	}

	spec := base.Spec.DeepCopy()
	spec.Title = firstNonEmpty(truncateTitle(game.Title), truncateTitle(game.ID))
	spec.ID = catalogueMoonlightID(game.Store, game.ID)
	spec.Hidden = false
	for i := range spec.Template.Spec.Containers {
		ctr := &spec.Template.Spec.Containers[i]
		ctr.Env = setEnv(ctr.Env, LaunchCommandEnv, launchCommand(game))
		if game.Store == v1alpha1types.CatalogueStoreBattlenet {
			ctr.Env = setEnv(ctr.Env, battlenetProductEnv, game.ID)
		}
		if game.Store == v1alpha1types.CatalogueStoreEAapp {
			ctr.Env = setEnv(ctr.Env, eaappProductEnv, game.ID)
		}
	}

	app := &v1alpha1types.App{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if existing != nil {
		app = existing.DeepCopy()
		spec.Hidden = existing.Spec.Hidden
		spec.GPU = existing.Spec.GPU
	}
	if app.Labels == nil {
		app.Labels = map[string]string{}
	}
	if app.Annotations == nil {
		app.Annotations = map[string]string{}
	}
	app.Labels[v1alpha1types.CatalogueLabel] = game.Store
	if game.Owner != "" {
		app.Labels[v1alpha1types.LibraryOwnerLabel] = game.Owner
	} else {
		delete(app.Labels, v1alpha1types.LibraryOwnerLabel)
	}
	app.Annotations[catalogueIDAnnotation] = game.ID
	// Keep fetched art; the base App's stands in until there is some (the
	// CRD rejects an empty appAssetWebP).
	if existing != nil && app.Annotations[catalogueArtAnnotation] != "" && len(existing.Spec.AppAssetWebP) > 0 {
		spec.AppAssetWebP = existing.Spec.AppAssetWebP
	}
	if art, from := c.art(artCtx, game, app.Annotations[catalogueArtAnnotation]); art != nil {
		spec.AppAssetWebP = art
		app.Annotations[catalogueArtAnnotation] = from
	}

	if existing == nil {
		app.Spec = *spec
		klog.Infof("Catalogue: %s is installed, creating App %s", app.Spec.Title, name)
		if _, err := c.Apps.Create(ctx, app, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("creating App %s: %w", name, err)
		}
		return nil
	}
	if reflect.DeepEqual(existing.Spec, *spec) && reflect.DeepEqual(existing.ObjectMeta, app.ObjectMeta) {
		return nil
	}
	app.Spec = *spec
	// Optimistic (resourceVersion from the List): a concurrent user edit wins
	// and is merged on the next scan.
	if _, err := c.Apps.Update(ctx, app, metav1.UpdateOptions{}); err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		return fmt.Errorf("updating App %s: %w", name, err)
	}
	return nil
}

// art returns new box art for the game and the URL it came from, or nil to
// keep what the App has: art already fetched from the first URL that works,
// every URL failing (retried after catalogueArtRetry), or ctx (the scan's
// art budget) done.
func (c *Catalogue) art(ctx context.Context, game *catalogueGame, fetchedFrom string) (art []byte, from string) {
	candidates := game.ArtURL
	if game.StoreID != "" {
		candidates = append(c.storeArtURLs(ctx, game.StoreID), game.ArtURL...)
	}
	for _, u := range candidates {
		if artSource(u, game.Logo) == fetchedFrom {
			return nil, ""
		}
		if ctx.Err() != nil {
			return nil, ""
		}
		if failed, ok := c.artFailed[game.Logo]; game.Logo != "" && ok && c.now().Sub(failed) < catalogueArtRetry {
			return nil, "" // no cover without its logo; retried with the logo
		}
		if parsed, err := url.Parse(u); err != nil || checkArtURL(parsed) != nil {
			continue
		}
		if failed, ok := c.artFailed[u]; ok && c.now().Sub(failed) < catalogueArtRetry {
			continue
		}
		data, err := c.FetchArt(ctx, u)
		if err == nil && game.Logo != "" {
			data, err = c.withLogo(ctx, data, game.Logo)
			if errors.Is(err, errLogo) {
				// The logo's fault, not the art's: every candidate needs it.
				klog.V(2).Infof("Catalogue: no box art for %s: %v", game.Title, err)
				if ctx.Err() == nil {
					c.artFailed[game.Logo] = c.now()
				}
				return nil, ""
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, "" // out of budget, not the URL's fault
			}
			klog.V(2).Infof("Catalogue: no box art for %s from %s: %v", game.Title, u, err)
			c.artFailed[u] = c.now()
			continue
		}
		delete(c.artFailed, u)
		return data, artSource(u, game.Logo)
	}
	return nil, ""
}

// artSource is what catalogueArtAnnotation records for art fetched from u
// with logo drawn on: u alone without a logo, so a logo added or changed
// makes art() fetch the cover again.
func artSource(u, logo string) string {
	if logo == "" {
		return u
	}
	return u + " " + logo // a space never appears in a URL art() fetches
}

// withLogo returns art with the logo at logoURL drawn across its top, as a
// JPEG scaled to fit the box art moonlight-proxy serves. Both images are
// fixed URLs of battlenetProducts, fetched (and so size-checked) by FetchArt.
func (c *Catalogue) withLogo(ctx context.Context, art []byte, logoURL string) ([]byte, error) {
	logoData, err := c.FetchArt(ctx, logoURL)
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", errLogo, logoURL, err)
	}
	bg, err := decodeCover(art)
	if err != nil {
		return nil, err
	}
	logo, err := decodeCover(logoData)
	if err != nil {
		return nil, fmt.Errorf("%w %s: %w", errLogo, logoURL, err)
	}
	// ApproxBiLinear, as moonlight-proxy's fitWithin: the kernel scalers
	// allocate a float buffer of dst width x src height, hundreds of MB for a
	// 4096px source, against the operator's 256Mi limit.
	// Draw at the size served (moonlight-proxy fits covers in 600x800), so
	// the App stores no more than is shown.
	b := bg.Bounds()
	scale := min(1, float64(logoCoverWidth)/float64(b.Dx()), float64(logoCoverHeight)/float64(b.Dy()))
	cover := image.NewRGBA(image.Rect(0, 0, max(1, int(float64(b.Dx())*scale)), max(1, int(float64(b.Dy())*scale))))
	xdraw.ApproxBiLinear.Scale(cover, cover.Bounds(), bg, b, xdraw.Src, nil)
	// The logo spans 85% of the width, a small margin below the top edge.
	cw, ch := cover.Bounds().Dx(), cover.Bounds().Dy()
	lb := logo.Bounds()
	lw := cw * 85 / 100
	lh := max(1, lw*lb.Dy()/lb.Dx())
	if lh > ch/2 { // a tall logo: at most half the cover, same aspect
		lh = max(1, ch/2)
		lw = max(1, lh*lb.Dx()/lb.Dy())
	}
	at := image.Rect((cw-lw)/2, ch*4/100, (cw-lw)/2+lw, ch*4/100+lh)
	xdraw.ApproxBiLinear.Scale(cover, at, logo, lb, xdraw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, cover, &jpeg.Options{Quality: 90}); err != nil {
		return nil, fmt.Errorf("encoding cover: %w", err)
	}
	return out.Bytes(), nil
}

// errLogo marks a withLogo failure caused by the logo, not the art.
var errLogo = errors.New("logo")

// decodeCover decodes an image fetchArt accepted (PNG, JPEG or WebP) of at
// most logoCoverMaxPixels: withLogo holds two decoded at once, and a 4096²
// 16-bit PNG alone is 128 MiB, against the operator's 256Mi limit.
func decodeCover(data []byte) (image.Image, error) {
	formats := []struct {
		config func(io.Reader) (image.Config, error)
		decode func(io.Reader) (image.Image, error)
	}{{png.DecodeConfig, png.Decode}, {jpeg.DecodeConfig, jpeg.Decode}, {webp.DecodeConfig, webp.Decode}}
	for _, f := range formats {
		cfg, err := f.config(bytes.NewReader(data))
		if err != nil {
			continue
		}
		if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > logoCoverMaxPixels {
			return nil, fmt.Errorf("decoding cover: %dx%d is over %d pixels", cfg.Width, cfg.Height, logoCoverMaxPixels)
		}
		return f.decode(bytes.NewReader(data))
	}
	return nil, errors.New("decoding cover: not a PNG, JPEG or WebP")
}

// storeArtURLs returns a Store product's portrait art URLs from the cache, or
// looks them up (none on failure: the game keeps its other art).
//
// A failed lookup keeps the last good URLs: dropping them would put the
// square cover back on every App until the next lookup, then the poster again.
func (c *Catalogue) storeArtURLs(ctx context.Context, storeID string) []string {
	e, ok := c.storeArt[storeID]
	if ok && c.now().Before(e.next) {
		return e.urls
	}
	if ctx.Err() != nil {
		return e.urls
	}
	urls, err := c.StoreArt(ctx, storeID)
	switch {
	case err != nil && ctx.Err() != nil:
		return e.urls // out of budget, not the lookup's fault
	case err != nil:
		klog.V(2).Infof("Catalogue: no Store catalog art for %s: %v", storeID, err)
		c.storeArt[storeID] = storeArtEntry{urls: e.urls, next: c.now().Add(catalogueArtRetry)}
	default:
		c.storeArt[storeID] = storeArtEntry{urls: urls, next: c.now().Add(storeCatalogTTL)}
	}
	return c.storeArt[storeID].urls
}

// storeArt looks a product up in the Store catalog and returns its
// storeArtPurposes images' URLs, best first. Only URLs checkArtURL allows are
// returned; the images are then fetched like any other box art.
func storeArt(ctx context.Context, client *http.Client, storeID string) ([]string, error) {
	if !storeProductID.MatchString(storeID) {
		return nil, fmt.Errorf("invalid Store product ID %q", storeID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(storeCatalogURL, storeID), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("building Store catalog request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying the Store catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("querying the Store catalog: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, storeCatalogMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading the Store catalog: %w", err)
	}
	if len(data) > storeCatalogMaxBytes {
		return nil, fmt.Errorf("the Store catalog reply is over %d bytes", storeCatalogMaxBytes)
	}
	return parseStoreArt(data, storeID)
}

// parseStoreArt picks storeID's storeArtPurposes image URLs out of a Store
// catalog reply.
func parseStoreArt(data []byte, storeID string) ([]string, error) {
	var reply struct {
		Products []struct {
			ProductID           string `json:"ProductId"`
			LocalizedProperties []struct {
				Images []struct {
					ImagePurpose string `json:"ImagePurpose"`
					URI          string `json:"Uri"`
				} `json:"Images"`
			} `json:"LocalizedProperties"`
		} `json:"Products"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, fmt.Errorf("parsing the Store catalog reply: %w", err)
	}
	var urls []string
	seen := map[string]bool{}
	for _, p := range reply.Products {
		if p.ProductID != storeID {
			continue
		}
		for _, want := range storeArtPurposes {
			for _, lp := range p.LocalizedProperties {
				for _, img := range lp.Images {
					if img.ImagePurpose != want.purpose {
						continue
					}
					u := img.URI
					if strings.HasPrefix(u, "//") {
						u = "https:" + u
					}
					// No query or fragment of its own: want.query is appended.
					parsed, err := url.Parse(u)
					if err != nil || checkArtURL(parsed) != nil || strings.ContainsAny(u, "?# ") {
						continue
					}
					if u += want.query; !seen[u] {
						seen[u] = true
						urls = append(urls, u)
					}
					// art tries these in turn within the scan's art budget.
					if len(urls) == storeArtMaxURLs {
						return urls, nil
					}
				}
			}
		}
	}
	return urls, nil
}

// setEnv sets name=value in env, replacing any earlier value.
func setEnv(env []corev1.EnvVar, name, value string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(env)+1)
	for _, e := range env {
		if e.Name != name {
			out = append(out, e)
		}
	}
	return append(out, corev1.EnvVar{Name: name, Value: value})
}

// checkArtURL allows only https URLs on artHosts.
func checkArtURL(u *url.URL) error {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return fmt.Errorf("box art URL %s is not plain https", u.Redacted())
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range artHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return fmt.Errorf("box art host %q is not allowed", host)
}

// artUserAgent identifies box art fetches, as Wikimedia's policy asks.
const artUserAgent = "direwolf-catalogue/1.0 (https://github.com/xerktech/fenrir)"

// fetchArt downloads a box art image: from an allowed host, at most
// catalogueMaxArtBytes, and a PNG, JPEG or WebP (what moonlight-proxy can
// serve as the cover).
func fetchArt(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parsing box art URL: %w", err)
	}
	if checkErr := checkArtURL(u); checkErr != nil {
		return nil, checkErr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("building box art request: %w", err)
	}
	// Wikimedia refuses Go's default User-Agent (403).
	req.Header.Set("User-Agent", artUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching box art: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching box art: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, catalogueMaxArtBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading box art: %w", err)
	}
	if len(data) > catalogueMaxArtBytes {
		return nil, fmt.Errorf("box art is over %d bytes", catalogueMaxArtBytes)
	}
	if !isCoverImage(data) {
		return nil, errors.New("box art is not a PNG, JPEG or WebP of at most 4096x4096")
	}
	return data, nil
}

// isCoverImage reports whether data is an image moonlight-proxy can serve,
// of a size it can afford to decode on every request.
func isCoverImage(data []byte) bool {
	for _, decode := range []func(io.Reader) (image.Config, error){png.DecodeConfig, jpeg.DecodeConfig, webp.DecodeConfig} {
		if cfg, err := decode(bytes.NewReader(data)); err == nil {
			return cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= catalogueMaxArtSide && cfg.Height <= catalogueMaxArtSide
		}
	}
	return false
}
