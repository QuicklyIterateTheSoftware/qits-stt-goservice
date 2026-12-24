// Package testkit is what qits-stt-goservice's tests stand on: a fake qits-idp that
// signs real bearers, the recording speech-engine stand-ins a speech home is staged
// with, and WAV clips. Nothing here creates a venv, runs pip or downloads a model.
package testkit

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The fake idp's own service client: the one the service under test is configured
// with (QITS_RESOURCE_IDP_CLIENT_ID / _SECRET).
const (
	ClientID     = "dev-qits-stt-goservice"
	ClientSecret = "test-secret"
	// Subject is the person every person token names.
	Subject = "alice"
	// LiveSession is the qits-session cookie value the fake idp knows.
	LiveSession = "live-session-cookie"
)

// Idp is a fake qits-idp: discovery, JWKS, client credentials (the service's own
// client and a caller's), token introspection and session introspection.
type Idp struct {
	URL string

	key     *rsa.PrivateKey
	foreign *rsa.PrivateKey

	mu       sync.Mutex
	opaque   map[string]string // qits_tok_ -> JWT
	sessions map[string][]string
	calls    map[string]int
	issued   map[string]bool
}

// NewIdp starts a fake idp for t.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{
		key: key, foreign: foreign,
		opaque:   map[string]string{},
		sessions: map[string][]string{LiveSession: {"qits:user"}},
		calls:    map[string]int{},
		issued:   map[string]bool{},
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.URL = srv.URL + "/idp"

	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		idp.count("discovery")
		writeJSON(w, map[string]string{
			"issuer":         idp.URL,
			"jwks_uri":       idp.URL + "/jwks",
			"token_endpoint": idp.URL + "/token",
		})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, _ *http.Request) {
		idp.count("jwks")
		writeJSON(w, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		idp.count("token")
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		id, secret, ok := r.BasicAuth()
		if form.Get("grant_type") != "client_credentials" || !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if id != ClientID || secret != ClientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		own := idp.mint(t, idp.key, auth.Audience, []string{auth.RoleSystem, "clients/" + ClientID}, map[string]any{"sub": ClientID})
		idp.mu.Lock()
		idp.issued[own] = true
		idp.mu.Unlock()
		writeJSON(w, map[string]any{
			"access_token": own,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.count("introspect-token")
		if !idp.ownClient(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		idp.mu.Lock()
		token, ok := idp.opaque[body.Token]
		idp.mu.Unlock()
		if !ok {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"accessToken": token, "expiresIn": 3600})
	})
	mux.HandleFunc("POST /idp/api/sessions/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.count("introspect-session")
		if !idp.ownClient(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		idp.mu.Lock()
		roles, ok := idp.sessions[body.Token]
		idp.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{
			"userId": "u-1", "username": Subject, "roles": roles,
			"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
		})
	})
	return idp
}

// Person signs a person's bearer holding roles, as qits-idp mints one.
func (i *Idp) Person(t testing.TB, roles ...string) string {
	t.Helper()
	return i.mint(t, i.key, auth.Audience, roles, nil)
}

// Mint signs a bearer with roles and claim overrides.
func (i *Idp) Mint(t testing.TB, roles []string, claims map[string]any) string {
	t.Helper()
	return i.mint(t, i.key, auth.Audience, roles, claims)
}

// ForAudience signs a person's bearer for another audience than qits-platform.
func (i *Idp) ForAudience(t testing.TB, audience string, roles ...string) string {
	t.Helper()
	return i.mint(t, i.key, audience, roles, nil)
}

// Foreign signs a well-formed person's bearer with a key this idp never published.
func (i *Idp) Foreign(t testing.TB, roles ...string) string {
	t.Helper()
	return i.mint(t, i.foreign, auth.Audience, roles, nil)
}

// Commission makes opaque a qits_tok_ token that introspects to a bearer with roles.
func (i *Idp) Commission(t testing.TB, opaque string, roles ...string) {
	t.Helper()
	jwtStr := i.mint(t, i.key, auth.Audience, roles, map[string]any{"sub": "the-desk", "credential_type": "token"})
	i.mu.Lock()
	i.opaque[opaque] = jwtStr
	i.mu.Unlock()
}

// Own reports whether bearer is one the idp issued to the service's own client.
func (i *Idp) Own(bearer string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.issued[strings.TrimPrefix(bearer, "Bearer ")]
}

// Calls is how often the idp answered kind ("discovery", "jwks", "token",
// "introspect-token", "introspect-session").
func (i *Idp) Calls(kind string) int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.calls[kind]
}

func (i *Idp) count(kind string) {
	i.mu.Lock()
	i.calls[kind]++
	i.mu.Unlock()
}

func (i *Idp) ownClient(r *http.Request) bool {
	id, secret, ok := r.BasicAuth()
	return ok && id == ClientID && secret == ClientSecret
}

func (i *Idp) mint(t testing.TB, key *rsa.PrivateKey, audience string, roles []string, claims map[string]any) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss":    i.URL,
		"aud":    audience,
		"sub":    Subject,
		"exp":    time.Now().Add(time.Hour).Unix(),
		"iat":    time.Now().Unix(),
		"groups": roles,
	}
	for k, v := range claims {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Bearer is the Authorization value of a token.
func Bearer(token string) string { return "Bearer " + strings.TrimSpace(token) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
