// Package config loads and validates qits-stt-goservice's runtime configuration from
// the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds every runtime setting of qits-stt-goservice.
type Config struct {
	Domain string

	// Listeners: plain HTTP (8080) and TLS (443, only with the deployer's certificate).
	Addr        string
	TLSAddr     string
	IngressTLS  bool
	IngressCORS bool

	// SpeechHome is where the venv, the worker script, the staging directory and (with
	// the image's HF_HOME) the model cache live. The image sets /opt/speech and builds the
	// venv and the models into it at release; outside the image the lazy bootstrap fills it. Absolute.
	SpeechHome string
	// SpeechPython is the interpreter that creates the venv; it must have the venv
	// module. Every later call goes through <home>/venv/bin/python.
	SpeechPython string
	// WarmupOnStart bootstraps the venv and spawns the worker at start, so the first
	// request does not pay for the venv, the pip install and the model download.
	WarmupOnStart bool
}

// Load reads the configuration from the process environment.
func Load() (Config, error) {
	var missing []string
	req := func(key string) string {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	domain := req("QITS_DOMAIN")
	// The service's own idp client: the gate introspects qits_tok_ tokens and sessions
	// with it, and telemetry and the certificate fetch present its bearer.
	req("QITS_RESOURCE_IDP_CLIENT_ID")
	req("QITS_RESOURCE_IDP_CLIENT_SECRET")
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("config: missing required environment variables: %s", strings.Join(missing, ", "))
	}

	var errs []error
	boolEnv := func(key string, def bool) bool {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def
		}
		b, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s=%q: %w", key, raw, err))
			return def
		}
		return b
	}

	home, err := filepath.Abs(getEnv("QITS_SPEECH_HOME", defaultSpeechHome()))
	if err != nil {
		errs = append(errs, fmt.Errorf("QITS_SPEECH_HOME: %w", err))
	}

	cfg := Config{
		Domain: domain,

		Addr:        getEnv("QITS_HTTP_ADDR", ":8080"),
		TLSAddr:     getEnv("QITS_HTTPS_ADDR", ":443"),
		IngressTLS:  boolEnv("QITS_INGRESS_TLS_ENABLED", true),
		IngressCORS: boolEnv("QITS_INGRESS_CORS_ENABLED", true),

		SpeechHome:    home,
		SpeechPython:  getEnv("QITS_SPEECH_PYTHON", "python3"),
		WarmupOnStart: boolEnv("QITS_SPEECH_WARMUP_ON_START", false),
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// defaultSpeechHome is the Java service's shipped qits.speech.home,
// ${user.home}/.qits/speech; data/speech (its code default, relative to the working
// directory) when there is no home directory. The image sets QITS_SPEECH_HOME.
func defaultSpeechHome() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".qits", "speech")
	}
	return filepath.Join("data", "speech")
}

func getEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
