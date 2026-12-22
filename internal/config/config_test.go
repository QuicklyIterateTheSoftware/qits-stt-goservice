package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func required(t *testing.T) {
	t.Helper()
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_ID", "dev-qits-stt-goservice")
	t.Setenv("QITS_RESOURCE_IDP_CLIENT_SECRET", "secret")
	for _, k := range []string{"QITS_HTTP_ADDR", "QITS_HTTPS_ADDR", "QITS_INGRESS_TLS_ENABLED",
		"QITS_INGRESS_CORS_ENABLED", "QITS_SPEECH_HOME", "QITS_SPEECH_PYTHON", "QITS_SPEECH_WARMUP_ON_START"} {
		t.Setenv(k, "")
	}
}

// The Java service's defaults: python3, no warmup, ${user.home}/.qits/speech.
func TestDefaults(t *testing.T) {
	required(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SpeechPython != "python3" || cfg.WarmupOnStart {
		t.Fatalf("python %q, warmup %v", cfg.SpeechPython, cfg.WarmupOnStart)
	}
	if want := filepath.Join(home, ".qits", "speech"); cfg.SpeechHome != want {
		t.Fatalf("home %q, want %q", cfg.SpeechHome, want)
	}
	if cfg.Addr != ":8080" || cfg.TLSAddr != ":443" || !cfg.IngressTLS || !cfg.IngressCORS || cfg.Domain != "example.test" {
		t.Fatalf("%+v", cfg)
	}
}

func TestWithoutAHomeDirectoryTheCodeDefaultIsRelativeToTheWorkingDirectory(t *testing.T) {
	required(t)
	t.Setenv("HOME", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if want := filepath.Join(wd, "data", "speech"); cfg.SpeechHome != want {
		t.Fatalf("home %q, want %q", cfg.SpeechHome, want)
	}
}

func TestTheSpeechSettings(t *testing.T) {
	required(t)
	t.Setenv("QITS_SPEECH_HOME", "relative/home")
	t.Setenv("QITS_SPEECH_PYTHON", "/usr/bin/python3.12")
	t.Setenv("QITS_SPEECH_WARMUP_ON_START", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if cfg.SpeechHome != filepath.Join(wd, "relative", "home") {
		t.Fatalf("a relative home resolves against the working directory: %q", cfg.SpeechHome)
	}
	if cfg.SpeechPython != "/usr/bin/python3.12" || !cfg.WarmupOnStart {
		t.Fatalf("%+v", cfg)
	}
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		key, value, want string
	}{
		"no domain":     {"QITS_DOMAIN", "", "QITS_DOMAIN"},
		"no client id":  {"QITS_RESOURCE_IDP_CLIENT_ID", "", "QITS_RESOURCE_IDP_CLIENT_ID"},
		"no secret":     {"QITS_RESOURCE_IDP_CLIENT_SECRET", " ", "QITS_RESOURCE_IDP_CLIENT_SECRET"},
		"warmup":        {"QITS_SPEECH_WARMUP_ON_START", "sometimes", "QITS_SPEECH_WARMUP_ON_START"},
		"tls flag":      {"QITS_INGRESS_TLS_ENABLED", "maybe", "QITS_INGRESS_TLS_ENABLED"},
		"cors flag":     {"QITS_INGRESS_CORS_ENABLED", "2", "QITS_INGRESS_CORS_ENABLED"},
	} {
		t.Run(name, func(t *testing.T) {
			required(t)
			t.Setenv(c.key, c.value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v does not name %s", err, c.want)
			}
		})
	}
}
