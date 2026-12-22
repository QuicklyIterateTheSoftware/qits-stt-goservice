package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-stt-goservice/internal/speech"
	"qits.wohlben.eu/qits-stt-goservice/internal/testkit"
)

// The stories (TranscriptionBootstrapIT, ResidentEngineIT, EngineFailureIT and
// SpeechHomeBootstrapIT in the Java service): the service runs as main runs it, with a
// speech home pre-seeded with the recording stand-in engine, and every claim is read
// out of the engine's own recording, not believed. They run in the Java order against
// ONE service and ONE engine, because "the engine stays warm" is a claim across them.
func TestStories(t *testing.T) {
	idp, engine := environment(t, testkit.EngineOptions{})
	a := serve(t)
	admin := testkit.Bearer(idp.Person(t, "qits:admin"))
	transcribe := func(t *testing.T) reply {
		t.Helper()
		return call(t, http.MethodPost, a.plain+route, clipBody(testkit.Clip()),
			"Authorization", admin, "Content-Type", "application/json")
	}
	assertGone := func(t *testing.T, staged testkit.Staged) {
		t.Helper()
		if _, err := os.Stat(staged.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the staged recording %s is still there: %v", staged.Path, err)
		}
	}

	ok := t.Run("a clip is handed to the resident engine and the answer comes back", func(t *testing.T) {
		before := engine.Mark()
		if r := call(t, http.MethodGet, a.plain+"/stt/q/health/ready", ""); r.status != http.StatusOK {
			t.Fatalf("ready: %d", r.status)
		}
		r := transcribe(t)
		if r.status != http.StatusOK || r.body != `{"text":"`+testkit.Transcript+`"}` {
			t.Fatalf("%d %s", r.status, r.body)
		}
		// One request, exactly one spawn and exactly one transcription.
		if got, want := engine.CallsSince(before), []string{testkit.Spawned(), testkit.Transcribed(testkit.Text)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("calls %q, want %q", got, want)
		}
		// Spawned with the worker script materialized under the speech home, byte for
		// byte the one the binary carries.
		if got, want := engine.ArgvOf(testkit.Spawn), []string{"spawn", engine.Script()}; !reflect.DeepEqual(got, want) {
			t.Fatalf("spawn argv %q, want %q", got, want)
		}
		if script, err := os.ReadFile(engine.Script()); err != nil || !bytes.Equal(script, speech.WorkerScript) {
			t.Fatalf("the materialized worker script is not the embedded one (%v)", err)
		}
		// Asked once, by a WAV path under <home>/tmp, holding the whole recording.
		staged := engine.StagedSince(before)
		if len(staged) != 1 {
			t.Fatalf("staged %d clips", len(staged))
		}
		if filepath.Dir(staged[0].Path) != filepath.Join(engine.Home, "tmp") || !strings.HasSuffix(staged[0].Path, ".wav") {
			t.Fatalf("staged at %s", staged[0].Path)
		}
		if staged[0].Bytes != testkit.ClipBytes {
			t.Fatalf("the engine saw %d bytes, want %d", staged[0].Bytes, testkit.ClipBytes)
		}
		assertGone(t, staged[0])
		// The generated name never reaches the answer.
		if strings.Contains(r.body, staged[0].GeneratedID()) {
			t.Fatal("the staging id leaked into the answer")
		}
	})
	if !ok {
		t.FailNow()
	}

	t.Run("neither a stranger nor nonsense reaches the engine", func(t *testing.T) {
		before := engine.Mark()
		clip := clipBody(testkit.Clip())
		for _, c := range []struct {
			name, body string
			headers    []string
			status     int
			message    string
		}{
			{"no credential", clip, []string{"Content-Type", "application/json"}, 401, ""},
			{"forged identity headers", clip, []string{"Content-Type", "application/json", "X-Qits-User", "alice", "X-Qits-Roles", "qits:admin"}, 401, ""},
			{"an untrusted key", clip, []string{"Content-Type", "application/json", "Authorization", testkit.Bearer(idp.Foreign(t, "qits:admin"))}, 401, ""},
			{"a reader", clip, []string{"Content-Type", "application/json", "Authorization", testkit.Bearer(idp.Person(t, "qits:reader"))}, 403, ""},
			{"not JSON", "this is not a request body", []string{"Content-Type", "text/plain", "Authorization", admin}, 415, ""},
			{"no clip", clipBody(""), []string{"Content-Type", "application/json", "Authorization", admin}, 400, "must not be blank"},
			{"not base64", clipBody("!!! not base64 !!!"), []string{"Content-Type", "application/json", "Authorization", admin}, 400, `"message":"audioBase64 is not valid base64"`},
		} {
			r := call(t, http.MethodPost, a.plain+route, c.body, c.headers...)
			if r.status != c.status || !strings.Contains(r.body, c.message) {
				t.Fatalf("%s: %d %s", c.name, r.status, r.body)
			}
		}
		if calls := engine.CallsSince(before); len(calls) != 0 {
			t.Fatalf("a refused request must reach no child process at all: %q", calls)
		}
	})

	t.Run("the engine stays warm, and a second clip is not a second engine", func(t *testing.T) {
		before := engine.Mark()
		for range 2 {
			if r := transcribe(t); r.status != http.StatusOK {
				t.Fatalf("%d %s", r.status, r.body)
			}
		}
		if got, want := engine.CallsSince(before), []string{testkit.Transcribed(testkit.Text), testkit.Transcribed(testkit.Text)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("two clips must cost two transcriptions and no second engine: %q", got)
		}
		staged := engine.StagedSince(before)
		if len(staged) != 2 || staged[0].Path == staged[1].Path {
			t.Fatalf("each clip is staged in its own file: %v", staged)
		}
		for _, s := range staged {
			assertGone(t, s)
		}
	})

	t.Run("an engine that goes away is replaced", func(t *testing.T) {
		defer engine.Disarm(t)
		before := engine.Mark()
		engine.Arm(t, testkit.Once, testkit.Die)
		if r := transcribe(t); r.status != http.StatusOK || !strings.Contains(r.body, testkit.Transcript) {
			t.Fatalf("%d %s", r.status, r.body)
		}
		want := []string{testkit.Transcribed(testkit.Exit), testkit.Spawned(), testkit.Transcribed(testkit.Text)}
		if got := engine.CallsSince(before); !reflect.DeepEqual(got, want) {
			t.Fatalf("a dead worker must cost exactly one respawn and one retry: %q", got)
		}
		staged := engine.StagedSince(before)
		if len(staged) != 2 || staged[0].Path != staged[1].Path {
			t.Fatalf("the retry must re-ask the SAME staged clip: %v", staged)
		}
		assertGone(t, staged[0])
	})

	t.Run("an engine that refuses a clip is left alone", func(t *testing.T) {
		defer engine.Disarm(t)
		before := engine.Mark()
		engine.Arm(t, testkit.Once, testkit.Refuse)
		r := transcribe(t)
		if r.status != http.StatusInternalServerError || r.body != `{"message":"Transcription failed: `+testkit.EngineError+`"}` {
			t.Fatalf("%d %s", r.status, r.body)
		}
		if got := engine.CallsSince(before); !reflect.DeepEqual(got, []string{testkit.Transcribed(testkit.Error)}) {
			t.Fatalf("no respawn: %q", got)
		}
		staged := engine.StagedSince(before)
		if len(staged) != 1 {
			t.Fatalf("the clip is offered exactly once: %v", staged)
		}
		assertGone(t, staged[0])
	})

	t.Run("an engine that keeps breaking the protocol is given up on", func(t *testing.T) {
		defer engine.Disarm(t)
		before := engine.Mark()
		engine.Arm(t, testkit.Always, testkit.Garbage)
		r := transcribe(t)
		if r.status != http.StatusInternalServerError || !strings.Contains(r.body, "Transcription worker failed") {
			t.Fatalf("%d %s", r.status, r.body)
		}
		want := []string{testkit.Transcribed(testkit.NotJSON), testkit.Spawned(), testkit.Transcribed(testkit.NotJSON)}
		if got := engine.CallsSince(before); !reflect.DeepEqual(got, want) {
			t.Fatalf("one clip, offered to two engines, then given up: %q", got)
		}
		staged := engine.StagedSince(before)
		if len(staged) != 2 {
			t.Fatalf("staged %v", staged)
		}
		assertGone(t, staged[0])
		// Disarmed, the next clip spawns a fresh engine (the babbling one was stopped).
		engine.Disarm(t)
		mark := engine.Mark()
		if r := transcribe(t); r.status != http.StatusOK {
			t.Fatalf("after the fault: %d %s", r.status, r.body)
		}
		if got := engine.CallsSince(mark); !reflect.DeepEqual(got, []string{testkit.Spawned(), testkit.Transcribed(testkit.Text)}) {
			t.Fatalf("after the fault: %q", got)
		}
	})

	t.Run("a speech home with no engine in it refuses out loud", func(t *testing.T) {
		defer engine.Reseed(t)
		before := engine.Mark()
		engine.Unseed(t)
		r := transcribe(t)
		if r.status != http.StatusInternalServerError ||
			!strings.Contains(r.body, "Failed to bootstrap the speech home") || !strings.Contains(r.body, testkit.NoPython) {
			t.Fatalf("%d %s", r.status, r.body)
		}
		// One call, the venv attempt: no pip install (nothing reached PyPI), no engine.
		if got := engine.CallsSince(before); !reflect.DeepEqual(got, []string{testkit.VenvAttempted()}) {
			t.Fatalf("the venv step must fail loudly and stop: %q", got)
		}
		engine.Reseed(t)
		if r := transcribe(t); r.status != http.StatusOK {
			t.Fatalf("%d %s", r.status, r.body)
		}
		// The warm engine survived the failed bootstrap in front of it: no spawn.
		if got, want := engine.CallsSince(before), []string{testkit.VenvAttempted(), testkit.Transcribed(testkit.Text)}; !reflect.DeepEqual(got, want) {
			t.Fatalf("calls %q, want %q", got, want)
		}
		staged := engine.StagedSince(before)
		if len(staged) != 1 {
			t.Fatalf("only the second request ever staged anything: %v", staged)
		}
		assertGone(t, staged[0])
	})
}

