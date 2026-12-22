package speech

import (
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

const (
	// MaxWAVBytes is ~30 MB, about 16 minutes of 16 kHz mono 16-bit WAV: far beyond
	// any spoken task description.
	MaxWAVBytes = 30 * 1024 * 1024
	// BootstrapTimeout bounds each of the two bootstrap commands (venv, pip install).
	BootstrapTimeout = 10 * time.Minute
	// Package is what the bootstrap installs into the venv: the same pin docker/Dockerfile builds
	// into the image, so a new onnx-asr version changes both together.
	Package = "onnx-asr[cpu,hub]==0.13.0"
)

// Transcriber is the resident worker as the service uses it.
type Transcriber interface {
	Transcribe(wav string) (string, error)
	EnsureProcess() error
}

// Service is server-side speech-to-text with NVIDIA Parakeet (ONNX, CPU)
// (TranscriptionService in the Java service). The venv is bootstrapped lazily, once,
// under the speech home (python -m venv, then pip install the pinned onnx-asr[cpu,hub]);
// the image has it built already, so there the bootstrap finds the venv and does nothing.
// The clips go to the resident Worker.
type Service struct {
	// Home is the speech home, an absolute path.
	Home string
	// Python is the interpreter that creates the venv (QITS_SPEECH_PYTHON).
	Python string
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

// EnsureReady writes the worker script into the speech home and bootstraps the venv
// if <home>/venv/bin/python does not exist yet. A failed command fails the request
// with the tail of its stderr.
func (s *Service) EnsureReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeWorkerScript(); err != nil {
		return internal("Failed to prepare speech home %s: %s", s.Home, err.Error())
	}
	if _, err := os.Stat(filepath.Join(s.Home, "venv", "bin", "python")); err == nil {
		return nil
	}
	s.log().Info(fmt.Sprintf("Bootstrapping speech venv under %s (one-time)…", s.Home))
	if err := s.run([]string{s.Python, "-m", "venv", filepath.Join(s.Home, "venv")},
		"create the speech venv (is python3 with the venv module installed?)"); err != nil {
		return err
	}
	if err := s.run([]string{filepath.Join(s.Home, "venv", "bin", "pip"), "install", "--quiet", Package},
		"install onnx-asr into the speech venv"); err != nil {
		return err
	}
	s.log().Info("Speech venv ready.")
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

// writeWorkerScript replaces <home>/transcribe_worker.py, by a rename, so a worker
// spawned meanwhile never reads half a script.
func (s *Service) writeWorkerScript() error {
	if err := os.MkdirAll(s.Home, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Home, ".transcribe_worker-*.py")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(WorkerScript); err != nil {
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
	return os.Rename(tmp.Name(), filepath.Join(s.Home, "transcribe_worker.py"))
}

func (s *Service) run(command []string, description string) error {
	result := s.Executor.Exec(command, s.Home, BootstrapTimeout)
	if result.Err != nil {
		return internal("Failed to %s: %s", description, result.Err.Error())
	}
	if result.TimedOut || result.ExitCode != 0 {
		return internal("Failed to %s: %s", description, tail(result.Stderr))
	}
	return nil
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
