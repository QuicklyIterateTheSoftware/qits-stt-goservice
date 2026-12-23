// Command qits-stt-goservice is the platform's speech-to-text service in Go, replacing
// the Quarkus qits-stt-service (qits-4335): one route that transcribes a WAV clip with
// NVIDIA Parakeet, run by a resident python worker under the speech home.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-stt-goservice/internal/api"
	"qits.wohlben.eu/qits-stt-goservice/internal/config"
	"qits.wohlben.eu/qits-stt-goservice/internal/ingress"
	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
)

// Publisher names this service in its logs.
const Publisher = "qits-stt-goservice"

// Seams for the tests: production never changes them.
var (
	// logOutput receives the service's text records.
	logOutput io.Writer = os.Stderr
	// shutdownDelay is tlsserve's ShutdownDelay; zero keeps its default, -1 none.
	shutdownDelay time.Duration
	// workerTimeouts shorten the worker's budgets in the stories; zero keeps the
	// package defaults (10 minutes to greet, 2 minutes per clip).
	workerStartTimeout, workerTranscribeTimeout time.Duration
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		fmt.Fprintf(os.Stderr, "qits-stt-goservice stopped: %v\n", err)
		os.Exit(1)
	}
}

// run serves until ctx ends. listening, when set, learns the bound addresses (secure
// is nil without a certificate).
func run(ctx context.Context, listening func(plain, secure net.Addr)) (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
	if err != nil {
		return err
	}
	shutdownTelemetry, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	exporting := true
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdownTelemetry, exporting = func(context.Context) error { return nil }, false
	case err != nil:
		return err
	}
	defer shutdownTelemetry(context.Background())

	log := newLogger(Publisher, exporting, logOutput)
	slog.SetDefault(log)
	defer func() {
		if err != nil {
			log.Error("qits-stt-goservice stopped", "error", err)
		}
	}()

	worker := &speech.Worker{
		Home:              cfg.SpeechHome,
		StartTimeout:      workerStartTimeout,
		TranscribeTimeout: workerTranscribeTimeout,
		Log:               log,
	}
	defer worker.Stop()
	transcription := &speech.Service{
		Home:     cfg.SpeechHome,
		Python:   cfg.SpeechPython,
		Registry: "https://registry.qits." + cfg.Domain,
		Tokens:   tokens,
		Executor: speech.ProcessExecutor{},
		Worker:   worker,
		Log:      log,
	}
	if cfg.WarmupOnStart {
		go transcription.Warmup()
	}

	var probes health.Registry
	if certificate != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !certificate.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	validator := auth.NewValidator()
	appHandler := api.New(api.Handler{
		Speech:    transcription,
		Validator: validator,
		Probes:    &probes,
		Log:       log,
	})
	handler := ingress.Wrap(appHandler, ingress.Options{
		Gate:     &auth.Normalizer{Validator: validator, Client: tokens, Domain: cfg.Domain, Log: log},
		Sessions: &auth.SessionGate{Client: tokens, Domain: cfg.Domain, Log: log},
		CORS:     cfg.IngressCORS,
		Domain:   cfg.Domain,
	})

	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen plain %s: %w", cfg.Addr, err)
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		Linger:        15 * time.Second,
		ShutdownDelay: shutdownDelay,
	}
	var secure net.Addr
	if certificate != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return fmt.Errorf("listen TLS %s: %w", cfg.TLSAddr, err)
		}
		opts.Source, opts.TLSListener, secure = certificate, tl, tl.Addr()
	}
	log.Info("qits-stt-goservice listening",
		"addr", plain.Addr().String(),
		"tls", secure != nil,
		"speechHome", cfg.SpeechHome,
		"warmup", cfg.WarmupOnStart,
	)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	return tlsserve.Serve(ctx, handler, opts)
}

// certificateFromEnv is the deployer's public certificate for 443, reloaded in memory
// (certificate_reload: memory), or nil when ingress TLS is off or no certificate is
// mounted (a run on a workstation).
func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.IngressTLS {
		return nil, nil
	}
	if strings.TrimSpace(os.Getenv(tlscert.EnvCertFile)) == "" && strings.TrimSpace(os.Getenv(tlscert.EnvKeyFile)) == "" {
		return nil, nil
	}
	return tlscert.New(tlscert.Options{Tokens: tokens})
}
