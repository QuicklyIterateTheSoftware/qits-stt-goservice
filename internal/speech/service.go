package speech

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/ids"
)

// WorkerScript is transcribe_worker.py, byte for byte the Java service's
// speech/transcribe_worker.py (owner ruling: Parakeet unchanged). It is written to
// <home>/transcribe_worker.py on every bootstrap check, so a script change deploys with
// the binary.
//
//go:embed transcribe_worker.py
var WorkerScript []byte

// HomeScript is speech-home.sh, the one place a speech home is prepared: docker/Dockerfile runs
// it at release and EnsureReady runs it lazily. It holds the onnx-asr and model pins. Written to
// <home>/speech-home.sh on every bootstrap check.
//
//go:embed speech-home.sh
var HomeScript []byte

// CheckClip is the known clip speech-home.sh transcribes to prove a home: whisper.cpp's
// MIT-licensed samples/jfk.wav (16 kHz mono, 11 s), JFK's public-domain 1961 inaugural address,
// "And so, my fellow Americans, ask not what your country can do for you, ask what you can do for
// your country". Written to <home>/check.wav on every bootstrap check.
//
//go:embed check.wav
var CheckClip []byte

const (
	// MaxWAVBytes is ~30 MB, about 16 minutes of 16 kHz mono 16-bit WAV: far beyond
	// any spoken task description.
	MaxWAVBytes = 30 * 1024 * 1024
	// BootstrapTimeout bounds the one bootstrap command (speech-home.sh): a venv, a pip install,
	// ~620 MB of models and a check transcription.
	BootstrapTimeout = 20 * time.Minute
)

// Transcriber is the resident worker as the service uses it.
type Transcriber interface {
	Transcribe(wav string) (string, error)
	EnsureProcess() error
}

// TokenSource is the service's own platform bearer (auth.ClientCredentials).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

// Service is server-side speech-to-text with NVIDIA Parakeet (ONNX, CPU)
// (TranscriptionService in the Java service). The speech home is bootstrapped lazily, once,
// by speech-home.sh (the venv, the pinned onnx-asr and models, a check transcription); the
// image ran the same script at release, so there the bootstrap finds the venv and does nothing.
// The clips go to the resident Worker.
type Service struct {
	// Home is the speech home, an absolute path.
	Home string
	// Python is the interpreter that creates the venv (QITS_SPEECH_PYTHON).
	Python string
	// Registry is the base URL of qits-artifacts, whose PyPI and Hugging Face caches the
	// bootstrap downloads through.
	Registry string
	// Tokens is the credential for those caches.
	Tokens TokenSource
	// Executor runs the bootstrap commands.
	Executor Executor
	// Worker transcribes a staged clip.
	Worker Transcriber
	// Log defaults to slog.Default().
	Log *slog.Logger

	// mu makes a warmup and a first request bootstrap once, not twice.
	mu sync.Mutex
}

// Transcribe transcribes a WAV recording (any common PCM rate; onnx-asr resamples) to
// plain text. The clip is staged to <home>/tmp/<uuidv7>.wav for the worker and always
// deleted afterwards.
func (s *Service) Transcribe(wav []byte) (string, error) {
	if len(wav) == 0 {
		return "", badRequest("audio is required")
	}
	if len(wav) > MaxWAVBytes {
		return "", badRequest("audio too large (max %d bytes)", MaxWAVBytes)
	}
	if err := s.EnsureReady(); err != nil {
		return "", err
	}
	staged := filepath.Join(s.Home, "tmp", ids.New().String()+".wav")
	defer func() {
		if err := os.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.log().Debug("Failed to delete staged audio", "path", staged, "error", err)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		return "", internal("Failed to stage audio for transcription: %s", err.Error())
	}
	if err := os.WriteFile(staged, wav, 0o600); err != nil {
		return "", internal("Failed to stage audio for transcription: %s", err.Error())
	}
	return s.Worker.Transcribe(staged)
}

// EnsureReady writes the worker script, speech-home.sh and the check clip into the speech
// home and, if <home>/venv/bin/python does not exist yet, runs speech-home.sh to prepare it.
// A failed bootstrap fails the request with the tail of its stderr.
func (s *Service) EnsureReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range []struct {
		name string
		data []byte
	}{{"transcribe_worker.py", WorkerScript}, {"speech-home.sh", HomeScript}, {"check.wav", CheckClip}} {
		if err := s.writeHomeFile(f.name, f.data); err != nil {
			return internal("Failed to prepare speech home %s: %s", s.Home, err.Error())
		}
	}
	venv := filepath.Join(s.Home, "venv")
	if _, err := os.Stat(filepath.Join(venv, "bin", "python")); err == nil {
		return nil
	}
	s.log().Info(fmt.Sprintf("Bootstrapping speech home %s (one-time)…", s.Home))
	// A new token: a cached one may end seconds from now, and the downloads take minutes.
	s.Tokens.Invalidate()
	token, err := s.Tokens.Token(context.Background())
	if err != nil {
		return internal("Failed to bootstrap the speech home: %s", err.Error())
	}
	result := s.Executor.Exec([]string{"sh", filepath.Join(s.Home, "speech-home.sh"), s.Python, s.Home},
		[]string{
			"PIP_INDEX_URL=" + s.Registry + "/artifacts/pypi/pypi/simple",
			"HF_ENDPOINT=" + s.Registry + "/artifacts/huggingface/hf",
			"HF_TOKEN=" + token,
		}, s.Home, BootstrapTimeout)
	var failure error
	switch {
	case result.Err != nil:
		failure = internal("Failed to bootstrap the speech home: %s", result.Err.Error())
	case result.TimedOut || result.ExitCode != 0:
		failure = internal("Failed to bootstrap the speech home: %s", tail(strings.ReplaceAll(result.Stderr, token, "<token>")))
	}
	if failure != nil {
		// The script removes the venv itself on failure; a killed one (a timeout) could not.
		if err := os.RemoveAll(venv); err != nil {
			s.log().Warn("Failed to remove the unfinished speech venv", "path", venv, "error", err)
		}
		return failure
	}
	s.log().Info("Speech home ready.")
	return nil
}

// Warmup bootstraps the venv and spawns the worker (downloading and loading the
// model), so the first real request does not pay for it. A failure is logged only.
func (s *Service) Warmup() {
	err := s.EnsureReady()
	if err == nil {
		err = s.Worker.EnsureProcess()
	}
	if err != nil {
		s.log().Warn("Speech warmup failed — first transcription will be slow or error.", "error", err)
	}
}

// writeHomeFile replaces <home>/<name>, by a rename, so a worker or bootstrap started
// meanwhile never reads half a file.
func (s *Service) writeHomeFile(name string, data []byte) error {
	if err := os.MkdirAll(s.Home, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Home, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.Home, name))
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// tail is the last 500 characters of a command's stderr, trimmed.
func tail(text string) string {
	const max = 500
	r := []rune(strings.TrimSpace(text))
	if len(r) <= max {
		return string(r)
	}
	return string(r[len(r)-max:])
}
