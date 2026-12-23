// Package api serves qits-stt's HTTP surface on 8080/443:
//   - POST /stt/api/transcriptions, {"audioBase64": "…"} -> {"text": "…"}
//   - /stt/q/health/{live,ready,started}, /stt/q/health
//   - /stt/q/openapi and /stt/q/swagger-ui
//
// Base64 in JSON rather than multipart, deliberately: the clips are small and it keeps
// the generated client trivial.
package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-stt-goservice/docs"
	"qits.wohlben.eu/qits-stt-goservice/internal/apidocs"
	"qits.wohlben.eu/qits-stt-goservice/internal/apigen"
	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
)

// RouteMux is satisfied by both *http.ServeMux and contracts.Mux without pulling CGO
// test dependencies into the production binary.
type RouteMux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// The roles the transcription route admits (SpeechController's @RolesAllowed).
// qits:system passes every role check as well (auth.Validator, owner ruling qits-3092).
const (
	RoleAdmin      = auth.RoleAdmin
	RoleAdminAgent = "qits:admin-agent"
	RoleDeskAdmin  = "qits:desk-admin"
	RoleDesk       = "qits:desk"
)

// Roles are the roles of the transcription route, in the order the document lists them.
var Roles = []string{RoleAdmin, RoleAdminAgent, RoleDeskAdmin, RoleDesk}

// wire is how callers know this service, which wrote its answers as the Java service did.
var wire = apicall.Options{NoNewline: true, PlainHTML: true}

// TranscriptionsPath is the one route.
const TranscriptionsPath = "/stt/api/transcriptions"

// MaxBodyBytes is the request body limit (quarkus.http.limits.max-body-size=64M): above
// the 30 MiB clip limit once base64 has grown it by a third.
const MaxBodyBytes = 64 * 1024 * 1024

// Transcriber is the speech service as the route uses it.
type Transcriber interface {
	Transcribe(wav []byte) (string, error)
}

// Handler holds the dependencies of the HTTP surface.
type Handler struct {
	Speech    Transcriber
	Validator *auth.Validator
	Probes    *health.Registry
	Log       *slog.Logger
}

// New builds the whole surface, wrapped in httpx.Middleware.
func New(h Handler) http.Handler {
	mux := http.NewServeMux()
	h.Register(mux)
	return httpx.Middleware(mux)
}

// Register mounts every route: the documented API, the health probes, the API
// document and swagger-ui.
func (h Handler) Register(mux *http.ServeMux) {
	h.RegisterDocumented(mux)
	q := http.NewServeMux()
	if h.Probes != nil {
		h.Probes.Register(q)
	}
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": health.Up, "checks": []any{}})
	})
	apidocs.Register(q, "/q", "/stt/q", docs.OpenAPI)
	mux.Handle("/stt/q/", http.StripPrefix("/stt", q))
}

// RegisterDocumented mounts the routes docs/openapi.yml documents (what
// contracts.CheckOpenAPI records).
func (h Handler) RegisterDocumented(mux RouteMux) {
	gate := apicall.Roles(h.requireRoles, map[apicall.Operation][]string{apigen.OpTranscribe: Roles})
	apigen.RegisterSpeechController(mux, h, gate, h.failed, wire)
}

func (h Handler) requireRoles(roles ...string) func(http.Handler) http.Handler {
	if h.Validator == nil {
		panic("api: the transcription route needs a Validator; there is no open mode")
	}
	return h.Validator.Middleware(roles...)
}

// Transcribe is SpeechController.transcribe: JSON in, the base64 decoded here, the
// clip to the speech service, the transcript back.
func (h Handler) Transcribe(_ context.Context, call apigen.TranscribeCall) (none apigen.TranscribeAnswer, _ error) {
	if !consumesJSON(call.ContentType()) {
		// @Consumes(APPLICATION_JSON): refused before the method is entered.
		return apigen.Transcribe415(), nil
	}
	body, err := call.Body(MaxBodyBytes)
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		return apigen.Transcribe413(), nil
	}
	if err != nil && !errors.Is(err, io.EOF) { // no body is a request without audio
		return apigen.Transcribe400Empty(), nil
	}
	audio, malformed := audioText(body.AudioBase64)
	if malformed {
		return apigen.Transcribe400Empty(), nil
	}
	if blank(audio) {
		return apigen.Transcribe400AsViolation(apigen.Violation{
			Title:  "Constraint Violation",
			Status: http.StatusBadRequest,
			Violations: []apigen.ViolationEntry{{
				Field:   "transcribe.request.audioBase64",
				Message: "must not be blank",
			}},
		}), nil
	}
	wav, err := decodeBase64(audio)
	if err != nil {
		return apigen.Transcribe400AsMessage(apigen.Message{Message: "audioBase64 is not valid base64"}), nil
	}
	text, err := h.Speech.Transcribe(wav)
	var domain *speech.Error
	if errors.As(err, &domain) && domain.Status == http.StatusBadRequest {
		return apigen.Transcribe400AsMessage(messageOf(domain)), nil
	}
	if err != nil {
		return none, err
	}
	return apigen.Transcribe200(apigen.Response{Text: text}), nil
}

// audioText is audioBase64 as a text, "" when it is missing or null. A number or a
// boolean is taken as its text, as Jackson coerces scalars into a String; an object or
// an array is malformed.
func audioText(raw json.RawMessage) (audio string, malformed bool) {
	switch {
	case len(raw) == 0 || string(raw) == "null":
		return "", false
	case raw[0] == '"':
		return audio, json.Unmarshal(raw, &audio) != nil
	case raw[0] == '{' || raw[0] == '[':
		return "", true
	}
	return string(raw), false
}

// blank is @NotBlank: nothing but characters up to U+0020, as String.trim strips them.
func blank(s string) bool {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' }) == ""
}

// decodeBase64 is java.util.Base64.getDecoder().decode: the basic alphabet, no line
// breaks or other characters, padding optional but correct when present.
func decodeBase64(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errors.New("a line break is no base64")
	}
	if strings.Contains(s, "=") {
		return base64.StdEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// consumesJSON reports whether a Content-Type is application/json.
func consumesJSON(contentType string) bool {
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && media == "application/json"
}

// failed is SttExceptionMapper for what is no answer of the document: {"message": …} of
// the domain's 500, the status's reason phrase of anything else.
func (h Handler) failed(_ *http.Request, err error) any {
	var domain *speech.Error
	if !errors.As(err, &domain) {
		h.log().Error("transcription failed", "error", err)
		return apigen.Message{Message: http.StatusText(http.StatusInternalServerError)}
	}
	h.log().Warn("transcription failed", "status", domain.Status, "error", domain.Message)
	return messageOf(domain)
}

// messageOf is what a domain error says, its status's reason phrase when that is blank.
func messageOf(e *speech.Error) apigen.Message {
	if strings.TrimSpace(e.Message) == "" {
		return apigen.Message{Message: http.StatusText(e.Status)}
	}
	return apigen.Message{Message: e.Message}
}

func (h Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(bytes.TrimRight(buf.Bytes(), "\n"))
}
