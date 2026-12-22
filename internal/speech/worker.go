package speech

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// StartTimeout is how long the ready greeting has to arrive: the model load into memory.
	// The worker runs offline on a home speech-home.sh prepared, so it never downloads.
	StartTimeout = 10 * time.Minute
	// TranscribeTimeout is the steady-state budget for one clip.
	TranscribeTimeout = 2 * time.Minute
	// killGrace is how long a stopped worker has to go after SIGTERM before SIGKILL.
	killGrace = 5 * time.Second
)

// Worker is the resident Parakeet process (SpeechWorker in the Java service). Loading
// the model costs seconds, so one worker (transcribe_worker.py) stays alive with the
// model in memory and requests stream over its pipes: one WAV path in, one JSON line
// out.
//
// Requests are serialized (the worker is single-threaded anyway); a dead or wedged
// worker is killed and respawned once per request before the request fails.
type Worker struct {
	// Home is the speech home: <home>/venv/bin/python runs <home>/transcribe_worker.py
	// with <home> as its working directory.
	Home string
	// StartTimeout and TranscribeTimeout default to the package constants; tests
	// shorten them.
	StartTimeout, TranscribeTimeout time.Duration
	// Log defaults to slog.Default().
	Log *slog.Logger

	mu   sync.Mutex
	proc *process
}

// process is one spawned worker and its pipes.
type process struct {
	cmd   *exec.Cmd
	stdin *os.File
	// lines carries stdout, one protocol line each; closed when stdout ends.
	lines chan string
	// exited is closed once the process has been reaped.
	exited chan struct{}
	// quit is closed by kill, so a reader nobody listens to any more ends.
	quit     chan struct{}
	quitOnce sync.Once
}

// errTimeout is a read that did not complete within its budget.
type errTimeout struct{ after time.Duration }

func (e errTimeout) Error() string {
	return fmt.Sprintf("no answer from the speech worker within %s", e.after)
}

// Transcribe transcribes one staged WAV. The venv must already exist
// (Service.EnsureReady).
func (w *Worker) Transcribe(wav string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureLocked(); err != nil {
		return "", err
	}
	text, err := w.request(wav)
	if !retryable(err) {
		return text, err
	}
	w.log().Warn("Speech worker failed — respawning and retrying once.", "error", err)
	w.stopLocked()
	if err := w.ensureLocked(); err != nil {
		return "", err
	}
	text, err = w.request(wav)
	if retryable(err) {
		w.stopLocked()
		return "", internal("Transcription worker failed: %s", err.Error())
	}
	return text, err
}

// EnsureProcess spawns the worker (and thereby loads, or first downloads, the model)
// if it is not running.
func (w *Worker) EnsureProcess() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ensureLocked()
}

// Stop ends the worker, if one runs. The next request spawns a new one.
func (w *Worker) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

// retryable is an I/O failure of the pipe protocol (a dead, wedged or babbling worker),
// as opposed to the worker's own refusal of a clip, which is a *Error.
func retryable(err error) bool {
	if err == nil {
		return false
	}
	var domain *Error
	return !errors.As(err, &domain)
}

func (w *Worker) ensureLocked() error {
	if w.proc != nil && w.proc.alive() {
		return nil
	}
	w.proc = nil
	home := w.Home
	python := filepath.Join(home, "venv", "bin", "python")
	script := filepath.Join(home, "transcribe_worker.py")
	w.log().Info(fmt.Sprintf("Starting speech worker (%s)…", script))
	p, err := spawn(python, script, home, WorkerEnv(home), w.log())
	if err != nil {
		return internal("Failed to start the transcription worker: %s", err.Error())
	}
	w.proc = p
	line, err := p.readLine(w.startTimeout())
	if err == nil {
		err = checkGreeting(line)
	}
	if err != nil {
		w.stopLocked()
		return internal("Failed to start the transcription worker: %s", err.Error())
	}
	w.log().Info("Speech worker ready (parakeet model loaded).")
	return nil
}

func (w *Worker) request(wav string) (string, error) {
	if _, err := w.proc.stdin.WriteString(wav + "\n"); err != nil {
		return "", err
	}
	line, err := w.proc.readLine(w.transcribeTimeout())
	if err != nil {
		return "", err
	}
	answer, err := parseLine(line)
	if err != nil {
		return "", err
	}
	object, _ := answer.(map[string]any)
	if v, ok := object["error"]; ok && v != nil {
		// The worker survived, and the clip is what it could not read: no respawn.
		return "", internal("Transcription failed: %s", asText(v))
	}
	return strings.TrimSpace(asText(object["text"])), nil
}

