package main

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

// IngressCallersTest: every caller the direct ingress meets, on plain 8080 and on TLS
// 443 alike, against the service as main runs it.

const route = "/stt/api/transcriptions"

var notBase64Body = clipBody("!!!")

// gated runs the service with the deployer's certificate and returns the idp and
// both base URLs.
func gated(t *testing.T) (*testkit.Idp, *testkit.Engine, []string) {
	t.Helper()
	idp, engine := environment(t, testkit.EngineOptions{})
	withCertificateFiles(t, 1, servedHost, "*.qits."+domain)
	a := serve(t)
	if a.secure == "" {
		t.Fatal("no TLS listener")
	}
	return idp, engine, []string{a.plain, a.secure}
}

func TestAPageUnderTheDomainTranscribesWithAPersonsJWT(t *testing.T) {
	idp, _, ports := gated(t)
	for _, base := range ports {
		preflight := call(t, http.MethodOptions, base+route, "",
			"Origin", landing,
			"Access-Control-Request-Method", "POST",
			"Access-Control-Request-Headers", "authorization,content-type")
		if preflight.status != http.StatusNoContent || preflight.header.Get("Access-Control-Allow-Origin") != landing {
			t.Fatalf("%s: preflight %d %v", base, preflight.status, preflight.header)
		}
		r := call(t, http.MethodPost, base+route, notBase64Body,
			"Authorization", testkit.Bearer(idp.Person(t, "qits:admin")),
			"Content-Type", "application/json",
			"Origin", landing)
		if r.status != http.StatusBadRequest || !strings.Contains(r.body, "audioBase64 is not valid base64") {
			t.Fatalf("%s: %d %s", base, r.status, r.body)
		}
		if r.header.Get("Access-Control-Allow-Origin") != landing {
			t.Fatalf("%s: no CORS on the answer: %v", base, r.header)
		}
	}
}

func TestAPageFromAnotherOriginGetsNoCORS(t *testing.T) {
	_, _, ports := gated(t)
	for _, base := range ports {
		preflight := call(t, http.MethodOptions, base+route, "",
			"Origin", "https://evil.example.org",
			"Access-Control-Request-Method", "POST")
		if preflight.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s: a foreign origin was allowed", base)
		}
	}
}

func TestACommissionedTokenIsIntrospectedAndJudgedByItsRoles(t *testing.T) {
	idp, _, ports := gated(t)
	idp.Commission(t, "qits_tok_desk-0001", "qits:desk")
	idp.Commission(t, "qits_tok_reader-0001", "qits:reader")
	for _, base := range ports {
		r := call(t, http.MethodPost, base+route, notBase64Body,
			"Authorization", "Bearer qits_tok_desk-0001", "Content-Type", "application/json")
		if r.status != http.StatusBadRequest {
			t.Fatalf("%s: desk token: %d %s", base, r.status, r.body)
		}
		r = call(t, http.MethodPost, base+route, notBase64Body,
			"Authorization", "Bearer qits_tok_reader-0001", "Content-Type", "application/json")
		if r.status != http.StatusForbidden {
			t.Fatalf("%s: reader token: %d %s", base, r.status, r.body)
		}
		r = call(t, http.MethodPost, base+route, notBase64Body,
			"Authorization", "Bearer qits_tok_unknown", "Content-Type", "application/json")
		if r.status != http.StatusUnauthorized {
			t.Fatalf("%s: unknown token: %d %s", base, r.status, r.body)
		}
	}
	if idp.Calls("introspect-token") == 0 {
		t.Fatal("the tokens were never introspected")
	}
}

// The Java service answered a qits:system bearer 403 here; the Go platform library
// admits qits:system on every role check (owner ruling qits-3092), so the service's
// own kind of caller passes the route and fails on the decode.
func TestAServiceBearerPassesTheGateAndTheRoute(t *testing.T) {
	idp, _, ports := gated(t)
	for _, base := range ports {
		r := call(t, http.MethodPost, base+route, notBase64Body,
			"Authorization", testkit.Bearer(idp.Person(t, auth.RoleSystem)), "Content-Type", "application/json")
		if r.status != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", base, r.status, r.body)
		}
	}
}

