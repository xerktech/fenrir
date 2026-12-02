package moonlight

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"games-on-whales.github.io/direwolf/pkg/util"
)

// boundListeners binds n loopback ports and returns them with a listen func
// RESTServer uses to serve on them. Binding first, rather than probing a free
// port and closing it, keeps a parallel test from taking one in between.
func boundListeners(t *testing.T, n int) (ports []int, listen func(context.Context, string) (net.Listener, error)) {
	t.Helper()
	byAddr := map[string]net.Listener{}
	ports = make([]int, 0, n)
	for range n {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		addr, ok := l.Addr().(*net.TCPAddr)
		if !ok {
			t.Fatalf("unexpected addr %T", l.Addr())
		}
		ports = append(ports, addr.Port)
		byAddr[fmt.Sprintf(":%d", addr.Port)] = l
	}
	return ports, func(_ context.Context, addr string) (net.Listener, error) {
		if l, ok := byAddr[addr]; ok {
			return l, nil
		}
		return nil, fmt.Errorf("no test listener for %s", addr)
	}
}

func waitListening(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("port %d never started listening", port)
}

// A pair request waiting for its PIN must not keep Run from returning, nor
// keep the HTTPS listener (/launch) serving while the HTTP one drains.
func TestRunShutdownIsBoundedAndConcurrent(t *testing.T) {
	certPEM, keyPEM, err := util.GenerateEphemeralCert("ECC")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	ports, listen := boundListeners(t, 3)
	port, securePort, pinPort := ports[0], ports[1], ports[2]
	s := NewRESTServer(NewPairingManager(cert, nil), nil, nil, nil, nil, nil, nil, RESTServerOptions{
		Port:            port,
		SecurePort:      securePort,
		Cert:            cert,
		PinPage:         PinPageOptions{Port: pinPort},
		shutdownTimeout: 300 * time.Millisecond,
		listen:          listen,
	})

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()
	waitListening(t, port)
	waitListening(t, securePort)
	waitListening(t, pinPort)

	// Hold a phase 1 request open over HTTP; it blocks until a PIN arrives, so
	// the HTTP server's graceful shutdown can't complete.
	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/pair?uniqueid=x&salt=%x&clientcert=%x", port, make([]byte, 16), heldCertPEM(t)), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.manager.PendingPairings()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("HTTP pair request never became pending")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	cancel()

	// The other listeners must stop accepting promptly, not after HTTP drains.
	for _, p := range []int{securePort, pinPort} {
		for {
			c, err := (&net.Dialer{Timeout: 50 * time.Millisecond}).DialContext(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				break
			}
			c.Close()
			if time.Since(start) > 200*time.Millisecond {
				t.Fatalf("port %d still accepting while HTTP shutdown waits on a pair request", p)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its shutdown timeout")
	}
}

func heldCertPEM(t *testing.T) []byte {
	t.Helper()
	certPEM, _, err := util.GenerateEphemeralCert("ECC")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSpace(certPEM)
}

func TestRemoteIP(t *testing.T) {
	for _, tc := range []struct {
		remoteAddr, want string
		wantErr          bool
	}{
		{remoteAddr: "192.0.2.10:51234", want: "192.0.2.10"},
		{remoteAddr: "[2001:db8::1]:51234", want: "2001:db8::1"},
		{remoteAddr: "[::ffff:192.0.2.10]:51234", want: "192.0.2.10"},
		{remoteAddr: "[fe80::1%eth0]:51234", want: "fe80::1"},
		{remoteAddr: "", wantErr: true},
		{remoteAddr: "192.0.2.10", wantErr: true},
		{remoteAddr: "not-an-ip:1", wantErr: true},
	} {
		r := &http.Request{RemoteAddr: tc.remoteAddr}
		got, err := remoteIP(r)
		if tc.wantErr {
			if err == nil {
				t.Errorf("remoteIP(%q) = %q, want error", tc.remoteAddr, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("remoteIP(%q) = %q, %v; want %q", tc.remoteAddr, got, err, tc.want)
		}
	}
}

// A failed pairing step is HTTP 200 with its status in the XML, like every
// other reply: moonlight-qt shows a non-2xx status only as a transport error.
func TestFailedPairIsHTTP200(t *testing.T) {
	s := &RESTServer{}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/pair", http.NoBody)
	r.RemoteAddr = "192.0.2.7:51000"
	w := httptest.NewRecorder()
	s.pairHandler(w, r)
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `status_code="400"`) || !strings.Contains(body, "uniqueid required") {
		t.Errorf("pair = %d %s, want HTTP 200 with status 400", w.Code, body)
	}
}

// The handlers must take the client IP from remoteIP, not a ':' split that
// accepts any RemoteAddr: an unparseable one is refused before anything else.
func TestHandlersRejectUnparseableRemoteAddr(t *testing.T) {
	s := &RESTServer{}
	for name, h := range map[string]http.HandlerFunc{
		"launch": s.launchHandler,
		"pair":   s.pairHandler,
		"unpair": s.unpairHandler,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+name+"?uniqueid=x&appid=a&rikey=773448F67992470C5C62848D361E1025&rikeyid=1", nil)
		r.RemoteAddr = "[::1"
		w := httptest.NewRecorder()
		h(w, r)
		if body := w.Body.String(); !strings.Contains(body, "unparseable client address") {
			t.Errorf("%s: response %d %q does not reject the address", name, w.Code, body)
		}
	}
}

func TestValidStreamKeys(t *testing.T) {
	const key = "773448F67992470C5C62848D361E1025"
	for _, ok := range [][2]string{{key, "1311662065"}, {strings.ToLower(key), "-1"}, {key, "4294967295"}, {key, "9223372036854775807"}} {
		if err := validStreamKeys(ok[0], ok[1]); err != nil {
			t.Errorf("validStreamKeys(%q, %q) = %v, want nil", ok[0], ok[1], err)
		}
	}
	// What Wolf's sessions/add refuses with a 400 (the operator would retry it until the launch times out)
	for _, bad := range [][2]string{
		{"00", "1"}, {key + "00", "1"}, {key[:31] + "Z", "1"},
		{key, "abc"}, {key, "+5"}, {key, " 5"}, {key, "1e3"}, {key, "1.5"}, {key, "0x10"}, {key, "9223372036854775808"},
	} {
		if err := validStreamKeys(bad[0], bad[1]); err == nil {
			t.Errorf("validStreamKeys(%q, %q) = nil, want an error", bad[0], bad[1])
		}
	}
}

func TestLaunchAndResumeRefuseMalformedKeys(t *testing.T) {
	srv := &RESTServer{}
	for _, path := range []string{"/launch?appid=1&rikey=00&rikeyid=1", "/resume?rikey=773448F67992470C5C62848D361E1025&rikeyid=abc"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		if strings.HasPrefix(path, "/launch") {
			srv.launchHandler(w, r)
		} else {
			srv.resumeHandler(w, r)
		}
		if !strings.Contains(w.Body.String(), `status_code="400"`) {
			t.Errorf("%s: response = %d %s, want status 400", path, w.Code, w.Body.String())
		}
	}
}
