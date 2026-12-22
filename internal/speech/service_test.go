package speech

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeExecutor records bootstrap commands and plays back a canned result: no venv or
// python involved (FakeProcessExecutor).
type fakeExecutor struct {
	mu       sync.Mutex
	commands [][]string
	dirs     []string
	timeouts []time.Duration
	next     Result
	// after runs once the command is recorded (to create the venv, as a real one would).
	after func([]string)
}

func (f *fakeExecutor) Exec(command []string, dir string, timeout time.Duration) Result {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.dirs = append(f.dirs, dir)
	f.timeouts = append(f.timeouts, timeout)
	after := f.after
	f.mu.Unlock()
	if after != nil {
		after(command)
	}
	return f.next
}

// fakeWorker records the staged WAV and plays back a canned transcript: no resident
// worker involved (FakeSpeechWorker).
type fakeWorker struct {
	lastWAV      string
	lastWAVBytes []byte
	failWith     error
	spawned      int
}

func (f *fakeWorker) Transcribe(wav string) (string, error) {
	f.lastWAV = wav
	f.lastWAVBytes, _ = os.ReadFile(wav)
	if f.failWith != nil {
		return "", f.failWith
	}
	return "hello world", nil
}

func (f *fakeWorker) EnsureProcess() error {
	f.spawned++
	return nil
}

func newService(t *testing.T) (*Service, *fakeExecutor, *fakeWorker) {
	t.Helper()
	executor, worker := &fakeExecutor{}, &fakeWorker{}
	return &Service{Home: filepath.Join(t.TempDir(), "speech"), Python: "python3", Executor: executor, Worker: worker}, executor, worker
}

