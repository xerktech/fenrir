package controllers

import (
	"bytes"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1types "games-on-whales.github.io/direwolf/pkg/api/v1alpha1"
)

// The fixture games volume (testdata/catalogue/games/eaapp) holds two EA app
// game folders: STAR WARS Battlefront II (contentID 1035052, executable named
// in another case) and a game launch-eaapp does not play.

// swbf2InstallerData is an installerdata.xml listing SWBF2's offer id.
const swbf2InstallerData = `<?xml version="1.0" encoding="utf-8"?>
<DiPManifest version="4.0"><contentIDs><contentID>1035052</contentID></contentIDs></DiPManifest>`

// eaappFiles is a scan archive of one EA app game folder with its .exe list.
func eaappFiles(folder, installerData, exes string) map[string][]byte {
	return map[string][]byte{
		"/games/eaapp/" + folder + eaappInstallerData: []byte(installerData),
		"/tmp/tmp.x" + eaappExes + folder:             []byte(exes),
	}
}

// The fixture folders through the real scan script: only SWBF2 gets a game,
// titled and with art from eaappProducts.
func TestCatalogueScanEAapp(t *testing.T) {
	games := slices.DeleteFunc(scanFixture(t, "testdata/catalogue"), func(g catalogueGame) bool {
		return g.Store != v1alpha1types.CatalogueStoreEAapp
	})
	if len(games) != 1 {
		t.Fatalf("EA app games = %+v, want swbf2 alone", games)
	}
	if g := games[0]; g.ID != "swbf2" || g.Title != "STAR WARS Battlefront II" || !slices.Equal(g.ArtURL, eaappProducts["swbf2"].art) {
		t.Errorf("EA app game = %+v", g)
	}
}

// A game whose manifest arrived before its executable (a download) gets no
// App, through the real scan script; nor does one with no folder at all.
func TestCatalogueScanEAappNeedsExecutable(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, map[string]string{
		"games/eaapp/SWBF2/__Installer/installerdata.xml": swbf2InstallerData,
		"games/eaapp/SWBF2/__Installer/Touchup.exe":       "", // not top-level
		"games/eaapp/SWBF2/other.exe":                     "",
	})
	if err := os.Mkdir(dir+"/games/eaapp/SWBF2/starwarsbattlefrontii.exe", 0o755); err != nil {
		t.Fatal(err) // a directory by the executable's name is no executable
	}
	for _, g := range scanFixture(t, dir) {
		if g.Store == v1alpha1types.CatalogueStoreEAapp {
			t.Errorf("game %+v catalogued without its executable", g)
		}
	}
	writeFixture(t, dir, map[string]string{"games/eaapp/SWBF2/STARWARSBATTLEFRONTII.EXE": ""})
	if games := scanFixture(t, dir); !slices.ContainsFunc(games, func(g catalogueGame) bool { return g.ID == "swbf2" }) {
		t.Errorf("SWBF2 with its executable not catalogued: %+v", games)
	}
	dir = t.TempDir()
	writeFixture(t, dir, map[string]string{"games/.keep": ""})
	if games := scanFixture(t, dir); len(games) != 0 {
		t.Errorf("no eaapp folder: %+v", games)
	}
}

// Layouts a user may well make under eaapp never fail the scan: a folder
// linked under a second name (one manifest archived twice), a link loop in a
// game folder, a dangling link, a plain file.
func TestCatalogueScanEAappBenignLayouts(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, map[string]string{
		"games/eaapp/SWBF2/__Installer/installerdata.xml": swbf2InstallerData,
		"games/eaapp/SWBF2/starwarsbattlefrontii.exe":     "",
		"games/eaapp/notes.txt":                           "",
		"games/eaapp/Permission denied/.keep":             "", // stat's message quotes the path
		"games/eaapp/Not a game/__Installer/.keep":        "",
	})
	for link, target := range map[string]string{
		"games/eaapp/Alias":      "SWBF2",
		"games/eaapp/SWBF2/loop": ".",
		"games/eaapp/SWBF2/gone": "missing.exe",
	} {
		if err := os.Symlink(target, dir+"/"+link); err != nil {
			t.Fatal(err)
		}
	}
	if games := scanFixture(t, dir); !slices.ContainsFunc(games, func(g catalogueGame) bool { return g.ID == "swbf2" }) {
		t.Errorf("SWBF2 not catalogued: %+v", games)
	}
}

