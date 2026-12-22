package speech

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// stageWorker writes a /bin/sh stand-in at <home>/venv/bin/python. It records each
// spawn into <home>/spawns (one line per spawn) and runs body after the greeting
// (greeting replaces the default {"ready": true}).
func stageWorker(t *testing.T, greeting, body string) *Worker {
	t.Helper()
	home := filepath.Join(t.TempDir(), "speech")
	if greeting == "" {
		greeting = `echo '{"ready": true}'`
	}
	script := "#!/bin/sh\nhome=${0%/venv/bin/python}\necho \"$1\" >> \"$home/spawns\"\n" + greeting + "\n" + body + "\n"
	path := filepath.Join(home, "venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Home: home, StartTimeout: 5 * time.Second, TranscribeTimeout: 5 * time.Second}
	t.Cleanup(w.Stop)
	return w
}

func spawns(t *testing.T, w *Worker) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.Home, "spawns"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(raw))
}

// answering is a worker that echoes each path back inside its transcript.
const answering = `while IFS= read -r wav; do [ -n "$wav" ] || continue; echo "{\"text\": \"  heard $wav  \"}"; done`

func TestTheWorkerIsSpawnedOnceWithTheScriptAndAnswersEachClip(t *testing.T) {
	w := stageWorker(t, "", answering)
	for i := range 3 {
		text, err := w.Transcribe("/clips/" + strconv.Itoa(i) + ".wav")
		if err != nil {
			t.Fatal(err)
		}
		if want := "heard /clips/" + strconv.Itoa(i) + ".wav"; text != want {
			t.Fatalf("text %q, want %q (stripped)", text, want)
		}
	}
	if got := spawns(t, w); len(got) != 1 || got[0] != filepath.Join(w.Home, "transcribe_worker.py") {
		t.Fatalf("spawns %q, want one with the script", got)
	}
}

func TestTheWorkerRunsInTheSpeechHome(t *testing.T) {
	w := stageWorker(t, "", `while IFS= read -r wav; do echo "{\"text\": \"$(pwd)\"}"; done`)
	text, err := w.Transcribe("x.wav")
	if err != nil {
		t.Fatal(err)
	}
	if text != w.Home {
		t.Fatalf("cwd %q, want %q", text, w.Home)
	}
}

func TestAWorkerErrorFailsTheRequestWithoutARespawn(t *testing.T) {
	w := stageWorker(t, "", `while IFS= read -r wav; do echo '{"error": "bad wav"}'; done`)
	_, err := w.Transcribe("a.wav")
	assertError(t, err, http.StatusInternalServerError, "Transcription failed: bad wav")
	if got := spawns(t, w); len(got) != 1 {
		t.Fatalf("spawned %d times, want 1: the worker survived its refusal", len(got))
	}
	// {"error": null} is no error: the text is read (and missing, so empty).
	w2 := stageWorker(t, "", `while IFS= read -r wav; do echo '{"error": null}'; done`)
	if text, err := w2.Transcribe("a.wav"); err != nil || text != "" {
		t.Fatalf("text %q, err %v", text, err)
	}
}

// A worker that died mid-request is respawned and the clip retried once.
func TestADeadWorkerIsRespawnedAndTheClipRetried(t *testing.T) {
	w := stageWorker(t, "", `
n=$(wc -l < "$home/spawns")
read -r wav
if [ "$n" -eq 1 ]; then exit 0; fi
echo '{"text": "second life"}'
`)
	text, err := w.Transcribe("a.wav")
	if err != nil || text != "second life" {
		t.Fatalf("text %q, err %v", text, err)
	}
	if got := spawns(t, w); len(got) != 2 {
		t.Fatalf("spawned %d times, want 2", len(got))
	}
}

// A worker that died between requests is noticed and replaced before the next one.
func TestAWorkerThatExitedBetweenRequestsIsReplaced(t *testing.T) {
	w := stageWorker(t, "", `read -r wav; echo '{"text": "one"}'; exit 0`)
	if text, err := w.Transcribe("a.wav"); err != nil || text != "one" {
		t.Fatalf("text %q, err %v", text, err)
	}
	w.mu.Lock()
	p := w.proc
	w.mu.Unlock()
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not exit")
	}
	if text, err := w.Transcribe("b.wav"); err != nil || text != "one" {
		t.Fatalf("text %q, err %v", text, err)
	}
	if got := spawns(t, w); len(got) != 2 {
		t.Fatalf("spawned %d times, want 2", len(got))
	}
}

