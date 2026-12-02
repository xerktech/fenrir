---
paths:
  - pkg/moonlight/**
  - cmd/moonlight-proxy/**
  - pkg/controllers/session.go
---

# moonlight-proxy

- Every XML reply, errors included, is HTTP 200 with the error in the XML
  `status_code`/`status_message` (as Sunshine does): `writeErrorResponse` and `sendXML` force it.
  - moonlight-qt turns a non-2xx HTTP status into a transport error and never shows the message.
  - Exception: `/appasset` is an image, so its errors are real HTTP statuses (`writeAssetError`).
  - Tests: the `launch` helper in `launch_test.go` fails any non-200 reply.
- A 5xx from `writeErrorResponse` shows the client only `internalErrorMessage`; the detail
  (API errors naming Sessions, RBAC) goes to klog. A message the user can act on is a 4xx or
  a `streamRefusedError`, never a 5xx. Tests: `TestServerErrorHidesDetail`.
- A `/launch` reply carries `<gamesession>`, a `/resume` reply `<resume>` (as Sunshine does), keyed on
  the route because a resume with nothing to resume is served by `launchHandler`. Moonlight for
  Android fails a resume without it: "Missing mandatory field in host response: resume".
  Tests: `TestLaunchReplyFieldFollowsTheRoute`, `TestResume*` in `resume_test.go`.
- A `/cancel` reply carries `<cancel>1</cancel>`; without it Android's "quit and start" fails with
  `error 0`. Tests: `TestCancelReplyCarriesCancel`.
- `--launch-timeout` must stay under moonlight-qt's 120s launch request timeout, or the client
  gives up first and shows a generic error while the session keeps starting.
  - The operator's `unstartedSessionTTL` reaper must outlast it, or cold starts get reaped mid-launch.
    Tests: `TestUnstartedSessionTTLOutlastsLaunchTimeout` in `pkg/controllers/reaper_test.go`.
- `/launch` and `/resume` stop waiting early only on StreamStarted=False reason `StreamRefused`
  (a spec.config the operator can never stream, e.g. a non-IPv4 client), answered as an XML error.
  - Never fail fast on `StreamStartFailed`: it also means the pod is still starting, on every cold
    start. A new permanent refusal wraps `errStreamRefused` in the operator.
  - A launch's Session the operator deletes mid-wait (it ends an unstreamable one before its
    pod, XERK-1335) is answered the same way (`sessionEndedMessage`).
  - So is a /resume's Session gone or terminating before its key update.
    Tests: `TestResumeSessionEndedBeforeUpdate`.
  - A non-IPv4 client is refused by the proxy before any Session is created or updated
    (`refuseUnstreamableClient`), after the Close Library tile, which streams nothing.
    The operator's checks stay as the backstop. Tests: `Test*RefusesNonIPv4Client`.
  - `/resume` honours a refusal only if its `observedGeneration` is the resume's own.
  - The operator's early (pre-ready) client-IP check is for never-attached Sessions only: on a
    resume, the disconnect handling must run first or the Session is never reaped.
  - Tests: `TestLaunchStreamRefusedFailsFast`, `TestLaunchWaitsOutStreamStartFailed`,
    `TestResumeStreamRefused`, `TestStreamRefusedBeforePodReady`, `TestLaunchSessionEndedByOperator`,
    `TestRefusedResumeIsStillDisconnected`.
- The session limit (`createSession`) holds only because the check and the Create share
  `launchSlot` and count users from a live `List`, not the informer.
  - An orphaned Session from a failed launch would lock every other user out.
  - It is per process: running more than one moonlight-proxy replica breaks it.
  - Tests: `TestLaunchConcurrentUsersRespectLimit` in `pkg/moonlight/launch_test.go`.
  - Work under the slot is bounded by `launchSlotTimeout` and by the launch's own deadline:
    slot queue + slot work + readiness wait all share one `LaunchTimeout` budget.
  - Sessions carry `direwolf/launch-id`; a failed launch (even a failed Create) deletes by it.
    A failed Create is cleaned up under the slot; a failed wait queues its launch-id, answers,
    and the next slot holder (or a background drainer) deletes it before counting.
  - A drain shares its caller's deadline and requeues what it didn't finish; never detach it
    inside `createSession`, or stalled cleanups eat the next launch's budget.
- `RESTServerOptions.BusyCheck` is the hook for anything besides Sessions that holds the host
  (the Library pod, via `LibraryBusyCheck`). A check error fails the launch closed.
  - It runs again after the Create and backs the Session out if busy (see `library.md`).
- The pairing page needs BOTH the peer-address check and the proxy secret; never drop either.
  - Host-networked, the outpost's traffic arrives SNATed to its node's IP, so the address check
    alone trusts every pod on that node to assert any username (XERK-1342).
  - An empty `ProxySecret` refuses every request; `--pin-port` without the secret file is fatal.
  - Tests: `TestPinPageRejects`, `TestPinPageWithoutProxySecretRefusesEverything` in
    `pkg/moonlight/pinpage_test.go`.
- `/launch` rejects a mode outside 1..16384 (width/height) / 1..1000 (fps) with 400 before any
  Session exists (`parseMode`): Wolf's AddSession refuses it from XERK-2042, so the Session would
  never start while the client was told it had. Keep the bounds equal to Wolf's.
  Tests: `TestLaunchRejectsInvalidMode`, `TestLaunchAcceptsModeBounds`.
- `/launch` and `/resume` refuse a malformed `rikey`/`rikeyid` (`validStreamKeys`): Wolf's `sessions/add`
  answers 400 to anything but a 32-hex key and a decimal IV, and the operator retries that until the
  launch times out (~90 s, holding a pod and a GPU claim). Keep both checks in step with Wolf's.
  - Tests: `pkg/moonlight/rest_test.go` "TestValidStreamKeys", "TestLaunchAndResumeRefuseMalformedKeys".
- Encrypted RTSP (Sunshine's `rtspenc://`, XERK-2118): a client sending `corever>=1` on /launch or
  /resume sets `spec.config.encryptedRTSP`, and the operator asks Wolf for it (`rtsp_encrypted`).
  - `status.streamURL`'s scheme comes only from Wolf: its sessions/add reply, then its session
    listing. Never from spec: an older Wolf ignores the request and speaks plaintext, while an
    encrypting Wolf refuses plaintext RTSP, so a wrong scheme fails the stream either way.
  - Tests: `TestLaunchRecordsEncryptedRTSPSupport`, `TestResumeReattachesRunningSession`,
    `TestReconcileActiveStreamsEncryptedRTSPFollowsWolf`.
- mDNS (`pkg/moonlight/mdns.go`, `--mdns`, XERK-2144) is a hand-rolled IPv4 responder.
  - zeroconf libraries failed QA: libp2p/zeroconf never answers the host's A query (moonlight-qt
    then never resolves it), and it and brutella/dnssd reply once per question to any source.
  - A reply carries only the receiving link's addresses; a fixed IP list sends pod-network
    addresses to the LAN. Tests: `TestMDNSReplyCarriesOnlyReceivingLinkAddresses`.
  - Off-link sources get nothing; a query gets one bounded reply (`TestMDNSReplyIsBoundedPerQuery`).
  - `--mdns-address` (a LoadBalancer IP in front of the proxy) replaces the link's addresses with
    that one, as host `direwolf.local`, never the node's name; links whose subnet lacks it are not
    joined. Tests: `TestMDNSReplyCarriesOnlyAdvertisedAddress`.
  - IPv4 only: the proxy refuses non-IPv4 streams, so no AAAA may steer a client to IPv6.
  - It joins only links that have an IPv4 address: the kernel caps one socket's group joins
    (`igmp_max_memberships`, 20 on talos04), and talos04 has 30+ links, most pod veths.
  - A bind failure (another responder on 5353) only warns: adding the host by address still works.
  - `TestAdvertiseMDNSAnswersQueries` skips where 5353 is taken (e.g. avahi); run it in
    `unshare -rn` over a veth pair, with `lo` up (unicast replies to a local querier ride it).
    Don't name links `a`/`b`: `ip` reads them as keywords.