// The real scan script fails, rather than reading no games, on a manifest
// over the store cap, a dangling one, or a game folder it cannot list.
func TestCatalogueScanEAappHostileFiles(t *testing.T) {
	const rel = "games/eaapp/SWBF2/__Installer/installerdata.xml"
	dir := t.TempDir()
	writeFixture(t, dir, map[string]string{rel: strings.Repeat("x", catalogueMaxStoreBytes+1)})
	if err := scanFixtureErr(t, dir); err == nil {
		t.Error("over-cap installerdata.xml: scan succeeded")
	}
	dir = t.TempDir()
	writeFixture(t, dir, map[string]string{"games/eaapp/SWBF2/__Installer/.keep": ""})
	if err := os.Symlink("missing", dir+"/"+rel); err != nil {
		t.Fatal(err)
	}
	if err := scanFixtureErr(t, dir); err == nil {
		t.Error("dangling installerdata.xml symlink: scan succeeded")
	}
	// Too many .exe names to be believed.
	dir = t.TempDir()
	files := map[string]string{rel: swbf2InstallerData}
	for i := range catalogueMaxManifestBytes / 32 {
		files[fmt.Sprintf("games/eaapp/SWBF2/%040d.exe", i)] = ""
	}
	writeFixture(t, dir, files)
	if err := scanFixtureErr(t, dir); err == nil {
		t.Error("over-cap .exe list: scan succeeded")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder; run as a non-root user (CI does)")
	}
	dir = t.TempDir()
	writeFixture(t, dir, map[string]string{rel: swbf2InstallerData, "games/eaapp/SWBF2/starwarsbattlefrontii.exe": ""})
	eaapp := dir + "/games/eaapp"
	if err := os.Chmod(eaapp, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(eaapp, 0o755) })
	if err := scanFixtureErr(t, dir); err == nil {
		t.Error("unreadable eaapp folder: scan succeeded")
	}
	// A game folder, or its __Installer, the glob cannot search would
	// otherwise read as the game uninstalled.
	// Nor may a game folder, or its __Installer, linked into a directory the
	// scan cannot read, however many links lead there.
	chain := func(n int) map[string]string { // games/eaapp/SWBF2 -> l1 -> ... -> priv/SWBF2
		links := map[string]string{"games/eaapp/SWBF2": "l1"}
		for i := 1; i < n; i++ {
			links[fmt.Sprintf("games/eaapp/l%d", i)] = fmt.Sprintf("l%d", i+1)
		}
		links[fmt.Sprintf("games/eaapp/l%d", n)] = "../../priv/SWBF2"
		return links
	}
	for name, links := range map[string]map[string]string{
		"folder link":            chain(1),
		"two links":              chain(2),
		"nine links":             chain(9),
		"__Installer link":       {"games/eaapp/SWBF2/__Installer": "../../../priv/SWBF2/__Installer"},
		"installerdata.xml link": {"games/eaapp/SWBF2/__Installer/installerdata.xml": "../../../../priv/SWBF2/__Installer/installerdata.xml"},
	} {
		dir := t.TempDir()
		writeFixture(t, dir, map[string]string{"priv/SWBF2/" + strings.TrimPrefix(rel, "games/eaapp/SWBF2/"): swbf2InstallerData, "games/eaapp/.keep": ""})
		for link, target := range links {
			if err := os.MkdirAll(filepath.Dir(dir+"/"+link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, dir+"/"+link); err != nil {
				t.Fatal(err)
			}
		}
		priv := dir + "/priv"
		if err := os.Chmod(priv, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(priv, 0o755) })
		if err := scanFixtureErr(t, dir); err == nil {
			t.Errorf("%s into an unreadable directory: scan succeeded", name)
		}
	}
	for p, mode := range map[string]os.FileMode{"SWBF2": 0o644, "SWBF2/__Installer": 0o000, "SWBF2/": 0o311} {
		dir := t.TempDir()
		writeFixture(t, dir, map[string]string{rel: swbf2InstallerData, "games/eaapp/SWBF2/starwarsbattlefrontii.exe": ""})
		p = dir + "/games/eaapp/" + p
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
		if err := scanFixtureErr(t, dir); err == nil {
			t.Errorf("game folder %s at %o: scan succeeded", strings.TrimPrefix(p, dir), mode)
		}
	}
}

