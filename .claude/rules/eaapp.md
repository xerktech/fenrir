---
paths:
  - images/library/**
  - images/gow-nvidia32/**
  - pkg/controllers/catalogue*.go
---

# EA app (XERK-4872 epic; from the XERK-4873 hand-run spike, talos04, 2026-12-19)

Run in a scratch pod of the Library image (`library:main@sha256:3e82d839…`, emptyDir home), EA app
13.847.2.6362, Proton `cachyos-11.0-20261005-slr`. Everything here was seen before sign-in: no
EA account was available to the session. "Open" lists what still needs one.

## In the Library image (XERK-4874)

- `/usr/bin/eaapp` runs it with the image's `/opt/proton-cachyos` (Battle.net's pin) in the prefix
  `~/.local/share/eaapp`, only ever as abc. Tests: `images/library/eaapp_test.go` (stub Proton).
  - Its first start runs `/opt/eaapp/EAappInstaller.exe /quiet /norestart EAX_LAUNCH_CLIENT=0`
    (no window; ~20s on talos04), then starts the client itself: the client is held back so the
    install folder is set before it first runs.
  - The client is found by its versioned folder (`sort -V`, newest), never through the
    `EA Desktop\EA Desktop` link. An installer that leaves none fails the start, naming its log.
  - The operator sets `EAAPP_GAMES` to `<--library-games-path>/eaapp` in the Library pod.
  - `init-eaapp` (root) makes `$EAAPP_GAMES` for abc, never following a link, then runs
    `eaapp --prepare` as abc: `UseTakeFocus=N`, `ShowSystray=0` (as `battlenet.md`).
  - Install folder: the installer gets `EAX_DOWNLOAD_IN_PLACE_DIR=Z:\games\eaapp\`, and
    `machine.downloadinplacedir` in `machine.ini` is set to it when absent or still EA's default
    (a folder picked in settings stays), by `--prepare` and by a start with no client running.
  - Seen live (XERK-4874 QA): the installer argument alone writes it; the client left the file
    alone at a cold start before sign-in. Whether it keeps or honours it once signed in: open.
  - Live `machine.ini` is `key=value` lines, LF, no BOM, no final newline; the editor keeps that
    shape, splitting on LF only and keeping each line's own CR.
    Tests: `TestEAappKeepsMachineINIShape`, `TestEAappKeepsMixedLineEndings`.
  - Only `--prepare` runs `wineserver -w`: a desktop start beside a running client would hang.
  - The menu icon is the installer's own 256px PNG (`wrestool`/`icotool`, as Battle.net's).
  - The Library pod is not host-networked (`TestLibraryEnsurePodStartsLibrary`), so the
    listeners below stay in its own loopback.

## Installer

- `https://origin-a.akamaihd.net/EA-Desktop-Client-Download/installer-releases/EAappInstaller.exe`
  is a 2 MB WiX Burn bundle (PE32) at an unversioned URL: its bytes change with every EA release
  (Last-Modified 2026-12-17 at the spike). A sha256 pin in a Dockerfile breaks the build then;
  bump it like Battle.net's setup.
  - It downloads the client MSI from a versioned URL in the same folder
    (`EAapp-13.847.2.6362-17256488.msi`, 263 MB). Burn checks a payload against the hash the
    bundle carries (WiX behaviour, not measured here), so pinning the bundle pins the MSI.
  - `msiexec /i <that MSI> /qn`, with or without the bundle's properties (in its Burn log),
    installed nothing under Wine, twice. Install through the bundle.
- `EAappInstaller.exe /quiet /norestart` installs with no window and starts the client
  (`EAX_LAUNCH_CLIENT` defaults to 1). The clicked "Let's go" path took ~2 minutes.
- Burn's log: `AppData\Local\Temp\EA_app_<timestamp>.log` in the prefix.
- The client is 64-bit (`EADesktop.exe` PE32+); the bundle and the VC++ redists it installs
  (2010–2022, x86 and x64) are 32-bit too, so both Wine sides are needed.
- Layout: `C:\Program Files\Electronic Arts\EA Desktop\<version>\EA Desktop\*.exe`.
  `...\EA Desktop\EA Desktop\` is a Windows directory link to the versioned folder; Wine
  follows it (the URL handler and the service start from it), but on Linux it is an empty
  directory named `EA Desktop?`. Linux-side scripts must use the versioned path.

## Running it under Proton

- `proton run` as for Battle.net (`battlenet.md`): `STEAM_COMPAT_DATA_PATH` (spike prefix
  `~/.local/share/eaapp`), `STEAM_COMPAT_CLIENT_INSTALL_PATH`. Without umu's `GAMEID`
  protonfixes skips every fix, so the image applies them by hand.
- Carried from Battle.net, not re-measured here: `PROTON_USE_XALIA=0`, `PROTON_FSR4_UPGRADE=0`,
  `UseTakeFocus=N`. With Xalia off, the client idled at ~6% of a core on the sign-in page.
- Hardware acceleration: none needed. The CEF sign-in page rendered on the GPU-less pod with
  no setting changed (unlike Battle.net, which renders black).
- i386 libs: labels rendered; the Library image now has the i386 set Battle.net needed.
- Keyboard from Selkies into the sign-in page is untested (xdotool's XTEST clicks worked).
- Maximized (as the Library's old labwc did), the installer and client windows still drew correctly
  at 1024x768. Selkies' desktop leaves them at their own size.

## Starting, duplicates and launching

- A second `proton run EADesktop.exe` while one runs starts no second client: it hands off
  and its `proton run` returns.
- `EALauncher.exe "origin2://game/launch?offerIds=<offer>"` (the registered `origin2:` handler)
  reaches the client as an external action: `Received external action, type:[GameLaunch]` in
  `ProgramData\EA Desktop\Logs\EADesktop.log`.
  - Sent to a running client, it is queued there.
  - Cold, it starts `EALaunchHelper.exe`, which starts the client as
    `EADesktop.exe -updater_call -ls=LaunchHelper -gameSdkPort=3216 -silent` and the action
    still arrives (Battle.net instead drops a cold `--exec`). The window still shows to sign in.
  - `EALaunchHelper.exe` stays running after the action is delivered.
  - Whether repeated sends start a second game copy: open (needs an installed game).
- `link2ea:` is registered too (`Link2EA.exe`, Steam's EA-game bridge); not needed here.
- Killing `EABackgroundService.exe` is undone: the client logs "Relaunching BGS after
  disconnect" and starts it again. Killing `EALocalHostSvc.exe` was not undone within 20s.

## In a game session (`eaapp` target of `images/gow-nvidia32`, XERK-4875)

- `launch-eaapp` (`$EAAPP_PRODUCT`, allowlist `swbf2`) runs the Library's prefix
  (`~/.local/share/eaapp`) and client with the image's `/opt/proton-cachyos`, the Library's pin
  (`TestBattlenetProtonMatchesLibrary` covers both targets: one stage).
  - `swbf2` → offer `1035052`, exe `starwarsbattlefrontii.exe`: both unverified until XERK-4900.
    The id is the one an Origin log showed Battlefront II launching with (2020); the EA app takes
    the contentID from a game's `installerdata.xml`. Fix the case once XERK-4900 records them.
  - The catalogue's `eaappProducts` (XERK-4876, `catalogue.md`) is the same allowlist, offers and
    exes included (`TestEAappProductsLaunchable`).
  - Client: the newest `EA Desktop/<version>/EA Desktop/EADesktop.exe` by `sort -V` (13.847 >
    13.9); the launch goes through `EALauncher.exe` beside it.
  - Shape copied from `launch-battlenet` (`battlenet.md`): one launch 5s after the client is up
    (LSX on 127.0.0.1:3216 in `/proc/net/tcp`; after 60s regardless), then only every 90s with no
    game; game matched by Wine's argv[0] in any case, Proton wrappers excluded; other
    `steam_proton` windows to the scratchpad under sway; `killall sway` on failure; `wineserver -k`
    at the end; refuses the host user namespace.
  - No pad repair (`battlenet-pad-repair.py`): the half-installed Wolf pad is unseen here. Add
    it if XERK-4900 sees XInput slots read 1167.
  - It installs nothing: a missing client, a patch or an expired sign-in end the session after
    `EAAPP_LAUNCH_TIMEOUT` (300s).
  - Tests: `images/gow-nvidia32/launch_eaapp_test.go` (shares `launch_battlenet_test.go`'s
    decoys and PID-namespace runner; its pitfalls apply).

## Loopback listeners (requireAppPod)

- `127.0.0.1:3215` — `EALocalHostSvc.exe`, HTTP (`404` at `/`); falls back to `4215` when taken.
- `127.0.0.1:3216` — `EADesktop.exe`'s Origin SDK (LSX) server: games talk to the client here.
  Fixed: a second client on the same loopback logs `LSX server failed to listen to port 3216`
  (`ErrorLsxPortCouldNotBind`) and has no game SDK.
- `127.0.0.1:3217` — `EADesktop.exe`; gone when it exits. Purpose unprobed.
- `EABackgroundService.exe` has no TCP listener (its `BackgroundServicePort=2147483648` in
  `ProgramData\EA Desktop\backgroundservice.ini` is an IPC id). No UDP listeners.
- All show as `wineserver` in `ss -p`.
- So an EA App must set `spec.requireAppPod: true`: on the hostNetwork session pod these are
  the node's loopback, two sessions collide on 3216, and any node process reaches them.
- Listeners after sign-in and while a game runs: open.

## Files in the prefix

- `ProgramData\EA Desktop\machine.ini` — `machine.downloadinplacedir` (default
  `C:\Program Files\EA Games\`, in the home, which `steam-backup-saves` copies hourly).
  The bundle takes it as `EAX_DOWNLOAD_IN_PLACE_DIR`; `/quiet` with it set writes it
  (QA, XERK-4874).
- Logs: `ProgramData\EA Desktop\Logs\` (EADesktop, EALauncher, EALaunchHelper, EALocalHostSvc,
  EABackgroundService, cef). They hold telemetry; treat them as private.
- Per user: `AppData\Local\Electronic Arts\EA Desktop\` (CEF, OfflineCache, cloudsync).

## Live acceptance (XERK-4878, talos04, 2026-12-20 to 2026-12-23)

- Signed in at the Library (a person with EA Play); `machine.downloadinplacedir` stayed
  `Z:\games\eaapp\` after sign-in, and SWBF2's install went to
  `/games/eaapp/STAR WARS Battlefront II` with no folder picked by hand.
- EA's own ids for SWBF2: offer `Origin.OFR.50.0002148`, software `Origin.SFT.50.0000560`, slug
  `star-wars-battlefront-2` (`EADesktop.log` `initiateDownload`). Its `installerdata.xml` lists
  contentID `1035052` and exe `starwarsbattlefrontii.exe`, so the catalogue's match holds.
  Whether `origin2://…offerIds=1035052` launches it (vs the `Origin.OFR` id): open.
- A download stages every file as `<file>_DiP_Staged` in the game folder, `__Installer`'s
  included, so the catalogue sees no game until it unstages. `ProgramData\EA Desktop\
  InstallData\<game>\base-<software id>\` holds the download's journals (`*.eajrn`, maps).
- The catalogue made `eaapp-swbf2` with cover art from a live install (15:17 UTC).
- The Library's idle check did not count EA downloads; it now lists folders holding staged
  files (`library.md`). Whether a whole install keeps staged files to the end: open.
- Prefix files after sign-in: all 644/755, owned by abc. Session material sits in
  `ProgramData\EA Desktop\<sha256-named>\` (`IQ`, `CATS2`, `IS`, `NS`) and
  `AppData\Local\Electronic Arts\EA Desktop\` (`cookie.ini`, `user_<id>.ini`). Never print them.
- Library pod listeners after sign-in, mid-download: 127.0.0.1:3215/3216/3217 only (the EA app);
  the pod is not host-networked.
- The sign-in survives a Library restart (`DesktopFSM[authenticated]` with no page).
- Moonlight launch on a 3090 (2026-12-23): signed in with no prompt (`user.lgin.ckld`, no
  `DataDecryptError`), the game started by `offerIds=1035052`, and pad, video and audio worked
  with no duplicate client or white Wine window, as the owner reported. Quitting in game
  ended the Session.
- The first minutes of a new GPU's first launch crackle: shader compiles drive SWBF2 past its
  16-CPU limit (CFS-throttled in ~60% of periods), then it stops. Video stays smooth. Not a
  defect; the caches live in the shared home.
- A disconnect kept the pod 10m; `/resume` reattached the running game in the same pod; quitting
  in game ended the Session (app exit 0). Owner-confirmed and in the operator log (2026-12-23).
- The App pod is on the pod network (10.244.x, not the node's 10.10.10.34), so the EA app's
  127.0.0.1 listeners stay in its own network namespace, off talos04's loopback.

## Machine-bound sign-in (XERK-4878)

- The client encrypts its stored sign-in with a key from the machine. A session in another
  machine identity logs `User Data Storage error: type=[DataDecryptError]` 0.3s into its start,
  discards the login (`user.lgin.ckdiscard`), shows the sign-in page and rewrites the store:
  the Library is then signed out too. A launch waits on `enterAwaitingAuth` until the timeout.
- The input is the machine id: a non-root user can't read the DMI UUID (0400 root), so Wine
  reports `/var/lib/dbus/machine-id` as the machine UUID (`wmic csproduct get uuid`), never
  `/etc/machine-id`; without the file it reports `deaddead-…`. Replacing only `/etc` kept the
  sign-in; replacing both broke it. Hostname, MAC, pod IP and filesystem don't count.
- So both images pin one id, the Library base's own (`ARG MACHINE_ID`, both files):
  `TestEAappMachineIDMatchesLibrary`. Changing it signs everyone out once.
- The key also takes the first video controller's PnP id (WMI `Win32_VideoController`,
  `PCI\VEN_10DE&DEV_2BB1&SUBSYS_00000000&REV_00` on the RTX PRO 6000), seen live: with only
  the machine id pinned, a session on the GPU still got `DataDecryptError`.
  - Wine builds it from the Vulkan GPU behind the display. A GPU-less Library reports
    `VEN_0000&DEV_0000` ("Wine Adapter"); a DXVK `customVendorId` doesn't reach WMI, and
    Proton's `WINE_HIDE_*_GPU` only renames a real card. There is no faking it.
  - So the Library takes a share of the same card (`--library-gpu-claim-template`, `library.md`)
    and EA sessions are pinned to one model: xerktech/ArgoCD DeviceClass `rtx-3090.nvidia.com`
    (owner exception to its no-card-selector rule; the owner chose the 3090s over the 6000).
    On another model they lose the sign-in.
  - Each model has its own device id, so a pin to "any NVIDIA" is not enough. Wine reports
    `SUBSYS_00000000` and no serial, so any card of the model should do.
  - Moving the pin to another model signs everyone out once: the Library's first start on it
    discards the stored login. Sign in there again, before launching a session.
  - EA's telemetry `machineId` (`boot.hardware.all`, `params.system`) moves with the key: compare
    its hash between runs to test a change without signing in. Never print it.
- Maxima (open-source EA client, `maxima-lib/src/core/auth/hardware.rs`) lists the inputs:
  board vendor and serial (Wine: the machine id), BIOS vendor and serial, C: volume serial,
  that PnP id, CPU vendor and flags. Pin none of the others away from the Library's.
- Test a change on a copy of the prefix taken while the Library is signed in, never after a
  failed session (its store is already rewritten). Cut DNS so no copy uses the token.

## Open (needs an EA Play account; XERK-4900)

- Installed-games record (file + format), and SWBF2's offer id. The catalogue reads each game
  folder's `__Installer/installerdata.xml` meanwhile (`catalogue.md`); check that it lists the
  offer id `launch-eaapp` sends.
- Anti-cheat on other EA titles (SWBF2 runs under Wine, launched by offer id, with the Wolf
  pad in an App-pod session: XERK-4878).
