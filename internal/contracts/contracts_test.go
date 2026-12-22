// Package contracts_test holds qits-stt-goservice to every platform contract check:
//   - TestOpenAPI: docs/openapi.yml against the registered routes
//   - TestRoles: the roles the document names against the running service
//   - TestGoldenMasters: golden-masters/ replayed against this service
//   - TestConsumerPacts: every deployed consumer pact against qits-stt-service
//   - TestOwnPacts: pacts/ for qits-idp-service and qits-certificates-service
//   - TestEveryCallHasAPact: the call guard, no outbound call without a pact
//   - TestEveryRecordedStateHasAHandler: provider-state coverage
//
// The speech engine is the recording stand-in (internal/testkit): the request runs the
// real route, staging and worker protocol, and the process at the far end of the pipe
// is /bin/sh answering a fixed transcript. No python, no PyPI, no model download.
package contracts_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"

	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-stt-goservice/internal/api"
	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	os.Exit(m.Run())
}

// The provider states this service answers for, and their params: what
// golden-masters/index.json records (ProviderStates in the Java service).
const (
	stateResidentEngine = "a resident speech engine"
	// contractClip is a silent 16-bit mono WAV, 16 kHz, 8 samples.
	contractClip = "UklGRjQAAABXQVZFZm10IBAAAAABAAEAgD4AAAB9AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA"
	// contractTranscript is what the contract engine answers every clip with.
	contractTranscript = "Open a ticket for the failing build."
)

// provider is the service as the contract checks reach it: the documented routes over
// real HTTP, the speech service on a home staged with the contract engine, and a fake
// idp whose admin bearer prepare adds to every request that carries none.
type providerRig struct {
	idp     *testkit.Idp
	url     string
	handler api.Handler
	engine  *testkit.Engine
	prepare func(*http.Request)
}

func start(t *testing.T) *providerRig {
	t.Helper()
	idp := testkit.NewIdp(t)
	engine := testkit.StageEngine(t, testkit.EngineOptions{Transcript: contractTranscript})
	worker := &speech.Worker{Home: engine.Home}
	t.Cleanup(worker.Stop)
	h := api.Handler{
		Speech: &speech.Service{
			Home:     engine.Home,
			Python:   engine.HostPython(),
			Executor: speech.ProcessExecutor{},
			Worker:   worker,
		},
		Validator: &auth.Validator{IdpURL: idp.URL},
		Probes:    &health.Registry{},
	}
	srv := httptest.NewServer(api.New(h))
	t.Cleanup(srv.Close)
	admin := testkit.Bearer(idp.Person(t, api.RoleAdmin))
	return &providerRig{idp: idp, url: srv.URL, handler: h, engine: engine, prepare: func(r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", admin)
		}
	}}
}

// states are the provider-state handlers, shared by the golden masters and the pact
// verification. A resident engine needs no set-up beyond the staged home: the engine
// is spawned by the first request, as in production.
func (p *providerRig) states() map[string]func() map[string]any {
	return map[string]func() map[string]any{
		stateResidentEngine: func() map[string]any {
			return map[string]any{"audioBase64": contractClip, "text": contractTranscript}
		},
	}
}

// setUp prepares a recorded state.
func (p *providerRig) setUp(t *testing.T, name string) map[string]any {
	t.Helper()
	fn, ok := p.states()[name]
	if !ok {
		t.Fatalf("unknown golden-master state %q", name)
	}
	return fn()
}

func TestOpenAPI(t *testing.T) {
	p := start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{
		Register: func(m contracts.Mux) { p.handler.RegisterDocumented(m) },
	})
}

func TestRoles(t *testing.T) {
	p := start(t)
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: p.url, Setup: p.setUp},
		Authorization: func(t *testing.T, roles ...string) string {
			return testkit.Bearer(p.idp.Person(t, roles...))
		},
	})
}

func TestGoldenMasters(t *testing.T) {
	p := start(t)
	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
		BaseURL: p.url,
		Prepare: p.prepare,
		Setup:   p.setUp,
	})
}

// No consumer pins a pact against qits-stt-service yet (the SPAs' speech-api.ts write
// none), so this verifies nothing today and skips, as the Java test's
// @IgnoreNoPactsToVerify did. It is where the first consumer's pact lands: the deployed
// pacts come from QITS_DEPLOYED_PACTS_DIR, else the qits CLI.
func TestConsumerPacts(t *testing.T) {
	const providerName = "qits-stt-service"
	p := start(t)
	deployed := os.Getenv(contracts.DeployedPactsDirEnv)
	if deployed == "" {
		if _, err := exec.LookPath("qits"); err != nil {
			t.Skipf("no %s and no qits CLI: no deployed pact to verify", contracts.DeployedPactsDirEnv)
		}
		deployed = contracts.FetchDeployedPacts(t, providerName)
	}
	handlers := models.StateHandlers{}
	for name, setup := range p.states() {
		handlers[name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				return nil, nil
			}
			return models.ProviderStateResponse(setup()), nil
		}
	}
	contracts.Verify(t, contracts.Options{
		Provider:         providerName,
		DeployedPactsDir: deployed,
		Request: provider.VerifyRequest{
			ProviderBaseURL: p.url,
			StateHandlers:   handlers,
			RequestFilter: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					p.prepare(r)
					next.ServeHTTP(w, r)
				})
			},
		},
	})
}

// Every state golden-masters/index.json records has its handler, so a consumer's pact
// written against the published golden masters never names a state this service cannot
// set up (ProviderStateCoverageTest).
func TestEveryRecordedStateHasAHandler(t *testing.T) {
	p := start(t)
	root := contracts.RepositoryRoot(".")
	raw, err := os.ReadFile(filepath.Join(root, "golden-masters", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name string `json:"name"`
		} `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	handlers := p.states()
	var recorded []string
	for _, s := range index.States {
		recorded = append(recorded, s.Name)
		if _, ok := handlers[s.Name]; !ok {
			t.Errorf("the recorded state %q has no handler", s.Name)
		}
	}
	if len(recorded) != len(handlers) {
		sort.Strings(recorded)
		t.Errorf("handlers for states nothing records: recorded %v, handled %d", recorded, len(handlers))
	}
}

// ownPacts are what this service asks as a consumer, all made by the platform library's
// own calls against the pact mock servers: the gate's idp calls (discovery and JWKS for
// the Validator, the client grant for the service's own bearer and a caller's Basic,
// token and session introspection) and the certificate fetch.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{
			Discover:          auth.PactDiscover,
			JWKS:              auth.PactJWKS,
			Mint:              auth.PactMint,
			Grant:             auth.PactGrant,
			IntrospectToken:   auth.PactIntrospectToken,
			IntrospectSession: auth.PactIntrospectSession,
		}),
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{
			Fetch: tlscert.PactFetch,
		}),
	}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
	})
}