func TestParseEAapp(t *testing.T) {
	if games, err := parseEAapp(map[string][]byte{}); err != nil || games != nil {
		t.Errorf("no folders: %v, %v; want no games, no error", games, err)
	}
	both := eaappFiles("SWBF2", swbf2InstallerData, "starwarsbattlefrontii.exe\x00")
	maps.Copy(both, eaappFiles("SWBF2 copy", swbf2InstallerData, "StarWarsBattlefrontII.exe\x00"))
	for name, tc := range map[string]struct {
		files map[string][]byte
		want  []string
	}{
		"installed":                     {eaappFiles("SWBF2", swbf2InstallerData, "a.exe\x00starwarsbattlefrontii.exe\x00"), []string{"swbf2"}},
		"exe in another case":           {eaappFiles("SWBF2", swbf2InstallerData, "StarWarsBattlefrontII.EXE\x00"), []string{"swbf2"}},
		"no executable":                 {eaappFiles("SWBF2", swbf2InstallerData, "a.exe\x00"), nil},
		"exe name inside a line":        {eaappFiles("SWBF2", swbf2InstallerData, "x starwarsbattlefrontii.exe\x00"), nil},
		"exe name after a newline":      {eaappFiles("SWBF2", swbf2InstallerData, "x\nstarwarsbattlefrontii.exe\x00"), nil},
		"utf8 without a hyphen":         {eaappFiles("SWBF2", `<?xml version="1.0" encoding="UTF8"?><a><contentID>1035052</contentID></a>`, "starwarsbattlefrontii.exe\x00"), []string{"swbf2"}},
		"contentID split by a comment":  {eaappFiles("SWBF2", `<a><contentID>1035<!-- -->052</contentID></a>`, "starwarsbattlefrontii.exe\x00"), []string{"swbf2"}},
		"offer behind a long contentID": {eaappFiles("SWBF2", "<a><contentID>"+strings.Repeat(" ", eaappMaxContentID)+"1035052</contentID></a>", "starwarsbattlefrontii.exe\x00"), nil},
		"offer before long padding":     {eaappFiles("SWBF2", "<a><contentID>1035052"+strings.Repeat(" ", eaappMaxContentID)+"9</contentID></a>", "starwarsbattlefrontii.exe\x00"), nil},
		"contentID with a child":        {eaappFiles("SWBF2", `<a><contentID><b/>1035052</contentID></a>`, "starwarsbattlefrontii.exe\x00"), nil},
		"unknown offer":                 {eaappFiles("Other", `<DiPManifest><contentIDs><contentID>71234</contentID></contentIDs></DiPManifest>`, "starwarsbattlefrontii.exe\x00"), nil},
		"offer as a prefix":             {eaappFiles("Other", `<DiPManifest><contentIDs><contentID>10350521</contentID></contentIDs></DiPManifest>`, "starwarsbattlefrontii.exe\x00"), nil},
		"offer in another element":      {eaappFiles("Other", `<DiPManifest><gameTitle>1035052</gameTitle></DiPManifest>`, "starwarsbattlefrontii.exe\x00"), nil},
		"padded contentID":              {eaappFiles("SWBF2", "<DiPManifest><contentIDs><contentID>\n  1035052\n</contentID></contentIDs></DiPManifest>", "starwarsbattlefrontii.exe\x00"), []string{"swbf2"}},
		"no contentIDs":                 {eaappFiles("SWBF2", `<DiPManifest/>`, "starwarsbattlefrontii.exe\x00"), nil},
		"two folders, one game":         {both, []string{"swbf2"}},
		"not under eaapp":               {map[string][]byte{"/games/other/SWBF2" + eaappInstallerData: []byte("not xml")}, nil},
	} {
		games, err := parseEAapp(tc.files)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var ids []string
		for _, g := range games {
			ids = append(ids, g.ID)
			if g.Store != v1alpha1types.CatalogueStoreEAapp {
				t.Errorf("%s: store %q", name, g.Store)
			}
		}
		if !slices.Equal(ids, tc.want) {
			t.Errorf("%s: games %v, want %v", name, ids, tc.want)
		}
	}
}

