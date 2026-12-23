package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-stt-goservice/internal/apigen"
	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

const notBase64 = "!!! not base64 !!!"

// fakeSpeech records the decoded clips and plays back a canned answer.
type fakeSpeech struct {
	mu    sync.Mutex
	clips [][]byte
	text  string
	err   error
}

func (f *fakeSpeech) Transcribe(wav []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clips = append(f.clips, wav)
	return f.text, f.err
}

type rig struct {
	idp    *testkit.Idp
	speech *fakeSpeech
	srv    *httptest.Server
}

func newRig(t *testing.T) *rig {
	t.Helper()
	idp := testkit.NewIdp(t)
	s := &fakeSpeech{text: "hello world"}
	h := New(Handler{Speech: s, Validator: &auth.Validator{IdpURL: idp.URL}, Probes: &health.Registry{}})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &rig{idp: idp, speech: s, srv: srv}
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(a.body, &m); err != nil {
		t.Fatalf("body %q is no JSON object: %v", a.body, err)
	}
	return m
}

func (r *rig) post(t *testing.T, token, contentType, body string) answer {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+TranscriptionsPath, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", testkit.Bearer(token))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, raw}
}

func (r *rig) admin(t *testing.T) string { return r.idp.Person(t, RoleAdmin) }

func requestBody(audio string) string {
	raw, _ := json.Marshal(map[string]string{"audioBase64": audio})
	return string(raw)
}

// SpeechControllerTest.

