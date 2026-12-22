// Package docs embeds the committed OpenAPI document served at /stt/q/openapi.
package docs

import _ "embed"

// OpenAPI is the committed OpenAPI 3.1.0 document of qits-stt. internal/contracts'
// TestOpenAPI holds it to the routes.
//
//go:embed openapi.yml
var OpenAPI []byte