// A contentID split into many text tokens (comments, CDATA, PIs) parses in
// linear time: concatenated without a bound, 1 MiB took over a minute (QA).
// 1 MiB, not the 8 MiB cap: encoding/xml is ~10x slower under -race (CI).
func TestParseInstallerDataSplitTextIsLinear(t *testing.T) {
	for _, piece := range []string{"a<!---->", "<![CDATA[a]]>", "a<?p?>"} {
		data := []byte("<a><contentID>" + strings.Repeat(piece, (1<<20)/len(piece)) + "</contentID></a>")
		start := time.Now()
		ids, err := parseInstallerData(data)
		if err != nil || len(ids) != 0 {
			t.Errorf("%q: ids of %d, err %v", piece, len(ids), err)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%q: 1 MiB took %v", piece, d)
		}
	}
}

// A manifest that is not XML, or a folder the scan archived no .exe list
// for, fails the scan: read as fewer games, it would delete their Apps.
func TestParseEAappRejects(t *testing.T) {
	for name, files := range map[string]map[string][]byte{
		"empty":          eaappFiles("SWBF2", "", "starwarsbattlefrontii.exe\x00"),
		"torn":           eaappFiles("SWBF2", swbf2InstallerData[:len(swbf2InstallerData)-5], "starwarsbattlefrontii.exe\x00"),
		"not XML":        eaappFiles("SWBF2", "1035052 secret", "starwarsbattlefrontii.exe\x00"),
		"UTF-16 claimed": eaappFiles("SWBF2", `<?xml version="1.0" encoding="utf-16"?><a/>`, "starwarsbattlefrontii.exe\x00"),
		"charset named":  eaappFiles("SWBF2", `<?xml version="1.0" encoding="secret"?><a/>`, "starwarsbattlefrontii.exe\x00"),
		"entity named":   eaappFiles("SWBF2", `<a>&secret;</a>`, "starwarsbattlefrontii.exe\x00"),
		"element named":  eaappFiles("SWBF2", "<a></secret"+strings.Repeat("x", 1<<20)+">", "starwarsbattlefrontii.exe\x00"),
		"no .exe list":   {"/games/eaapp/SWBF2" + eaappInstallerData: []byte(swbf2InstallerData)},
	} {
		if games, err := parseEAapp(files); err == nil {
			t.Errorf("%s: parsed as %+v, want an error", name, games)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "SWBF2") || len(err.Error()) > 200 {
			t.Errorf("%s: error %q quotes the file or folder", name, err)
		}
	}
}

// Every catalogued product is one launch-eaapp plays, with the same offer id
// and executable, and the reverse: an App launch-eaapp refuses only ends its
// session, and one matched by another offer id launches a different game.
func TestEAappProductsLaunchable(t *testing.T) {
	script, err := os.ReadFile("../../images/gow-nvidia32/root/opt/direwolf/launch-eaapp")
	if err != nil {
		t.Fatal(err)
	}
	// Any pattern before ") offer=" is captured whole, so `a|b)` or `"x")`
	// shows up as a mismatch rather than going unseen.
	matches := regexp.MustCompile(`(?m)^\s+(\S+)\) offer=(\S+) exe=(\S+) ;;`).FindAllSubmatch(script, -1)
	launchable := map[string][2]string{}
	for _, m := range matches {
		launchable[string(m[1])] = [2]string{string(m[2]), string(m[3])}
	}
	if cases := regexp.MustCompile(`(?m)^\s+\S+\) offer=`).FindAll(script, -1); len(cases) != len(matches) {
		t.Errorf("launch-eaapp has %d cases, %d in the form this test reads", len(cases), len(matches))
	}
	catalogued := map[string][2]string{}
	for id, p := range eaappProducts {
		catalogued[id] = [2]string{p.offer, p.exe}
	}
	if len(launchable) == 0 || !maps.Equal(catalogued, launchable) {
		t.Errorf("eaappProducts %v, launch-eaapp plays %v; want the same", catalogued, launchable)
	}
	coverOf := map[string]string{}
	offerOf := map[string]string{}
	for id, p := range eaappProducts {
		if other, ok := offerOf[p.offer]; ok {
			t.Errorf("%s and %s share offer %s", other, id, p.offer)
		}
		offerOf[p.offer] = id
		for _, a := range p.art {
			if other, ok := coverOf[a]; ok {
				t.Errorf("%s and %s share art %s; give each its own", other, id, a)
			}
			coverOf[a] = id
			if u, err := url.Parse(a); err != nil || checkArtURL(u) != nil {
				t.Errorf("%s art %s is not on artHosts", id, a)
			}
		}
		if len(p.art) == 0 || p.title == "" {
			t.Errorf("%s has no art or title", id)
		}
		if !regexp.MustCompile(`^[a-z0-9]{1,32}$`).MatchString(id) || catalogueAppName(v1alpha1types.CatalogueStoreEAapp, id) != "eaapp-"+id {
			t.Errorf("product %q is not safe in a shell line and an App name", id)
		}
	}
}

