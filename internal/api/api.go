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
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-stt-goservice/docs"
	"qits.wohlben.eu/qits-stt-goservice/internal/apidocs"
	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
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
	mux.Handle("POST "+TranscriptionsPath, h.requireRoles(Roles...)(http.HandlerFunc(h.transcribe)))
}

func (h Handler) requireRoles(roles ...string) func(http.Handler) http.Handler {
	if h.Validator == nil {
		panic("api: the transcription route needs a Validator; there is no open mode")
	}
	return h.Validator.Middleware(roles...)
}

// transcribe is SpeechController.transcribe: JSON in, the base64 decoded here, the
// clip to the speech service, the transcript back.
func (h Handler) transcribe(w http.ResponseWriter, r *http.Request) {
	if !consumesJSON(r.Header.Get("Content-Type")) {
		// @Consumes(APPLICATION_JSON): refused before the method is entered.
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	audio, ok, malformed := audioBase64(raw)
	if malformed {
		// A body Jackson cannot read as the request record.
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !ok || blank(audio) {
		writeViolation(w)
		return
	}
	wav, err := decodeBase64(audio)
	if err != nil {
		writeMessage(w, http.StatusBadRequest, "audioBase64 is not valid base64")
		return
	}
	text, err := h.Speech.Transcribe(wav)
	if err != nil {
		h.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// audioBase64 reads the request record. ok is false when audioBase64 is missing or
// null (or the body is empty or null); malformed is true for a body that is not a JSON
// object, or an audioBase64 that is an object or an array. A number or a boolean is
// taken as its text, as Jackson coerces scalars into a String.
func audioBase64(raw []byte) (audio string, ok, malformed bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", false, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body any
	if err := decoder.Decode(&body); err != nil {
		return "", false, true
	}
	if decoder.More() {
		return "", false, true
	}
	if body == nil {
		return "", false, false
	}
	object, isObject := body.(map[string]any)
	if !isObject {
		return "", false, true
	}
	switch v := object["audioBase64"].(type) {
	case nil:
		return "", false, false
	case string:
		return v, true, false
	case json.Number:
		return v.String(), true, false
	case bool:
		if v {
			return "true", true, false
		}
		return "false", true, false
	default:
		return "", false, true
	}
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

// writeError is SttExceptionMapper: a domain error's status with {"message": …}, the
// status's reason phrase when the message is blank.
func (h Handler) writeError(w http.ResponseWriter, err error) {
	var domain *speech.Error
	if !errors.As(err, &domain) {
		h.log().Error("transcription failed", "error", err)
		writeMessage(w, http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError))
		return
	}
	if domain.Status >= 500 {
		h.log().Warn("transcription failed", "status", domain.Status, "error", domain.Message)
	}
	message := domain.Message
	if strings.TrimSpace(message) == "" {
		message = http.StatusText(domain.Status)
	}
	writeMessage(w, domain.Status, message)
}

func (h Handler) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func writeMessage(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

// Violation is the body a @NotBlank refusal answers with (Quarkus' ViolationReport).
type Violation struct {
	Title      string           `json:"title"`
	Status     int              `json:"status"`
	Violations []ViolationEntry `json:"violations"`
}

// ViolationEntry is one constraint violation.
type ViolationEntry struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func writeViolation(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, Violation{
		Title:  "Constraint Violation",
		Status: http.StatusBadRequest,
		Violations: []ViolationEntry{{
			Field:   "transcribe.request.audioBase64",
			Message: "must not be blank",
		}},
	})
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