func TestMissingAudioIsRejected(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for name, body := range map[string]string{
		"null":         `{"audioBase64": null}`,
		"missing":      `{}`,
		"empty":        `{"audioBase64": ""}`,
		"blank":        `{"audioBase64": "  \t\n "}`,
		"no body":      ``,
		"a null body":  `null`,
		"other fields": `{"audio": "AAAA"}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := r.post(t, token, "application/json", body)
			if a.status != http.StatusBadRequest {
				t.Fatalf("status %d (%s)", a.status, a.body)
			}
			var v apigen.Violation
			if err := json.Unmarshal(a.body, &v); err != nil {
				t.Fatal(err)
			}
			want := apigen.Violation{Title: "Constraint Violation", Status: 400, Violations: []apigen.ViolationEntry{{
				Field: "transcribe.request.audioBase64", Message: "must not be blank",
			}}}
			if v.Title != want.Title || v.Status != want.Status || len(v.Violations) != 1 || v.Violations[0] != want.Violations[0] {
				t.Fatalf("violation %+v", v)
			}
			if ct := a.header.Get("Content-Type"); ct != "application/json" {
				t.Fatalf("content type %q", ct)
			}
		})
	}
	if len(r.speech.clips) != 0 {
		t.Fatal("a refused request reached the speech service")
	}
}

func TestInvalidBase64IsRejected(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for name, audio := range map[string]string{
		"punctuation":    notBase64,
		"url alphabet":   "AA-_",
		"a line break":   "AAAA\nAAAA",
		"a CR":           "AAAA\rAAAA",
		"a lone char":    "AAAAA",
		"bad padding":    "AA=A",
		"inner space":    "AA AA",
		"padding beyond": "AAAA====",
	} {
		t.Run(name, func(t *testing.T) {
			a := r.post(t, token, "application/json", requestBody(audio))
			if a.status != http.StatusBadRequest || a.json(t)["message"] != "audioBase64 is not valid base64" {
				t.Fatalf("%d %s", a.status, a.body)
			}
		})
	}
	if len(r.speech.clips) != 0 {
		t.Fatal("an undecodable clip reached the speech service")
	}
}

// java.util.Base64's basic decoder: padding is optional.
func TestPaddedAndUnpaddedBase64AreBothRead(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for _, audio := range []string{"AQID", "AQI=", "AQI", "AQ==", "AQ"} {
		if a := r.post(t, token, "application/json", requestBody(audio)); a.status != http.StatusOK {
			t.Fatalf("%s: %d %s", audio, a.status, a.body)
		}
	}
	want := [][]byte{{1, 2, 3}, {1, 2}, {1, 2}, {1}, {1}}
	for i, clip := range r.speech.clips {
		if !bytes.Equal(clip, want[i]) {
			t.Fatalf("clip %d: %v, want %v", i, clip, want[i])
		}
	}
}

func TestAClipIsTranscribed(t *testing.T) {
	r := newRig(t)
	wav := testkit.WAV(16_000, 100)
	a := r.post(t, r.admin(t), "application/json; charset=UTF-8",
		`{"audioBase64": "`+base64.StdEncoding.EncodeToString(wav)+`", "language": "ignored"}`)
	if a.status != http.StatusOK {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if string(a.body) != `{"text":"hello world"}` {
		t.Fatalf("body %s", a.body)
	}
	if a.header.Get("Content-Type") != "application/json" {
		t.Fatalf("content type %q", a.header.Get("Content-Type"))
	}
	if len(r.speech.clips) != 1 || !bytes.Equal(r.speech.clips[0], wav) {
		t.Fatal("the decoded clip did not reach the speech service")
	}
}

// SttExceptionMapper: the domain error's status and {"message": …}.
func TestDomainErrorsAreAnsweredAsTheirStatusWithTheMessage(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for _, c := range []struct {
		err     error
		status  int
		message string
	}{
		{&speech.Error{Status: 400, Message: "audio is required"}, 400, "audio is required"},
		{&speech.Error{Status: 400, Message: "audio too large (max 31457280 bytes)"}, 400, "audio too large (max 31457280 bytes)"},
		{&speech.Error{Status: 500, Message: "Transcription worker failed: boom"}, 500, "Transcription worker failed: boom"},
		{&speech.Error{Status: 500, Message: " "}, 500, "Internal Server Error"},
		{io.ErrUnexpectedEOF, 500, "Internal Server Error"},
	} {
		r.speech.err = c.err
		a := r.post(t, token, "application/json", requestBody("AAAA"))
		if a.status != c.status {
			t.Fatalf("%v: status %d", c.err, a.status)
		}
		if got := a.json(t); got["message"] != c.message || len(got) != 1 {
			t.Fatalf("%v: body %s", c.err, a.body)
		}
	}
}

func TestOnlyJSONIsConsumed(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		if a := r.post(t, token, ct, requestBody("AAAA")); a.status != http.StatusUnsupportedMediaType {
			t.Fatalf("%q: %d", ct, a.status)
		}
	}
}

func TestABodyThatIsNoRequestRecordIsABadRequest(t *testing.T) {
	r := newRig(t)
	token := r.admin(t)
	for _, body := range []string{`{`, `[]`, `"AAAA"`, `{"audioBase64": {}}`, `{"audioBase64": []}`, `{} {}`} {
		a := r.post(t, token, "application/json", body)
		if a.status != http.StatusBadRequest || len(a.body) != 0 {
			t.Fatalf("%s: %d %q", body, a.status, a.body)
		}
	}
}

func TestABodyOverTheLimitIsRefused(t *testing.T) {
	r := newRig(t)
	body := `{"audioBase64": "` + strings.Repeat("A", MaxBodyBytes) + `"}`
	if a := r.post(t, r.admin(t), "application/json", body); a.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", a.status)
	}
}

// SpeechControllerRoleAccessTest and BearerAuthTest: each admitted role alone passes the
// door (the decode failure is the proof it reached the method), anything else is 403,
// and a bearer the idp did not sign for qits-platform is 401.

func TestEachAdmittedRoleAlonePassesTheDoor(t *testing.T) {
	r := newRig(t)
	for _, role := range append(append([]string(nil), Roles...), auth.RoleSystem) {
		a := r.post(t, r.idp.Person(t, role), "application/json", requestBody(notBase64))
		if a.status != http.StatusBadRequest || a.json(t)["message"] != "audioBase64 is not valid base64" {
			t.Fatalf("%s: %d %s", role, a.status, a.body)
		}
	}
}

func TestOtherRolesAreForbidden(t *testing.T) {
	r := newRig(t)
	for _, roles := range [][]string{{"qits:agent"}, {"qits:reader"}, {"qits:user"}, {}} {
		if a := r.post(t, r.idp.Person(t, roles...), "application/json", requestBody(notBase64)); a.status != http.StatusForbidden {
			t.Fatalf("%v: %d", roles, a.status)
		}
	}
}

func TestBearersTheIdpDidNotIssueForThePlatformAreRefused(t *testing.T) {
	r := newRig(t)
	for name, token := range map[string]string{
		"no credential":    "",
		"another audience": r.idp.ForAudience(t, "some-other-audience", RoleAdmin),
		"an untrusted key": r.idp.Foreign(t, RoleAdmin),
		"not a JWT":        "garbage",
		"expired":          r.idp.Mint(t, []string{RoleAdmin}, map[string]any{"exp": 1000}),
	} {
		t.Run(name, func(t *testing.T) {
			a := r.post(t, token, "application/json", requestBody(notBase64))
			if a.status != http.StatusUnauthorized {
				t.Fatalf("status %d", a.status)
			}
			if !strings.HasPrefix(a.header.Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("WWW-Authenticate %q", a.header.Get("WWW-Authenticate"))
			}
		})
	}
	if len(r.speech.clips) != 0 {
		t.Fatal("a refused caller reached the speech service")
	}
}

// ForwardedHeadersIgnoredTest: identity headers authenticate nobody.
func TestForwardedIdentityHeadersAuthenticateNobody(t *testing.T) {
	r := newRig(t)
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+TranscriptionsPath, strings.NewReader(requestBody("AAAA")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Qits-User", "alice")
	req.Header.Set("X-Qits-Roles", RoleAdmin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestTheProbesAndTheDocumentAreServedUnderStt(t *testing.T) {
	r := newRig(t)
	for path, want := range map[string]int{
		"/stt/q/health/ready":   200,
		"/stt/q/health/live":    200,
		"/stt/q/health/started": 200,
		"/stt/q/health":         200,
		"/stt/q/openapi":        200,
		"/stt/q/openapi.json":   200,
		"/stt/q/swagger-ui/":    200,
		"/q/health/ready":       404,
		"/stt/api/nothing":      404,
	} {
		resp, err := http.Get(r.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, raw)
		}
		if path == "/stt/q/health/ready" && !strings.Contains(string(raw), `"status":"UP"`) {
			t.Fatalf("ready: %s", raw)
		}
	}
	resp, err := http.Get(r.srv.URL + TranscriptionsPath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET %s: %d", TranscriptionsPath, resp.StatusCode)
	}
}

func TestBlankIsJavaTrim(t *testing.T) {
	for s, want := range map[string]bool{"": true, " \t\r\n\x00\x1f": true, " a ": false, " ": false} {
		if blank(s) != want {
			t.Errorf("blank(%q) != %v", s, want)
		}
	}
}