// With an EA app base App, an installed SWBF2 becomes a Moonlight App whose
// container names the product in EAAPP_PRODUCT, keeping requireAppPod.
func TestCatalogueSyncEAappGame(t *testing.T) {
	base := baseApp("eaapp-base", nil)
	base.Spec.RequireAppPod = true
	f := newCatalogueFixture(t, baseApp("steam-base", nil), baseApp("heroic-base", nil), base)
	f.catalogue.EAappBaseApp = "eaapp-base"
	f.scan(t)

	app := f.app(t, "eaapp-swbf2")
	if app.Labels[v1alpha1types.CatalogueLabel] != v1alpha1types.CatalogueStoreEAapp || app.Spec.Title != "STAR WARS Battlefront II" || app.Spec.Hidden || !app.Spec.RequireAppPod {
		t.Errorf("eaapp-swbf2 labels %v title %q hidden %v requireAppPod %v", app.Labels, app.Spec.Title, app.Spec.Hidden, app.Spec.RequireAppPod)
	}
	env := map[string]string{}
	for _, e := range app.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env[eaappProductEnv] != "swbf2" || env[LaunchCommandEnv] != "/opt/direwolf/launch-eaapp swbf2" || env["KEEP"] != "1" {
		t.Errorf("eaapp-swbf2 env = %v", env)
	}
	if _, ok := env[battlenetProductEnv]; ok {
		t.Error("eaapp-swbf2 got BATTLENET_PRODUCT")
	}
	if len(app.Spec.AppAssetWebP) == 0 || bytes.Equal(app.Spec.AppAssetWebP, []byte("base-art")) {
		t.Error("eaapp-swbf2 has no cover of its own")
	}
	if !slices.Contains(f.fetched, eaappProducts["swbf2"].art[0]) {
		t.Errorf("SWBF2 cover not fetched; fetched %v", f.fetched)
	}
	list, err := f.dw.DirewolfV1alpha1().Apps(libraryTestNS).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list.Items {
		if a.Labels[v1alpha1types.CatalogueLabel] == v1alpha1types.CatalogueStoreEAapp && a.Name != "eaapp-swbf2" {
			t.Errorf("App %s made for a game launch-eaapp does not play", a.Name)
		}
	}
}

// An EA app App's ID goes into EAAPP_PRODUCT and its launch line, so a
// refresh accepts only a catalogued product.
func TestCatalogueGameOfEAappID(t *testing.T) {
	app := func(name, id string) *v1alpha1types.App {
		return &v1alpha1types.App{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Labels:      map[string]string{v1alpha1types.CatalogueLabel: v1alpha1types.CatalogueStoreEAapp},
				Annotations: map[string]string{catalogueIDAnnotation: id},
			},
			Spec: v1alpha1types.AppSpec{Template: &corev1.PodTemplateSpec{}},
		}
	}
	if _, err := catalogueGameOf(app("eaapp-swbf2", "swbf2")); err != nil {
		t.Errorf("valid EA app App rejected: %v", err)
	}
	for _, tc := range []struct{ name, id string }{
		{"eaapp-bf1", "bf1"},
		{catalogueAppName("eaapp", "swbf2;reboot"), "swbf2;reboot"},
		{"eaapp-swbf2", "SWBF2"},
		{"eaapp-1035052", "1035052"},
	} {
		if _, err := catalogueGameOf(app(tc.name, tc.id)); err == nil {
			t.Errorf("forged EA app App %s (ID %q) accepted", tc.name, tc.id)
		}
	}
}
