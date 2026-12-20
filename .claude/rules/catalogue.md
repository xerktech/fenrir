---
paths:
  - pkg/controllers/catalogue*.go
  - pkg/controllers/gpu_claim.go
  - pkg/controllers/library.go
  - pkg/controllers/testdata/catalogue/**
  - pkg/api/v1alpha1/app.go
  - pkg/moonlight/rest.go
  - pkg/moonlight/apps_test.go
  - cmd/operator/**
---

# Catalogue (App per installed game) and App.spec.gpu

- The scan execs `tar` in the Library pod; the operator never mounts the library.
  - The game library is talos04 local-path and the operator runs on any node.
  - Games only change while the Library runs, so it scans every `catalogueScanInterval` while
    the pod is ready, and once more in `stop()` after `steam -shutdown` (manifests flushed).
  - A scan error never stops the Library or its shutdown (it would hold the Steam lock).
  - Art fetching shares `catalogueArtBudget` per periodic scan; the `stop()` scan fetches none.
- Fail closed on deletes: any exec, tar or parse error (store read mid-write) syncs nothing.
  - A Heroic store that is present but empty is an error; only an absent one means no games.
  - `tar -h` follows symlinks: without it a symlinked store archives as empty, and its games'
    Apps (with their per-game settings) get deleted. A dangling symlink fails the scan.
  - The scan runs as the desktop user (`s6-setuidgid abc`): exec is root, and `-h` would
    follow a planted symlink to a root-only file. Parse errors never quote file content.
  - As abc, an unreadable directory would make a glob come up empty (no games, Apps deleted);
    the script's `reachable` fails the scan instead, for the stores, the default libraries and
    each library in `libraryfolders.vdf` (both the `config/` and `steamapps/` copies, current
    and pre-2021 formats, absolute paths only; each vdf is itself `reachable` and size-capped).
    Never for every folder on the games volume:
    ext4's root-only `lost+found` would fail every scan.
  - Library paths come from a user-writable file; a relative one once hung `reachable`
    forever. The script runs under `timeout`: a cancelled exec leaves its process running. `TestCatalogueScanUnreadableDirFails` skips
    as root, so run it as a non-root user (CI is).
  - `$home/.local/share/Steam` is a link to the sessions' install (see `library.md`); the
    scan reads through it, so keep `tar -h` and never resolve or reject that link.
  - A launcher whose base App is missing is skipped: its Apps stay, never "uninstalled".
  - Only Apps labelled `direwolf/catalogue=<store>` are ever updated or deleted, and a scan only
    those of its own library (`direwolf/library-owner=<user>`, absent for the shared one).
  - A User's own-library Apps are named `<user>-<store>-<id>` and keep the shared ID's Moonlight
    ID; `AppVisibleTo` shows and launches only the right one (proxy and operator both check).
- Generated Apps are a copy of their store's `--catalogue-<store>-app` base App.
  - The base App's container must run `$DIREWOLF_LAUNCH_COMMAND` (a shell command line).
  - The base should be `hidden: true`; copies reset `hidden` to false on create.
  - `hidden` and `gpu` are per-game settings: set from the base on create, then the user's.
    Everything else (template, wolfConfig, volumes) follows the base on every scan.
  - A base App change also reaches existing copies without a scan (XERK-1963): `RunRefresh`
    (leader, on `BaseAppChanges` and every `catalogueRefreshInterval`) re-copies the base.
    It reads each game back from its App; the ID annotation goes into a shell line, so it is
    checked as a scan would and must still give the App's name. It creates nothing.
  - Refresh deletes only Apps of a User's own library whose User is gone or lacks `spec.library`
    (XERK-2502): that Library never scans again. The User is read live, not from the informer
    (a lagging watch would delete a new User's Apps); a failed read deletes nothing.
    Tests: `TestCatalogueRefreshDeletesOrphanedOwnApps`.
    Tests: `catalogue_refresh_test.go`.
  - `Catalogue.BaseAppChanges` watches the names from `baseApps`, the list `bases` syncs from:
    a launcher added to `CatalogueOptions` but not there fails
    `TestCatalogueBaseAppChangesWatchesEveryBase`.
  - Refresh lists in pages (`catalogueRefreshPageSize`): every App carries its cover, and one
    LIST of 300 with 200 KB covers held ~140 MiB at once, beside the App informer's copy
    (256Mi operator limit).
  - RomM's Catalogue runs `RunRefresh` too: its base change reaches the ROMs' Apps at once,
    even while RomM is down (a failed RomM scan syncs nothing).
- The Library's files are user-writable, so treat them as untrusted:
  - Heroic appNames must match `heroicAppName` (they go into a shell line and a URL).
  - Box art is fetched only over https from `artHosts`, every redirect re-checked, at most
    1 MiB, PNG/JPEG/WebP only. Anything else is SSRF whose reply lands in a readable App.
  - More than `catalogueMaxGames` games fails the scan.
  - Size caps: per manifest/store in the script and `readTar`, and `maxExecOutput` on every exec.
    `cappedBuffer` must not embed `bytes.Buffer`: its `ReadFrom` lets `io.Copy` skip the cap.
  - client-go only logs a failed stream write and returns no error, so `streamCapped` must turn
    an overflowed `cappedBuffer` into one; else a cut-off tar reads as fewer games, and deletes.
  - `vdfMaxDepth` bounds the parser's recursion: deep nesting is a Go stack overflow,
    which kills the whole operator, not just the scan.
  - The art client dials public addresses only (`publicAddressOnly`), and covers are capped at
    4096px a side (moonlight-proxy decodes them on every request).
- Xodus Nexus (`--catalogue-nexus-app`, store `nexus`): the scan reads
  `~/.config/xodus-nexus/launcher-state.json`. Electron names userData after the packaged
  app.asar's package.json `name`; it has no `productName`, so not "Xodus Nexus" (seen at runtime).
  - Only `installState: "ready"` games get an App; `incomplete` is a download in progress.
  - A missing file is no games; a file with no `games` list fails the scan. An empty list is
    no games: Nexus writes the file atomically (temp + rename), so it is never torn.
  - IDs must match `nexusGameID` (16 lowercase hex, Nexus's own `validId`): they go into the
    launch line `xodus-nexus --launch-game <id>`, which runs the game with no launcher window
    and quits when it exits, ending the session.
  - Covers come from `coverUrl`/`heroUrl` (Microsoft Store CDN, often scheme-relative `//`).
    `coverDataUrl` (an inline data: URL) is ignored: art is only ever fetched from `artHosts`.
  - `coverUrl` is the Store's square BoxArt, which Moonlight's portrait tiles squash. So the
    game's `storeId` is looked up in the public Store catalog (`storeCatalogURL`, a fixed host;
    reply capped) for its Poster (asked at 600x900: full size can pass 1 MiB), then
    BrandedKeyArt, tried ahead of Nexus's own (XERK-2296). Lookups are cached per product
    (`storeCatalogTTL`; a failure for `catalogueArtRetry`). Tests: `TestCatalogueNexus*Poster`,
    `TestParseStoreArt`, `TestStoreArtRequestAndLimits`.
  - The scan archives a copy of the state with each `coverDataUrl` blanked: Nexus inlines logos
    up to ~4 MB of base64, so a few dozen games pass `catalogueMaxStoreBytes`, and an over-cap
    file fails the scan for every store. `LC_ALL=C` and no capture group keep the sed within the
    scan timeout. Tests: `TestCatalogueScanStripsNexusInlineCovers`.
- Battle.net (`--catalogue-battlenet-app`, store `battlenet`, XERK-2364): the scan reads the
  Agent's `product.db` in the Library's prefix (`battlenetProductDB`), a protobuf.
  - `protoWalk` is a bounded, non-recursive decoder (no protobuf dependency). Field numbers are
    Lutris's ProductDb.proto: uid 1; installed at 4 → 1 → 1 (confirmed on a live file).
  - Absent is no games; empty, torn, or a known field in another wire type fails the scan.
  - Only installed uids in `battlenetProducts` get an App; others are logged and skipped.
    That table must equal `launch-battlenet`'s case list (`TestBattlenetProductsLaunchable`):
    an App launch-battlenet refuses only ends its session. Add a game to both at once.
  - The battlenet image's startup reads the uid from `BATTLENET_PRODUCT`, never a shell line, so
    syncApp sets it beside `$DIREWOLF_LAUNCH_COMMAND` (`/opt/direwolf/launch-battlenet <uid>`).
  - Covers are fixed URLs in `battlenetProducts`, best first (exact hosts in `artHosts`).
    WoW's is Wikipedia's copy of the Midnight box art: Blizzard's sites publish no portrait
    cover with the logo. Blizzard's textless key art is the fallback.
  - No two products share an art URL (`TestBattlenetProductsLaunchable`): WoW Forever reusing
    retail's cover showed as two identical tiles. Forever's is its Blizzard page's key art.
  - A product's `logo` is drawn across the top of its art (`withLogo`), for a game whose only
    portrait art is textless (Forever). The annotation records art and logo URLs, so adding or
    changing a logo re-fetches. A logo that fails stores nothing (not textless art) and is what
    `artFailed` records. Scale with `ApproxBiLinear` (kernel scalers need hundreds of MB), and
    decode no image over `logoCoverMaxPixels`: two 4096² 16-bit PNGs decoded are 256 MiB.
    Tests: `TestCatalogueArtDrawsBattlenetLogo`.
  - Art fetches send `artUserAgent`: Wikimedia answers Go's default User-Agent with 403.
  - Tests: `catalogue_battlenet_test.go` (fixture product.db in `testdata/catalogue`).
- EA app (`--catalogue-eaapp-app`, store `eaapp`, XERK-4876): the scan reads each game folder's
  `$games/eaapp/<folder>/__Installer/installerdata.xml` (EA's DiPManifest) on the games volume.
  - Not a record in the prefix: where the client lists installed games is unrecorded until
    XERK-4900 signs in (`eaapp.md`). Revisit this store once it is.
  - A folder gets a product's App when one `contentID` equals the product's offer id and its
    top-level files include the product's exe (any case): a download whose manifest landed
    first gets none. The script archives each folder's `.exe` list beside its manifest
    (`eaappExes`, named after the folder), NUL-separated: a name may hold a newline.
  - The glob silently skips a game folder it can't search, which read as the game uninstalled
    (QA). So each `eaapp/*` whose manifest is missing is `stat`ed (C locale): only ENOENT,
    ENOTDIR or ELOOP at the message's end read as no game; anything else (EACCES, EIO) fails. Not `reachable`: it stops at a link, and the folder, `__Installer` or the
    manifest may each be a link into an unreadable directory.
  - `find` runs without `-L` (`-xtype f`): a `loop -> .` link failed every store's scan.
  - `tar --hard-dereference`: a file archived twice (a linked alias folder) is otherwise a
    hard-link entry, which `readTar` refuses, failing every store.
  - Absent `eaapp` folder is no games; a manifest that is not UTF-8 XML, or one with no list,
    fails the scan. Other offers are logged as a count and skipped.
  - `parseInstallerData` drops a contentID over `eaappMaxContentID` bytes whole: unbounded
    appends over text split by comments were quadratic (8 MiB ≈ an hour, QA). Its errors give
    a line number only: Go's XML errors quote the file. `TestParseInstallerDataSplitTextIsLinear`.
  - `eaappProducts` must equal `launch-eaapp`'s case list, ids, offers and exes alike
    (`TestEAappProductsLaunchable`). Add a game to both at once. swbf2's offer and exe are
    unverified (XERK-4900).
  - As Battle.net's: syncApp sets `EAAPP_PRODUCT` beside `$DIREWOLF_LAUNCH_COMMAND`
    (`/opt/direwolf/launch-eaapp <id>`), the base sets `spec.requireAppPod` (copies follow it),
    and covers are fixed URLs in the table (Steam's capsule of the same game).
  - Tests: `catalogue_eaapp_test.go` (fixture folders in `testdata/catalogue/games/eaapp`; their
    `.exe` stand-ins are un-ignored in `.gitignore`).
- The CRD rejects an empty `appAssetWebP` (the fake clientset doesn't): a catalogue App shows
  the base App's cover until its own is fetched.
- A name held by a hand-made App is never overwritten; that game is skipped, with an error.
- Moonlight IDs are an FNV hash in 2^30..2^31-1, clear of hand-written Apps' small IDs.
- moonlight-proxy serves `appAssetWebP` as WebP, PNG or JPEG (Steam's CDN is JPEG).
- It serves every cover as PNG scaled to fit 600x800 (`fitBoxArt`): Epic's 1200x1600 took ~8s
  per request to encode at full size on talos04, and Moonlight showed no cover (XERK-1343).
- A JPEG cover is turned upright per its EXIF Orientation (`jpegOrientation`, stdlib-only),
  scaled before it is rotated so the copy stays box-art sized. `TestAppAssetHonoursJPEGOrientation`.
- A hidden App is neither listed nor launchable by ID.
- `App.spec.gpu` is a per-Session ResourceClaim `<session>-gpu` owned by the Session:
  `capacity.requests.memory` for a share, none for the whole card (NVIDIA DRA consumable shares).
  - Pods reference it by name, so a template's generated claims' GC doesn't cover it.
  - A claim still owned by an earlier same-named Session is waited out, never adopted.
  - Don't combine it with a template GPU claim: the pod would get two cards.
  - The CRD checks only the memory string's shape: `addAppGPUClaim` rejects a value over
    int64 ("1e1000" has Value() 0), ending the Session.
  - Wolf gets it directly, not only via the App's containers: testball has none (XERK-1676).
    Tests: `TestContainerlessAppGPUReachesWolf`.
- Tests: `pkg/controllers/catalogue_test.go` (fixtures in `testdata/catalogue`, run through
  the real scan script); `TestHiddenAppsAreNotListed`, `TestAppAssetServesJPEGAsPNG` in
  `pkg/moonlight/apps_test.go`.