func TestBootstrapsTheVenvAndStagesTheAudioForTheWorker(t *testing.T) {
	s, executor, worker := newService(t)
	text, err := s.Transcribe([]byte{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello world" {
		t.Fatalf("text %q", text)
	}
	// No venv exists in the temp home, so it bootstraps (venv + pip) before transcribing.
	want := [][]string{
		{"python3", "-m", "venv", filepath.Join(s.Home, "venv")},
		{filepath.Join(s.Home, "venv", "bin", "pip"), "install", "--quiet", "onnx-asr[cpu,hub]==0.13.0"},
	}
	if len(executor.commands) != 2 || strings.Join(executor.commands[0], " ") != strings.Join(want[0], " ") ||
		strings.Join(executor.commands[1], " ") != strings.Join(want[1], " ") {
		t.Fatalf("commands %q, want %q", executor.commands, want)
	}
	for i := range executor.commands {
		if executor.dirs[i] != s.Home || executor.timeouts[i] != 10*time.Minute {
			t.Fatalf("command %d ran in %q with %s", i, executor.dirs[i], executor.timeouts[i])
		}
	}
	// The worker received the staged bytes; the temp file is cleaned up afterwards.
	if !bytes.Equal(worker.lastWAVBytes, []byte{1, 2, 3}) {
		t.Fatalf("staged bytes %v", worker.lastWAVBytes)
	}
	if filepath.Dir(worker.lastWAV) != filepath.Join(s.Home, "tmp") {
		t.Fatalf("staged under %q", worker.lastWAV)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.wav$`).MatchString(filepath.Base(worker.lastWAV)) {
		t.Fatalf("staged name %q is no UUIDv7 .wav", filepath.Base(worker.lastWAV))
	}
	if _, err := os.Stat(worker.lastWAV); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged wav should be deleted: %v", err)
	}
}

func TestAnExistingVenvIsNotBootstrappedAgain(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = func(command []string) {
		if len(command) > 2 && command[1] == "-m" {
			_ = os.MkdirAll(filepath.Join(command[3], "bin"), 0o755)
			_ = os.WriteFile(filepath.Join(command[3], "bin", "python"), nil, 0o755)
		}
	}
	for range 3 {
		if _, err := s.Transcribe([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	if len(executor.commands) != 2 {
		t.Fatalf("bootstrapped %d commands over three requests, want the one venv + pip", len(executor.commands))
	}
}

func TestMaterializesTheWorkerScriptIntoTheSpeechHome(t *testing.T) {
	s, _, _ := newService(t)
	if _, err := s.Transcribe([]byte{1}); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(s.Home, "transcribe_worker.py")
	got, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("worker script should be written to %s: %v", script, err)
	}
	if !bytes.Equal(got, WorkerScript) {
		t.Fatal("the materialized script is not the embedded one")
	}
	// Rewritten on every bootstrap check: a stale or edited script does not survive.
	if err := os.WriteFile(script, []byte("print('stale')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transcribe([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(script); !bytes.Equal(got, WorkerScript) {
		t.Fatal("the stale script was not replaced")
	}
}

// The embedded script is the Java service's, unchanged (owner ruling: Parakeet
// unchanged); its protocol is what Worker speaks.
func TestTheWorkerScriptIsParakeetOverTheLineProtocol(t *testing.T) {
	for _, want := range []string{
		`MODEL = "nemo-parakeet-tdt-0.6b-v2"`,
		`emit({"ready": True})`,
		`emit({"text": transcribe(model, vad, path)})`,
		`emit({"error": str(e)})`,
		`quantization="int8"`,
	} {
		if !bytes.Contains(WorkerScript, []byte(want)) {
			t.Errorf("transcribe_worker.py lacks %s", want)
		}
	}
}

func TestEmptyAudioIsRejected(t *testing.T) {
	s, executor, _ := newService(t)
	for _, audio := range [][]byte{{}, nil} {
		_, err := s.Transcribe(audio)
		assertError(t, err, http.StatusBadRequest, "audio is required")
	}
	if len(executor.commands) != 0 {
		t.Fatal("a refused clip must not bootstrap")
	}
}

func TestOversizedAudioIsRejected(t *testing.T) {
	s, _, _ := newService(t)
	_, err := s.Transcribe(make([]byte, 31*1024*1024))
	assertError(t, err, http.StatusBadRequest, "audio too large (max 31457280 bytes)")
	if _, err := s.Transcribe(make([]byte, MaxWAVBytes)); err != nil {
		t.Fatalf("exactly the limit is accepted: %v", err)
	}
}

func TestWorkerFailurePropagatesAsAServerError(t *testing.T) {
	s, _, worker := newService(t)
	worker.failWith = internal("Transcription worker failed: boom")
	_, err := s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, "Transcription worker failed: boom")
	if _, statErr := os.Stat(worker.lastWAV); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the staged wav is deleted on failure too")
	}
}

func TestAFailedVenvCommandFailsTheRequestWithItsStderrTail(t *testing.T) {
	s, executor, worker := newService(t)
	executor.next = Result{ExitCode: 1, Stderr: strings.Repeat("x", 600) + "no module named venv\n"}
	_, err := s.Transcribe([]byte{1})
	want := "Failed to create the speech venv (is python3 with the venv module installed?): " +
		strings.Repeat("x", 500-len("no module named venv")) + "no module named venv"
	assertError(t, err, http.StatusInternalServerError, want)
	if len(executor.commands) != 1 || worker.lastWAV != "" {
		t.Fatal("pip and the worker must not run after a failed venv")
	}
}

func TestAFailedPipInstallFailsTheRequest(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = func(command []string) {
		if command[1] == "install" {
			executor.next = Result{ExitCode: 1, Stderr: "  could not reach pypi  "}
		}
	}
	_, err := s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, "Failed to install onnx-asr into the speech venv: could not reach pypi")
}

func TestATimedOutBootstrapFailsTheRequest(t *testing.T) {
	s, executor, _ := newService(t)
	executor.next = Result{ExitCode: -1, TimedOut: true, Stderr: "slow"}
	_, err := s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, "Failed to create the speech venv (is python3 with the venv module installed?): slow")
}

func TestAnInterpreterThatDoesNotExistFailsTheRequest(t *testing.T) {
	s, _, _ := newService(t)
	s.Executor = ProcessExecutor{}
	s.Python = filepath.Join(t.TempDir(), "no-such-python")
	_, err := s.Transcribe([]byte{1})
	var domain *Error
	if !errors.As(err, &domain) || domain.Status != http.StatusInternalServerError ||
		!strings.HasPrefix(domain.Message, "Failed to create the speech venv (is python3 with the venv module installed?): ") {
		t.Fatalf("error %v", err)
	}
}

func TestWarmupBootstrapsAndSpawns(t *testing.T) {
	s, executor, worker := newService(t)
	s.Warmup()
	if len(executor.commands) != 2 || worker.spawned != 1 {
		t.Fatalf("commands %d, spawned %d", len(executor.commands), worker.spawned)
	}
	// A failed bootstrap is logged, and the worker is not spawned.
	s2, executor2, worker2 := newService(t)
	executor2.next = Result{ExitCode: 1, Stderr: "nope"}
	s2.Warmup()
	if worker2.spawned != 0 {
		t.Fatal("spawned after a failed bootstrap")
	}
}

// A warmup and a first request bootstrap once, not twice.
func TestConcurrentFirstRequestsBootstrapOnce(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = func(command []string) {
		time.Sleep(20 * time.Millisecond)
		if command[1] == "-m" {
			_ = os.MkdirAll(filepath.Join(command[3], "bin"), 0o755)
			_ = os.WriteFile(filepath.Join(command[3], "bin", "python"), nil, 0o755)
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.EnsureReady()
		}()
	}
	wg.Wait()
	if len(executor.commands) != 2 {
		t.Fatalf("%d bootstrap commands, want 2", len(executor.commands))
	}
}

func TestTheProcessExecutorCapturesBothStreamsAndTheExitCode(t *testing.T) {
	dir := t.TempDir()
	r := ProcessExecutor{}.Exec([]string{"/bin/sh", "-c", "pwd; echo oops >&2; exit 3"}, dir, 10*time.Second)
	if r.Err != nil || r.ExitCode != 3 || strings.TrimSpace(r.Stdout) != dir || strings.TrimSpace(r.Stderr) != "oops" || r.TimedOut {
		t.Fatalf("%+v", r)
	}
	r = ProcessExecutor{}.Exec([]string{"/bin/sh", "-c", "sleep 30"}, dir, 200*time.Millisecond)
	if !r.TimedOut || r.ExitCode == 0 {
		t.Fatalf("a timed-out command: %+v", r)
	}
}

func assertError(t *testing.T, err error, status int, message string) {
	t.Helper()
	var domain *Error
	if !errors.As(err, &domain) {
		t.Fatalf("error %v (%T), want a *speech.Error", err, err)
	}
	if domain.Status != status || domain.Message != message {
		t.Fatalf("got %d %q, want %d %q", domain.Status, domain.Message, status, message)
	}
}
