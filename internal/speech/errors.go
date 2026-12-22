// Package speech is qits-stt's domain: the venv bootstrap under the speech home, the
// resident Parakeet worker and the process plumbing between them. It knows no HTTP; the
// api package maps its *Error values to responses, as SttExceptionMapper did.
package speech

import (
	"fmt"
	"net/http"
)

// Error is a domain failure carrying the HTTP status the web layer answers it with
// (DomainException and its subclasses in the Java service).
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// badRequest is BadRequestException: the caller sent something that cannot be transcribed.
func badRequest(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

// internal is InternalServerErrorException: the engine, the venv or the disk failed.
func internal(format string, args ...any) *Error {
	return &Error{Status: http.StatusInternalServerError, Message: fmt.Sprintf(format, args...)}
}
