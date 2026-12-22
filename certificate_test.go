package main

import (
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

// MemoryCertificateTest (certificate_reload: memory): the service starts from the
// deployer's files alone, takes a new certificate from qits-certificates and serves it
// on the next handshake with no restart, ignores one that covers nothing it lacks, and
// never serves a pair whose key is not the leaf's.

// otherName is a name the service serves that the deployer's certificate does not cover.
const otherName = "stt." + domain

// fakeCertificates is qits-certificates' API A1. It answers only a bearer the idp
// issued to the service's own client; while down it drops every connection.
type fakeCertificates struct {
	idp      *testkit.Idp
	mu       sync.Mutex
	down     bool
	current  *pair
	serial   string
	answered int
}

func (f *fakeCertificates) set(down bool, p *pair, serial string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.current, f.serial, f.answered = down, p, serial, 0
}

func (f *fakeCertificates) answers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answered
}

func (f *fakeCertificates) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	if r.URL.Path != "/certificates/api/public-certificate" || !f.idp.Own(r.Header.Get("Authorization")) {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	if f.current == nil {
		http.Error(w, "no certificate yet", http.StatusServiceUnavailable)
		return
	}
	f.answered++
	if r.Header.Get("If-None-Match") == `"`+f.serial+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "public", "serial": f.serial,
		"certificate": f.current.chain, "chain": f.current.chain, "key": f.current.key})
}

// withCertificates mounts the deployer's certificate (serial 1, *.qits.<domain>) and
// points the holder at a fake qits-certificates that is down.
func withCertificates(t *testing.T) *fakeCertificates {
	t.Helper()
	idp, _ := environment(t, testkit.EngineOptions{})
	withCertificateFiles(t, 1, servedHost, "*.qits."+domain)
	fake := &fakeCertificates{idp: idp, down: true}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	for k, v := range map[string]string{
		tlscert.EnvServedHosts:  servedHost + "," + otherName,
		tlscert.EnvURL:          srv.URL + "/certificates/api/public-certificate",
		tlscert.EnvAllowedHosts: srv.URL,
		"QITS_TRUST_ANCHORS":    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
	} {
		t.Setenv(k, v)
	}
	return fake
}

// servedSerial opens a new connection and returns the serial the TLS listener presents.
func servedSerial(t *testing.T, secure string) int64 {
	t.Helper()
	conn, err := tls.Dial("tcp", strings.TrimPrefix(secure, "https://"), &tls.Config{InsecureSkipVerify: true, ServerName: servedHost})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

func TestANewCertificateIsServedWithoutARestart(t *testing.T) {
	fake := withCertificates(t)
	a := serve(t)

	// qits-certificates out of reach: the deployer's files are enough, and the service
	// is ready.
	if got := servedSerial(t, a.secure); got != 1 {
		t.Fatalf("at start: serial %d", got)
	}
	if r := call(t, "GET", a.plain+"/stt/q/health/ready", ""); r.status != 200 || !strings.Contains(r.body, "public-certificate") {
		t.Errorf("readiness: %d %s", r.status, r.body)
	}
	// A certificate that covers a served name the held one lacks is taken, and the next
	// handshake gets it.
	wider := issue(t, 3, 90, servedHost, "*.qits."+domain, otherName)
	fake.set(false, &wider, "3")
	waitFor(t, "the new certificate on a new handshake", func() bool { return servedSerial(t, a.secure) == 3 })
	// It acknowledges the swap: one more fetch, answered 304.
	waitFor(t, "the acknowledgement", func() bool { return fake.answers() >= 2 })
}

func TestACoveredCertificateIsIgnored(t *testing.T) {
	fake := withCertificates(t)
	later := issue(t, 2, 90, servedHost, "*.qits."+domain)
	fake.set(false, &later, "2")
	a := serve(t)

	waitFor(t, "the fetch at start", func() bool { return fake.answers() >= 1 })
	// It ends later, but covers no served name the held one lacks.
	for range 10 {
		if got := servedSerial(t, a.secure); got != 1 {
			t.Fatalf("a covered certificate was taken: serial %d", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestABrokenPairIsRefused(t *testing.T) {
	fake := withCertificates(t)
	good := issue(t, 4, 90, servedHost, "*.qits."+domain, otherName)
	broken := pair{chain: good.chain, key: issue(t, 5, 90, otherName).key}
	fake.set(false, &broken, "4")
	a := serve(t)

	waitFor(t, "the fetch at start", func() bool { return fake.answers() >= 1 })
	for range 10 {
		if got := servedSerial(t, a.secure); got != 1 {
			t.Fatalf("an invalid pair was taken: serial %d", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
