package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

// domain is the platform domain of every run here; servedHost the service's own name.
const (
	domain     = "example.test"
	servedHost = "stt.qits." + domain
	landing    = "https://qits." + domain
	// unreachable is an https URL nothing answers on: every background fetch fails fast.
	unreachable = "https://127.0.0.1:1"
)

func TestMain(m *testing.M) {
	// No grace period between a cancelled run and its listeners closing.
	shutdownDelay = -1
	os.Exit(m.Run())
}

// environment sets the deployer's environment for a run that needs nothing outside
// the test: a fake idp, loopback listeners, no certificate, and a speech home staged
// with the recording stand-ins (no venv is created, no pip runs, no model loads).
func environment(t *testing.T, o testkit.EngineOptions) (*testkit.Idp, *testkit.Engine) {
	t.Helper()
	idp := testkit.NewIdp(t)
	engine := testkit.StageEngine(t, o)
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     domain,
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     testkit.ClientID,
		"QITS_RESOURCE_IDP_CLIENT_SECRET": testkit.ClientSecret,
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_HTTPS_ADDR":                 "127.0.0.1:0",
		"QITS_INGRESS_TLS_ENABLED":        "true",
		"QITS_INGRESS_CORS_ENABLED":       "true",
		"QITS_SPEECH_HOME":                engine.Home,
		"QITS_SPEECH_PYTHON":              engine.HostPython(),
		"QITS_SPEECH_WARMUP_ON_START":     "false",
		"QITS_TELEMETRY_ENDPOINT":         "http://127.0.0.1:1/observability/api/otel",
		tlscert.EnvURL:                    unreachable + "/certificates/api/public-certificate",
		tlscert.EnvCertFile:               "",
		tlscert.EnvKeyFile:                "",
		tlscert.EnvServedHosts:            "",
	} {
		t.Setenv(k, v)
	}
	// The model cache is the speech home's own (<home>/huggingface), whatever the host has.
	t.Setenv("HF_HOME", "")
	os.Unsetenv("HF_HOME")
	return idp, engine
}

// withCertificateFiles mounts the deployer's certificate for the served names, as
// the deployer does with tls: wildcard.
func withCertificateFiles(t *testing.T, serial int64, names ...string) {
	t.Helper()
	held := issue(t, serial, 60, names...)
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(crt, []byte(held.chain), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte(held.key), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tlscert.EnvCertFile, crt)
	t.Setenv(tlscert.EnvKeyFile, key)
	t.Setenv(tlscert.EnvServedHosts, servedHost)
}

type addrs struct{ plain, secure string }

// serve runs the service as main does until the test ends and returns its base URLs
// (secure is "" without a certificate).
func serve(t *testing.T) addrs {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bound := make(chan [2]net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { bound <- [2]net.Addr{p, s} }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run ended with %v", err)
			}
		case <-time.After(time.Minute):
			t.Error("run did not stop")
		}
	})
	select {
	case a := <-bound:
		out := addrs{plain: "http://" + a[0].String()}
		if a[1] != nil {
			out.secure = "https://" + a[1].String()
		}
		return out
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("run did not start")
	}
	return addrs{}
}

// runErr runs the service and returns why it would not start.
func runErr(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := run(ctx, func(net.Addr, net.Addr) { cancel() })
	if err == nil {
		t.Fatal("run started")
	}
	return err
}

type reply struct {
	status int
	header http.Header
	body   string
}

// call sends one request. headers are name/value pairs; host, when set, is the Host
// (and, over TLS, the SNI) the request names.
func call(t *testing.T, method, url, body string, headers ...string) reply {
	t.Helper()
	return callHost(t, servedHost, method, url, body, headers...)
}

func callHost(t *testing.T, host, method, url, body string, headers ...string) reply {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(url, "https://") {
		req.Host = host
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host}},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, string(raw)}
}

func clipBody(audio string) string { return `{"audioBase64":"` + audio + `"}` }

type pair struct{ chain, key string }

