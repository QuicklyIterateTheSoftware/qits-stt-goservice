package ingress

import (
	"net/http/httptest"
	"testing"
)

func TestSessionPathsAreTheDocumentAndSwaggerUIOnly(t *testing.T) {
	for path, want := range map[string]bool{
		"/stt/q/openapi":                 true,
		"/stt/q/swagger-ui":              true,
		"/stt/q/swagger-ui/":             true,
		"/stt/q/swagger-ui/init.js":      true,
		"/stt/q/openapi.json":            false,
		"/stt/api/transcriptions":        false,
		"/stt/q/health/ready":            false,
		"/stt/q/swagger-ui/../../api/x":  false,
		"/stt/q/swagger-ui/%2e%2e/api":   false,
		"/stt/q//swagger-ui/":            false,
		"/stt/q/swagger-ui-not-really/x": false,
	} {
		r := httptest.NewRequest("GET", "http://stt.qits.example.test"+path, nil)
		if got := matches(r, SessionPaths); got != want {
			t.Errorf("%s: session path %v, want %v", path, got, want)
		}
	}
}

func TestAmbiguousPaths(t *testing.T) {
	for raw, want := range map[string]bool{
		"/stt/api/transcriptions":      false,
		"/stt/q/health/../api":         true,
		"/stt/api%2Ftranscriptions":    true,
		"/stt/api%5ctranscriptions":    true,
		"/stt/q/health/%2E%2E/x":       true,
		"/stt/q/health/./ready":        true,
		"/stt/q/swagger-ui/index.html": false,
	} {
		if got := Ambiguous(raw); got != want {
			t.Errorf("%s: ambiguous %v, want %v", raw, got, want)
		}
	}
}