// A fresh volume: the real speech-home.sh runs against the stand-ins (the host interpreter
// builds the venv, pip installs nothing, the fetch downloads nothing), checks the home by
// having the engine transcribe check.wav, and the engine is spawned and answers. A second
// clip bootstraps nothing.
func TestAFreshSpeechHomeIsBootstrappedOnce(t *testing.T) {
	idp, engine := environment(t, testkit.EngineOptions{Unseeded: true, HostPythonBuilds: true})
	a := serve(t)
	admin := testkit.Bearer(idp.Person(t, "qits:desk"))
	for range 2 {
		r := call(t, http.MethodPost, a.plain+route, clipBody(testkit.Clip()), "Authorization", admin, "Content-Type", "application/json")
		if r.status != http.StatusOK {
			t.Fatalf("%d %s", r.status, r.body)
		}
	}
	want := append(testkit.Bootstrapped(),
		testkit.Spawned(),
		testkit.Transcribed(testkit.Text),
		testkit.Transcribed(testkit.Text),
	)
	if got := engine.CallsSince(0); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
	// The pins are in the model cache the worker reads (HF_HOME unset: <home>/huggingface).
	ref := filepath.Join(engine.Home, "huggingface", "hub", "models--istupakov--parakeet-tdt-0.6b-v2-onnx", "refs", "main")
	if got, err := os.ReadFile(ref); err != nil || string(got) != "adf8a747f5575a5305f17542fba5c695b2adea18" {
		t.Fatalf("%s: %q %v", ref, got, err)
	}
}