func (w *Worker) stopLocked() {
	if w.proc != nil {
		w.proc.kill()
		w.proc = nil
	}
}

func (w *Worker) startTimeout() time.Duration {
	if w.StartTimeout > 0 {
		return w.StartTimeout
	}
	return StartTimeout
}

func (w *Worker) transcribeTimeout() time.Duration {
	if w.TranscribeTimeout > 0 {
		return w.TranscribeTimeout
	}
	return TranscribeTimeout
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// WorkerEnv is the environment the worker runs with: this process's, plus HF_HUB_OFFLINE=1
// (speech-home.sh prepared the home, so the worker never needs the hub, and online it would
// re-resolve `main` to the hub's current, broken upload) and, when HF_HOME is not set,
// HF_HOME=<home>/huggingface, where speech-home.sh puts the models by default.
func WorkerEnv(home string) []string {
	env := append(os.Environ(), "HF_HUB_OFFLINE=1")
	if _, set := os.LookupEnv("HF_HOME"); !set {
		env = append(env, "HF_HOME="+filepath.Join(home, "huggingface"))
	}
	return env
}

// spawn starts python script in dir, with env, and three pipes of its own. The pipes are plain
// os.Files handed to the child, so Wait (run in the background to reap it) never
// races a read; the child gets a process group of its own, so a kill reaches whatever
// it started too.
func spawn(python, script, dir string, env []string, log *slog.Logger) (*process, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd := exec.Command(python, script)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := cmd.Start()
	// The child holds its ends now (or never will): ours go.
	inR.Close()
	outW.Close()
	errW.Close()
	if startErr != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		return nil, startErr
	}
	p := &process{
		cmd:    cmd,
		stdin:  inW,
		lines:  make(chan string),
		exited: make(chan struct{}),
		quit:   make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	go p.readStdout(outR)
	go drainStderr(errR, log)
	return p, nil
}

// readStdout hands each line of stdout to readLine, as BufferedReader.readLine splits
// them (\n, \r\n or \r), the last one even without its terminator.
func (p *process) readStdout(r *os.File) {
	defer r.Close()
	defer close(p.lines)
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			select {
			case p.lines <- line:
			case <-p.quit:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// drainStderr keeps the child's stderr moving so it never blocks on a full pipe, and
// keeps what it said at debug level.
func drainStderr(r *os.File, log *slog.Logger) {
	defer r.Close()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		log.Debug("speech worker: " + scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		log.Debug("speech worker stderr drain ended", "error", err)
		// A line beyond the buffer stops the scanner; the rest still has to go.
		_, _ = io.Copy(io.Discard, r)
	}
}

// readLine reads one protocol line with a deadline. On a timeout the caller kills the
// process, which ends the abandoned reader, so a stale line can never answer a later
// request: every process has its own channel.
func (p *process) readLine(timeout time.Duration) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case line, ok := <-p.lines:
		if !ok {
			return "", errors.New("speech worker exited (stdout closed)")
		}
		return line, nil
	case <-timer.C:
		return "", errTimeout{timeout}
	}
}

func (p *process) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// kill sends SIGTERM to the worker's process group (Process.destroy in Java), and
// SIGKILL if it is still there after killGrace.
func (p *process) kill() {
	p.quitOnce.Do(func() { close(p.quit) })
	_ = p.stdin.Close()
	pid := p.cmd.Process.Pid
	if !p.alive() {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	go func() {
		select {
		case <-p.exited:
		case <-time.After(killGrace):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
}

// checkGreeting accepts the worker's {"ready": true}.
func checkGreeting(line string) error {
	greeting, err := parseLine(line)
	if err != nil {
		return err
	}
	object, _ := greeting.(map[string]any)
	if !asBoolean(object["ready"]) {
		return fmt.Errorf("unexpected worker greeting: %s", line)
	}
	return nil
}

// parseLine reads one JSON value off a protocol line. Like Jackson's readTree it
// ignores whatever follows the value.
func parseLine(line string) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(line)))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return nil, fmt.Errorf("the speech worker answered no JSON (%q): %w", abbreviate(line), err)
	}
	return v, nil
}

// asText is Jackson's JsonNode.asText for the scalars the protocol carries; "" for
// anything else, a missing value included.
func asText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	}
	return ""
}

// asBoolean is Jackson's JsonNode.asBoolean(false).
func asBoolean(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.TrimSpace(t) == "true"
	case json.Number:
		f, err := t.Float64()
		return err == nil && f != 0
	}
	return false
}

func abbreviate(s string) string {
	const max = 200
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}