func TestAWorkerThatBabblesIsRespawnedAndTheClipRetried(t *testing.T) {
	w := stageWorker(t, "", `
n=$(wc -l < "$home/spawns")
while IFS= read -r wav; do
  if [ "$n" -eq 1 ]; then echo 'UserWarning: not json'; else echo '{"text": "clean"}'; fi
done
`)
	text, err := w.Transcribe("a.wav")
	if err != nil || text != "clean" {
		t.Fatalf("text %q, err %v", text, err)
	}
}

func TestAWorkerThatFailsTwiceFailsTheRequest(t *testing.T) {
	w := stageWorker(t, "", `read -r wav; exit 0`)
	_, err := w.Transcribe("a.wav")
	assertError(t, err, http.StatusInternalServerError, "Transcription worker failed: speech worker exited (stdout closed)")
	if got := spawns(t, w); len(got) != 2 {
		t.Fatalf("spawned %d times, want 2 (one respawn per request)", len(got))
	}
	if w.proc != nil {
		t.Fatal("the failed worker is stopped")
	}
}

// A wedged worker (no answer within the budget) is killed, respawned and retried.
func TestAWedgedWorkerIsKilledAndRespawned(t *testing.T) {
	w := stageWorker(t, "", `
n=$(wc -l < "$home/spawns")
while IFS= read -r wav; do
  if [ "$n" -eq 1 ]; then sleep 60; fi
  echo '{"text": "unwedged"}'
done
`)
	w.TranscribeTimeout = 300 * time.Millisecond
	start := time.Now()
	text, err := w.Transcribe("a.wav")
	if err != nil || text != "unwedged" {
		t.Fatalf("text %q, err %v", text, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestAWorkerThatStaysWedgedFailsTheRequestWithTheTimeout(t *testing.T) {
	w := stageWorker(t, "", `while IFS= read -r wav; do sleep 60; done`)
	w.TranscribeTimeout = 200 * time.Millisecond
	_, err := w.Transcribe("a.wav")
	assertError(t, err, http.StatusInternalServerError, "Transcription worker failed: no answer from the speech worker within 200ms")
}

func TestAWorkerThatNeverGreetsFailsToStart(t *testing.T) {
	for name, c := range map[string]struct{ greeting, want string }{
		"exits":       {`exit 1`, "Failed to start the transcription worker: speech worker exited (stdout closed)"},
		"not ready":   {`echo '{"ready": false}'`, `Failed to start the transcription worker: unexpected worker greeting: {"ready": false}`},
		"no greeting": {`echo '{"hello": 1}'`, `Failed to start the transcription worker: unexpected worker greeting: {"hello": 1}`},
		"silent":      {`sleep 60`, "Failed to start the transcription worker: no answer from the speech worker within 200ms"},
	} {
		t.Run(name, func(t *testing.T) {
			w := stageWorker(t, c.greeting, answering)
			w.StartTimeout = 200 * time.Millisecond
			_, err := w.Transcribe("a.wav")
			assertError(t, err, http.StatusInternalServerError, c.want)
			if w.proc != nil {
				t.Fatal("a worker that failed to start is not kept")
			}
		})
	}
}

func TestNoVenvMeansTheWorkerCannotStart(t *testing.T) {
	w := &Worker{Home: t.TempDir()}
	_, err := w.Transcribe("a.wav")
	var domain *Error
	if !asDomain(err, &domain) || !strings.HasPrefix(domain.Message, "Failed to start the transcription worker: ") {
		t.Fatalf("error %v", err)
	}
}

// Requests are serialized: answers never cross.
func TestConcurrentRequestsAreSerialized(t *testing.T) {
	w := stageWorker(t, "", `while IFS= read -r wav; do sleep 0.02; echo "{\"text\": \"$wav\"}"; done`)
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			clip := "clip-" + strconv.Itoa(i)
			if text, err := w.Transcribe(clip); err != nil || text != clip {
				errs <- clip + " -> " + text
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if got := spawns(t, w); len(got) != 1 {
		t.Fatalf("spawned %d times", len(got))
	}
}

// The worker's stderr is drained, so a chatty model load never blocks it on a full pipe.
func TestAChattyWorkerDoesNotBlockOnStderr(t *testing.T) {
	w := stageWorker(t, `i=0; while [ $i -lt 2000 ]; do echo "loading layer $i of the parakeet model, padding padding padding" >&2; i=$((i+1)); done; echo '{"ready": true}'`,
		`while IFS= read -r wav; do i=0; while [ $i -lt 2000 ]; do echo "warn $i padding padding padding padding" >&2; i=$((i+1)); done; echo '{"text": "fine"}'; done`)
	for range 2 {
		if text, err := w.Transcribe("a.wav"); err != nil || text != "fine" {
			t.Fatalf("text %q, err %v", text, err)
		}
	}
}

func TestStopEndsTheWorkerAndTheNextRequestSpawnsANewOne(t *testing.T) {
	w := stageWorker(t, "", answering)
	if err := w.EnsureProcess(); err != nil {
		t.Fatal(err)
	}
	p := w.proc
	w.Stop()
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not exit on Stop")
	}
	if _, err := w.Transcribe("a.wav"); err != nil {
		t.Fatal(err)
	}
	if got := spawns(t, w); len(got) != 2 {
		t.Fatalf("spawned %d times", len(got))
	}
}

// A worker that ignores SIGTERM is killed anyway.
func TestAWorkerThatIgnoresTermIsKilled(t *testing.T) {
	w := stageWorker(t, `trap '' TERM; echo '{"ready": true}'`, `while true; do sleep 0.05; done`)
	if err := w.EnsureProcess(); err != nil {
		t.Fatal(err)
	}
	p := w.proc
	w.Stop()
	select {
	case <-p.exited:
	case <-time.After(killGrace + 5*time.Second):
		t.Fatal("the worker outlived SIGKILL")
	}
}

func TestTheProtocolReadsLikeJackson(t *testing.T) {
	for line, want := range map[string]bool{
		`{"ready": true}`:      true,
		`{"ready": "true"}`:    true,
		`{"ready": 1}`:         true,
		`{"ready": 0}`:         false,
		`{"ready": "yes"}`:     false,
		`{"ready": true} junk`: true,
		`[true]`:               false,
	} {
		if got := checkGreeting(line) == nil; got != want {
			t.Errorf("%s: ready %v, want %v", line, got, want)
		}
	}
	if asText(nil) != "" || asText(true) != "true" {
		t.Fatal("asText")
	}
}

func asDomain(err error, target **Error) bool {
	d, ok := err.(*Error)
	if ok {
		*target = d
	}
	return ok
}

// The worker runs offline, always: speech-home.sh prepared the home, and online the
// unchanged worker would re-resolve `main` to the hub's current, broken upload. HF_HOME
// defaults to <home>/huggingface, where the script put the models, and an HF_HOME already
// set is left alone.
func TestTheWorkerRunsOfflineWithTheHomesModelCache(t *testing.T) {
	const reporting = `echo "{\"text\": \"$HF_HUB_OFFLINE $HF_HOME\"}"; while IFS= read -r wav; do :; done`
	t.Run("HF_HOME unset", func(t *testing.T) {
		t.Setenv("HF_HOME", "")
		os.Unsetenv("HF_HOME")
		t.Setenv("HF_HUB_OFFLINE", "0")
		w := stageWorker(t, `echo '{"ready": true}'; IFS= read -r wav`, reporting)
		text, err := w.Transcribe("/clips/a.wav")
		if err != nil {
			t.Fatal(err)
		}
		if want := "1 " + filepath.Join(w.Home, "huggingface"); text != want {
			t.Fatalf("worker env %q, want %q", text, want)
		}
	})
	t.Run("HF_HOME set", func(t *testing.T) {
		t.Setenv("HF_HOME", "/models")
		w := stageWorker(t, `echo '{"ready": true}'; IFS= read -r wav`, reporting)
		text, err := w.Transcribe("/clips/a.wav")
		if err != nil {
			t.Fatal(err)
		}
		if text != "1 /models" {
			t.Fatalf("worker env %q, want %q", text, "1 /models")
		}
	})
}