// QITS_SPEECH_WARMUP_ON_START=true bootstraps and spawns at start, before any request.
func TestWarmupOnStartSpawnsTheEngineBeforeTheFirstRequest(t *testing.T) {
	idp, engine := environment(t, testkit.EngineOptions{Unseeded: true, HostPythonBuilds: true})
	t.Setenv("QITS_SPEECH_WARMUP_ON_START", "true")
	a := serve(t)
	booted := len(testkit.Bootstrapped())
	waitFor(t, "the warm engine", func() bool {
		calls := engine.CallsSince(0)
		return len(calls) == booted+1 && calls[booted] == testkit.Spawned()
	})
	r := call(t, http.MethodPost, a.plain+route, clipBody(testkit.Clip()),
		"Authorization", testkit.Bearer(idp.Person(t, "qits:admin")), "Content-Type", "application/json")
	if r.status != http.StatusOK {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if got := engine.CallsSince(booted + 1); !reflect.DeepEqual(got, []string{testkit.Transcribed(testkit.Text)}) {
		t.Fatalf("the first request spawned again: %q", got)
	}
}

// A failed warmup only logs: the service serves, and the request that follows reports
// the bootstrap failure itself.
func TestAFailedWarmupDoesNotStopTheService(t *testing.T) {
	idp, engine := environment(t, testkit.EngineOptions{Unseeded: true})
	t.Setenv("QITS_SPEECH_WARMUP_ON_START", "true")
	a := serve(t)
	waitFor(t, "the warmup attempt", func() bool { return len(engine.CallsSince(0)) >= 1 })
	time.Sleep(50 * time.Millisecond)
	if r := call(t, http.MethodGet, a.plain+"/stt/q/health/ready", ""); r.status != http.StatusOK {
		t.Fatalf("ready: %d", r.status)
	}
	r := call(t, http.MethodPost, a.plain+route, clipBody(testkit.Clip()),
		"Authorization", testkit.Bearer(idp.Person(t, "qits:admin")), "Content-Type", "application/json")
	if r.status != http.StatusInternalServerError || !strings.Contains(r.body, testkit.NoPython) {
		t.Fatalf("%d %s", r.status, r.body)
	}
}