// issue makes a self-signed certificate for names that ends after days.
func issue(t *testing.T, serial int64, days int, names ...string) pair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Duration(days) * 24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	return pair{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

func TestRunServesAndStops(t *testing.T) {
	environment(t, testkit.EngineOptions{})
	t.Setenv("QITS_INGRESS_TLS_ENABLED", "false")
	a := serve(t)
	if a.secure != "" {
		t.Fatal("a TLS listener without ingress TLS")
	}
	if r := call(t, "GET", a.plain+"/stt/q/health/ready", ""); r.status != 200 || !strings.Contains(r.body, `"status":"UP"`) {
		t.Fatalf("ready: %d %s", r.status, r.body)
	}
	if r := call(t, "GET", a.plain+"/stt/q/health/live", ""); r.status != 200 {
		t.Fatalf("live: %d", r.status)
	}
}

func TestWithoutCertificateFilesThereIsNoTLSListener(t *testing.T) {
	environment(t, testkit.EngineOptions{})
	if a := serve(t); a.secure != "" {
		t.Fatal("a TLS listener without the deployer's certificate")
	}
}

func TestRunRefusesToStart(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T)
		want  string
	}{
		{"missing configuration", func(t *testing.T) { t.Setenv("QITS_DOMAIN", "") }, "missing required environment variables"},
		{"no client", func(t *testing.T) { t.Setenv("QITS_RESOURCE_IDP_CLIENT_ID", "") }, "QITS_RESOURCE_IDP_CLIENT_ID"},
		{"bad warmup flag", func(t *testing.T) { t.Setenv("QITS_SPEECH_WARMUP_ON_START", "soon") }, "QITS_SPEECH_WARMUP_ON_START"},
		{"half a certificate pair", func(t *testing.T) {
			withCertificateFiles(t, 1, servedHost)
			t.Setenv(tlscert.EnvKeyFile, "")
		}, "half a certificate pair"},
		{"plain port cannot bind", func(t *testing.T) { t.Setenv("QITS_HTTP_ADDR", "127.0.0.1:-1") }, "invalid port"},
		{"TLS port cannot bind", func(t *testing.T) {
			withCertificateFiles(t, 1, servedHost)
			t.Setenv("QITS_HTTPS_ADDR", "127.0.0.1:-1")
		}, "invalid port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			environment(t, testkit.EngineOptions{})
			c.setup(t)
			if err := runErr(t); !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestMainStopsCleanlyOnSIGTERM(t *testing.T) {
	environment(t, testkit.EngineOptions{})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := logOutput
	logOutput = w
	t.Cleanup(func() { logOutput = saved })

	listening := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(r)
		seen := false
		for sc.Scan() {
			if !seen && strings.Contains(sc.Text(), "qits-stt-goservice listening") {
				seen = true
				close(listening)
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()
	select {
	case <-listening:
	case <-done:
		t.Fatal("main returned before it listened")
	case <-time.After(20 * time.Second):
		t.Fatal("main never listened")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("main did not stop on SIGTERM")
	}
	logOutput = saved
	w.Close()
}

func TestFanoutHandlerWritesEveryEnabledHandler(t *testing.T) {
	var a, b bytes.Buffer
	h := fanoutHandler{handlers: []slog.Handler{
		slog.NewTextHandler(&a, &slog.HandlerOptions{Level: slog.LevelInfo}),
		slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelWarn}),
	}}
	log := slog.New(h).With("svc", "stt").WithGroup("g")
	log.Info("only a")
	log.Warn("both")
	if !strings.Contains(a.String(), "only a") || !strings.Contains(a.String(), "both") || !strings.Contains(a.String(), "svc=stt") {
		t.Fatalf("a: %s", a.String())
	}
	if strings.Contains(b.String(), "only a") || !strings.Contains(b.String(), "both") {
		t.Fatalf("b: %s", b.String())
	}
}

func TestNewLoggerWritesText(t *testing.T) {
	var out bytes.Buffer
	newLogger(Publisher, false, &out).Info("hello", "k", "v")
	if !strings.Contains(out.String(), "msg=hello") || !strings.Contains(out.String(), "k=v") {
		t.Fatalf("%s", out.String())
	}
	out.Reset()
	newLogger(Publisher, true, &out).Debug("quiet")
	newLogger(Publisher, true, &out).Info("loud")
	if strings.Contains(out.String(), "quiet") || !strings.Contains(out.String(), "loud") {
		t.Fatalf("%s", out.String())
	}
}
