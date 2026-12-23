package speech

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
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
	envs     [][]string
	next     Result
	// after runs once the command is recorded (to create the venv, as a real one would).
	after func([]string)
}

func (f *fakeExecutor) Exec(command, env []string, dir string, timeout time.Duration) Result {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.envs = append(f.envs, env)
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

// fakeTokens hands out token-1, then token-2 once that one is invalidated, and so on.
type fakeTokens struct {
	invalidated int
	failWith    error
}

func (f *fakeTokens) Token(context.Context) (string, error) {
	return fmt.Sprintf("token-%d", f.invalidated), f.failWith
}

func (f *fakeTokens) Invalidate() { f.invalidated++ }

func newService(t *testing.T) (*Service, *fakeExecutor, *fakeWorker) {
	t.Helper()
	executor, worker := &fakeExecutor{}, &fakeWorker{}
	return &Service{Home: filepath.Join(t.TempDir(), "speech"), Python: "python3",
		Registry: "https://registry.qits.example.test", Tokens: &fakeTokens{}, Executor: executor, Worker: worker}, executor, worker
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
	// No venv exists in the temp home, so it bootstraps (the one script) before transcribing.
	want := []string{"sh", filepath.Join(s.Home, "speech-home.sh"), "python3", s.Home}
	if len(executor.commands) != 1 || strings.Join(executor.commands[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("commands %q, want only %q", executor.commands, want)
	}
	if executor.dirs[0] != s.Home || executor.timeouts[0] != 20*time.Minute {
		t.Fatalf("the bootstrap ran in %q with %s", executor.dirs[0], executor.timeouts[0])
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

// buildsTheVenv is a bootstrap that leaves <home>/venv/bin/python behind, as the real
// script does on success.
func buildsTheVenv(command []string) {
	home := command[3]
	_ = os.MkdirAll(filepath.Join(home, "venv", "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(home, "venv", "bin", "python"), nil, 0o755)
}

func TestAnExistingVenvIsNotBootstrappedAgain(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = buildsTheVenv
	for range 3 {
		if _, err := s.Transcribe([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	if len(executor.commands) != 1 {
		t.Fatalf("bootstrapped %d commands over three requests, want the one script", len(executor.commands))
	}
}

func TestMaterializesTheWorkerScriptTheHomeScriptAndTheCheckClipIntoTheSpeechHome(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = buildsTheVenv
	files := map[string][]byte{"transcribe_worker.py": WorkerScript, "speech-home.sh": HomeScript, "check.wav": CheckClip}
	if _, err := s.Transcribe([]byte{1}); err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(s.Home, name))
		if err != nil {
			t.Fatalf("%s should be written into the speech home: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("the materialized %s is not the embedded one", name)
		}
		// Rewritten on every bootstrap check, even with the venv in place: a stale or edited
		// file does not survive.
		if err := os.WriteFile(filepath.Join(s.Home, name), []byte("stale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Transcribe([]byte{1}); err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		if got, _ := os.ReadFile(filepath.Join(s.Home, name)); !bytes.Equal(got, want) {
			t.Fatalf("the stale %s was not replaced", name)
		}
	}
	if len(executor.commands) != 1 {
		t.Fatalf("%d bootstraps", len(executor.commands))
	}
	// No temporary file is left beside them.
	entries, _ := os.ReadDir(s.Home)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("left behind %s", e.Name())
		}
	}
}

// The embedded clip is the 16 kHz mono PCM WAV speech-home.sh transcribes.
func TestTheCheckClipIsA16kHzMonoWAV(t *testing.T) {
	if len(CheckClip) < 44 || string(CheckClip[0:4]) != "RIFF" || string(CheckClip[8:12]) != "WAVE" {
		t.Fatal("check.wav is no RIFF/WAVE file")
	}
	if channels, rate := int(CheckClip[22])|int(CheckClip[23])<<8, int(CheckClip[24])|int(CheckClip[25])<<8|int(CheckClip[26])<<16; channels != 1 || rate != 16000 {
		t.Fatalf("check.wav has %d channels at %d Hz", channels, rate)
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

func TestAFailedBootstrapFailsTheRequestWithItsStderrTail(t *testing.T) {
	s, executor, worker := newService(t)
	executor.next = Result{ExitCode: 1, Stderr: strings.Repeat("x", 600) + "speech-home: the check failed\n"}
	_, err := s.Transcribe([]byte{1})
	want := "Failed to bootstrap the speech home: " +
		strings.Repeat("x", 500-len("speech-home: the check failed")) + "speech-home: the check failed"
	assertError(t, err, http.StatusInternalServerError, want)
	if len(executor.commands) != 1 || worker.lastWAV != "" {
		t.Fatal("the worker must not run after a failed bootstrap")
	}
	// The next request tries again.
	_, err = s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, want)
	if len(executor.commands) != 2 {
		t.Fatalf("%d bootstraps, want a retry", len(executor.commands))
	}
}

// A bootstrap killed on its timeout cannot clean up after itself: the service removes the
// half-built venv, so the next request does not find a venv/bin/python and skip the check.
func TestATimedOutBootstrapFailsTheRequestAndLeavesNoVenv(t *testing.T) {
	s, executor, _ := newService(t)
	executor.after = buildsTheVenv
	executor.next = Result{ExitCode: -1, TimedOut: true, Stderr: "slow"}
	_, err := s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, "Failed to bootstrap the speech home: slow")
	if _, err := os.Stat(filepath.Join(s.Home, "venv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unfinished venv is still there: %v", err)
	}
	for _, name := range []string{"transcribe_worker.py", "speech-home.sh", "check.wav"} {
		if _, err := os.Stat(filepath.Join(s.Home, name)); err != nil {
			t.Fatalf("%s went with the venv: %v", name, err)
		}
	}
}

func TestTheBootstrapDownloadsThroughThePlatformsCachesWithAFreshToken(t *testing.T) {
	s, executor, _ := newService(t)
	executor.next = Result{ExitCode: 1, Stderr: "nope: token-1"}
	err := s.EnsureReady()
	assertError(t, err, http.StatusInternalServerError, "Failed to bootstrap the speech home: nope: <token>")
	want := []string{
		"PIP_INDEX_URL=https://registry.qits.example.test/artifacts/pypi/pypi/simple",
		"HF_ENDPOINT=https://registry.qits.example.test/artifacts/huggingface/hf",
		"HF_TOKEN=token-1",
	}
	if !reflect.DeepEqual(executor.envs[0], want) {
		t.Fatalf("env %q, want %q", executor.envs[0], want)
	}
	if strings.Contains(strings.Join(executor.commands[0], " "), "token-1") {
		t.Fatalf("the token is an argument: %q", executor.commands[0])
	}
}

func TestWithoutATokenNothingIsBootstrapped(t *testing.T) {
	s, executor, _ := newService(t)
	s.Tokens = &fakeTokens{failWith: errors.New("the idp is away")}
	assertError(t, s.EnsureReady(), http.StatusInternalServerError, "Failed to bootstrap the speech home: the idp is away")
	if len(executor.commands) != 0 {
		t.Fatalf("ran %q", executor.commands)
	}
}

func TestABootstrapThatCannotStartFailsTheRequest(t *testing.T) {
	s, executor, _ := newService(t)
	executor.next = Result{ExitCode: -1, Err: errors.New("exec: \"sh\": executable file not found in $PATH")}
	_, err := s.Transcribe([]byte{1})
	assertError(t, err, http.StatusInternalServerError, `Failed to bootstrap the speech home: exec: "sh": executable file not found in $PATH`)
}

func TestAnInterpreterThatDoesNotExistFailsTheRequest(t *testing.T) {
	s, _, _ := newService(t)
	s.Executor = ProcessExecutor{}
	s.Python = filepath.Join(t.TempDir(), "no-such-python")
	_, err := s.Transcribe([]byte{1})
	var domain *Error
	if !errors.As(err, &domain) || domain.Status != http.StatusInternalServerError ||
		!strings.HasPrefix(domain.Message, "Failed to bootstrap the speech home: ") ||
		!strings.Contains(domain.Message, "no-such-python") {
		t.Fatalf("error %v", err)
	}
}

func TestWarmupBootstrapsAndSpawns(t *testing.T) {
	s, executor, worker := newService(t)
	s.Warmup()
	if len(executor.commands) != 1 || worker.spawned != 1 {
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
		buildsTheVenv(command)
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
	if len(executor.commands) != 1 {
		t.Fatalf("%d bootstrap commands, want 1", len(executor.commands))
	}
}

func TestTheProcessExecutorCapturesBothStreamsAndTheExitCode(t *testing.T) {
	dir := t.TempDir()
	r := ProcessExecutor{}.Exec([]string{"/bin/sh", "-c", "pwd; echo $GREETING >&2; exit 3"}, []string{"GREETING=oops"}, dir, 10*time.Second)
	if r.Err != nil || r.ExitCode != 3 || strings.TrimSpace(r.Stdout) != dir || strings.TrimSpace(r.Stderr) != "oops" || r.TimedOut {
		t.Fatalf("%+v", r)
	}
	r = ProcessExecutor{}.Exec([]string{"/bin/sh", "-c", "sleep 30"}, nil, dir, 200*time.Millisecond)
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