func TestALargeBodyPassesTheGate(t *testing.T) {
	idp, _, ports := gated(t)
	body := clipBody(strings.Repeat("!", 4*1024*1024))
	for _, base := range ports {
		r := call(t, http.MethodPost, base+route, body,
			"Authorization", testkit.Bearer(idp.Person(t, "qits:admin")), "Content-Type", "application/json")
		if r.status != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", base, r.status, r.body)
		}
	}
}

func TestASignedInBrowserReadsSwaggerWithItsCookie(t *testing.T) {
	idp, _, ports := gated(t)
	cookie := auth.DefaultSessionCookie + "=" + testkit.LiveSession
	for _, base := range ports {
		for _, path := range []string{"/stt/q/openapi", "/stt/q/swagger-ui/", "/stt/q/swagger-ui/swagger-ui.css"} {
			if r := call(t, http.MethodGet, base+path, "", "Cookie", cookie); r.status != http.StatusOK {
				t.Fatalf("%s%s: %d %s", base, path, r.status, r.body)
			}
		}
		if r := call(t, http.MethodGet, base+"/stt/q/swagger-ui", "", "Cookie", cookie); r.status != http.StatusFound {
			t.Fatalf("%s: swagger-ui without the slash: %d", base, r.status)
		}
		// The API is no session path: a page sends a bearer there.
		if r := call(t, http.MethodPost, base+route, notBase64Body, "Cookie", cookie, "Content-Type", "application/json"); r.status != http.StatusUnauthorized {
			t.Fatalf("%s: the cookie opened the API: %d", base, r.status)
		}
	}
	if idp.Calls("introspect-session") == 0 {
		t.Fatal("the session was never introspected")
	}
}

func TestOnlyHealthIsAnonymous(t *testing.T) {
	_, _, ports := gated(t)
	for _, base := range ports {
		for _, path := range []string{"/stt/q/health/ready", "/stt/q/health/live", "/stt/q/health"} {
			if r := call(t, http.MethodGet, base+path, ""); r.status != http.StatusOK {
				t.Fatalf("%s%s: %d", base, path, r.status)
			}
		}
		refused := call(t, http.MethodPost, base+route, notBase64Body, "Content-Type", "application/json")
		if refused.status != http.StatusUnauthorized || !strings.HasPrefix(refused.header.Get("WWW-Authenticate"), "Bearer") {
			t.Fatalf("%s: %d %v", base, refused.status, refused.header)
		}
		for _, path := range []string{"/stt/q/openapi", "/stt/q/swagger-ui/"} {
			if r := call(t, http.MethodGet, base+path, ""); r.status != http.StatusUnauthorized {
				t.Fatalf("%s%s: %d", base, path, r.status)
			}
		}
	}
}

// ForwardedHeadersIgnoredTest, through the whole gate: identity headers are no credential.
func TestForwardedIdentityHeadersAreNoCredential(t *testing.T) {
	_, engine, ports := gated(t)
	before := engine.Mark()
	for _, base := range ports {
		r := call(t, http.MethodPost, base+route, clipBody(testkit.Clip()),
			"X-Qits-User", "alice", "X-Qits-Roles", "qits:admin", "Content-Type", "application/json")
		if r.status != http.StatusUnauthorized {
			t.Fatalf("%s: %d", base, r.status)
		}
	}
	if calls := engine.CallsSince(before); len(calls) != 0 {
		t.Fatalf("a refused request reached the engine: %v", calls)
	}
}

func TestAmbiguousPathsAreRefused(t *testing.T) {
	idp, _, ports := gated(t)
	for _, base := range ports {
		for _, path := range []string{"/stt/q/health/../../api/transcriptions", "/stt/api%2ftranscriptions", "/stt/q/health/%2e%2e/x"} {
			r := call(t, http.MethodPost, base+path, notBase64Body,
				"Authorization", testkit.Bearer(idp.Person(t, "qits:admin")), "Content-Type", "application/json")
			if r.status != http.StatusBadRequest || strings.Contains(r.body, "base64") {
				t.Fatalf("%s%s: %d %s", base, path, r.status, r.body)
			}
		}
	}
}

func TestATLSRequestForAnotherNameIs421(t *testing.T) {
	_, _, ports := gated(t)
	if r := callHost(t, "other.qits.example.test", http.MethodGet, ports[1]+"/stt/q/health/ready", ""); r.status != http.StatusMisdirectedRequest {
		t.Fatalf("%d", r.status)
	}
}
