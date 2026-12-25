package testkit

import (
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// What the stand-in engine answers, each spelled once so the assertions read the same
// words (StoryTarget in the Java service).
const (
	// Transcript is what a story engine transcribes every clip to.
	Transcript = "the release train leaves at nine"
	// EngineError is the engine's own refusal of a clip ({"error": …}).
	EngineError = "the audio could not be decoded"
	// EngineNoise is a library warning on the protocol pipe.
	EngineNoise = "UserWarning: onnxruntime is falling back to CPU"
	// NoPython is the refusing host interpreter's last words on stderr.
	NoPython = "there is no python on this host"
	// CheckTranscript is what the engine transcribes speech-home.sh's check clip to: the words
	// the real Parakeet hears in check.wav, which the script requires.
	CheckTranscript = "And so, my fellow Americans, ask not what your country can do for you, ask what you can do for your country."
)

// The armed faults and how long they stay armed.
const (
	Once   = "once:"
	Always = "always:"
	// Die makes the engine exit instead of answering.
	Die = "die"
	// Refuse makes the engine answer {"error": EngineError}.
	Refuse = "error"
	// Garbage makes the engine answer EngineNoise, which is no JSON.
	Garbage = "garbage"
)

// How a recorded call was answered: the half of a label an HTTP status is.
const (
	Running = "running"
	Text    = "text"
	Error   = "error"
	NotJSON = "not json"
	Exit    = "exit"
)

// The summaries a recorded call renders as.
const (
	Spawn      = "spawn venv/bin/python transcribe_worker.py"
	Transcribe = "transcribe tmp/{id}.wav"
)

// Spawned is the label of the one spawn: the engine is spawned with the script, and
// stays up.
func Spawned() string { return Spawn + " -> " + Running }

// Transcribed is the label of one transcription answered as answer.
func Transcribed(answer string) string { return Transcribe + " -> " + answer }

// VenvAttempted is the label of the refusing host interpreter's one call.
func VenvAttempted() string { return "python3 -m venv venv -> 1" }

// Bootstrapped are the labels of a passing speech-home.sh run against the building host
// interpreter: the venv, the pip install, the model fetch (the engine does nothing with -c),
// and the check, one spawn of the engine handed check.wav and then EOF.
func Bootstrapped() []string {
	return []string{
		"python3 -m venv venv -> 0",
		"pip install --quiet --no-cache-dir onnx-asr[cpu,hub]==0.13.0 huggingface_hub==2.8.0 -> 0",
		"fetch -> 0",
		Spawned(),
		"check check.wav -> " + Text,
	}
}

// EngineOptions say how a speech home is staged.
type EngineOptions struct {
	// Transcript is what the engine answers; testkit.Transcript when empty.
	Transcript string
	// Unseeded stages no venv: the first request bootstraps one.
	Unseeded bool
	// HostPythonBuilds makes the host interpreter build a stand-in venv (the engine at
	// venv/bin/python and a pip that installs nothing) instead of refusing.
	HostPythonBuilds bool
}

// Engine is a staged speech home (StoryEngine and ContractEngine in the Java service):
// a resident worker stand-in at <home>/venv/bin/python speaking the worker protocol,
// and a host interpreter stand-in at <home>/host/python3. Both are /bin/sh and both
// RECORD what they were asked and how they answered, into <home>/engine/results.log,
// one `<who>TAB<answer>TAB<verb>TAB<arg>…` line per call.
type Engine struct {
	Home string
}

// StageEngine prepares a speech home under t's temporary directory.
func StageEngine(t testing.TB, o EngineOptions) *Engine {
	t.Helper()
	if o.Transcript == "" {
		o.Transcript = Transcript
	}
	e := &Engine{Home: filepath.Join(t.TempDir(), "speech")}
	engine := strings.NewReplacer("@TRANSCRIPT@", o.Transcript, "@CHECK@", CheckTranscript,
		"@ERROR@", EngineError, "@NOISE@", EngineNoise).Replace(engineScript)
	write(t, filepath.Join(e.Home, "engine", "python.template"), engine)
	write(t, filepath.Join(e.Home, "engine", "pip.template"), pipScript)
	if !o.Unseeded {
		write(t, e.ResidentPython(), engine)
	}
	host := hostRefusing
	if o.HostPythonBuilds {
		host = hostBuilding
	}
	write(t, e.HostPython(), strings.ReplaceAll(host, "@NO_PYTHON@", NoPython))
	return e
}

// HostPython is the interpreter QITS_SPEECH_PYTHON is pointed at.
func (e *Engine) HostPython() string { return filepath.Join(e.Home, "host", "python3") }

// ResidentPython is the worker's executable, where the service runs it.
func (e *Engine) ResidentPython() string { return filepath.Join(e.Home, "venv", "bin", "python") }

// Script is the worker script the service materialized under the home.
func (e *Engine) Script() string { return filepath.Join(e.Home, "transcribe_worker.py") }

// ResultLog is the recording.
func (e *Engine) ResultLog() string { return filepath.Join(e.Home, "engine", "results.log") }

// Arm arms the engine's next answer (Once) or every answer (Always) with fault. The
// engine reads it when it is handed a clip, so arming is a write and never a restart.
func (e *Engine) Arm(t testing.TB, duration, fault string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.Home, "engine", "mode"), []byte(duration+fault), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Disarm clears any armed fault.
func (e *Engine) Disarm(t testing.TB) {
	t.Helper()
	if err := os.Remove(filepath.Join(e.Home, "engine", "mode")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// Unseed moves the resident engine out of the way: the home is then one a deployment
// with a fresh volume starts with. A rename, so a running worker (a shell reading its
// script through an open descriptor) is undisturbed, and out of the venv, which a failed
// bootstrap removes.
func (e *Engine) Unseed(t testing.TB) {
	t.Helper()
	if err := os.Rename(e.ResidentPython(), e.parked()); err != nil {
		t.Fatal(err)
	}
}

// Reseed puts it back; idempotent.
func (e *Engine) Reseed(t testing.TB) {
	t.Helper()
	if _, err := os.Stat(e.parked()); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(e.ResidentPython()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.parked(), e.ResidentPython()); err != nil {
		t.Fatal(err)
	}
}

func (e *Engine) parked() string { return filepath.Join(e.Home, "engine", "python.parked") }

// Mark is how many calls are recorded so far: a test's starting line.
func (e *Engine) Mark() int { return len(e.recorded()) }

// CallsSince are the labels of every call recorded since mark.
func (e *Engine) CallsSince(mark int) []string {
	labels := []string{}
	lines := e.recorded()
	for _, fields := range lines[min(mark, len(lines)):] {
		labels = append(labels, e.label(fields))
	}
	return labels
}

// Staged is one clip as the engine saw it: the path read off its pipe and the size
// the path had when the engine looked.
type Staged struct {
	Path  string
	Bytes int64
}

// GeneratedID is the generated half of the staged name.
func (s Staged) GeneratedID() string { return strings.TrimSuffix(filepath.Base(s.Path), ".wav") }

// StagedSince are the clips the engine was handed since mark.
func (e *Engine) StagedSince(mark int) []Staged {
	var staged []Staged
	lines := e.recorded()
	for _, fields := range lines[min(mark, len(lines)):] {
		if len(fields) >= 5 && fields[0] == "engine" && fields[2] == "transcribe" {
			n, _ := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64)
			staged = append(staged, Staged{Path: fields[3], Bytes: n})
		}
	}
	return staged
}

// ArgvOf is the whole argv of the last recorded call whose summary is summary.
func (e *Engine) ArgvOf(summary string) []string {
	var found []string
	for _, fields := range e.recorded() {
		if e.summarize(fields) == summary {
			found = fields[2:]
		}
	}
	return found
}

func (e *Engine) label(fields []string) string { return e.summarize(fields) + " -> " + fields[1] }

// summarize turns a recorded line into the sentence a reader needs, relative to the
// home and with the generated staging id templated.
func (e *Engine) summarize(fields []string) string {
	argv := fields[2:]
	switch fields[0] {
	case "host-python", "pip":
		parts := []string{map[string]string{"host-python": "python3", "pip": "pip"}[fields[0]]}
		for _, a := range argv {
			parts = append(parts, e.relativize(a))
		}
		return strings.Join(parts, " ")
	}
	if len(argv) < 2 {
		return strings.Join(argv, " ")
	}
	switch argv[0] {
	case "spawn":
		return "spawn venv/bin/python " + e.relativize(argv[1])
	case "transcribe", "check":
		return argv[0] + " " + e.relativize(argv[1])
	}
	return argv[0]
}

var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

func (e *Engine) relativize(token string) string {
	return uuidPattern.ReplaceAllString(strings.TrimPrefix(token, e.Home+"/"), "{id}")
}

// recorded is the recording's complete lines, split on tabs. An unterminated tail is
// dropped: a stand-in may be appending while this reads.
func (e *Engine) recorded() [][]string {
	raw, err := os.ReadFile(e.ResultLog())
	if err != nil {
		return nil
	}
	text := string(raw)
	last := strings.LastIndexByte(text, '\n')
	if last < 0 {
		return nil
	}
	var lines [][]string
	for _, line := range strings.Split(text[:last], "\n") {
		if fields := strings.Split(line, "\t"); len(fields) >= 2 {
			lines = append(lines, fields)
		}
	}
	return lines
}

func write(t testing.TB, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// WAV is a silent 16-bit mono PCM WAV of samples samples at sampleRate.
func WAV(sampleRate, samples int) []byte {
	data := samples * 2
	wav := make([]byte, 0, 44+data)
	le := binary.LittleEndian
	wav = append(wav, "RIFF"...)
	wav = le.AppendUint32(wav, uint32(36+data))
	wav = append(wav, "WAVE"...)
	wav = append(wav, "fmt "...)
	wav = le.AppendUint32(wav, 16)                   // the fmt chunk's size, for PCM
	wav = le.AppendUint16(wav, 1)                    // PCM
	wav = le.AppendUint16(wav, 1)                    // mono
	wav = le.AppendUint32(wav, uint32(sampleRate))   // sample rate
	wav = le.AppendUint32(wav, uint32(sampleRate*2)) // byte rate
	wav = le.AppendUint16(wav, 2)                    // block align
	wav = le.AppendUint16(wav, 16)                   // bits per sample
	wav = append(wav, "data"...)
	wav = le.AppendUint32(wav, uint32(data))
	return append(wav, make([]byte, data)...)
}

// ClipBytes is the size of Clip: a quarter second at 16 kHz.
const ClipBytes = 44 + 4000*2

// Clip is the recording a story sends, base64 as the browser posts it.
func Clip() string { return base64.StdEncoding.EncodeToString(WAV(16_000, 4000)) }

// engineScript is the resident worker's stand-in. It derives the home from $0, records
// every call, answers {"ready": true} once and then one JSON line per WAV path, unless
// a fault is armed. Asked with -c (speech-home.sh's model fetch) it records and does
// nothing; handed <home>/check.wav (the script's check) it answers CheckTranscript.
const engineScript = `#!/bin/sh
# A stand-in for the resident Parakeet worker (transcribe_worker.py), staged by
# qits-stt-goservice's tests. It loads no model and needs no python: one greeting line,
# then one WAV path in and one JSON line out. It records every call into
# <home>/engine/results.log; stdout carries protocol lines only.
home=${0%/venv/bin/python}
dir=$home/engine
mkdir -p "$dir"
tab=$(printf '\t')

record() {
  answer=$1
  shift
  line="engine$tab$answer"
  for field in "$@"; do line="$line$tab$field"; done
  printf '%s\n' "$line" >> "$dir/results.log"
}

# The model fetch: nothing to fetch, no network.
if [ "$1" = "-c" ]; then
  record 0 fetch
  exit 0
fi

# A long-lived child records once, at spawn, with "running" where an exit code would go.
record running spawn "$1"
echo '{"ready": true}'

# The armed fault, read fresh for every clip. once: disarms itself, always: stays.
mode() {
  armed=""
  if [ -f "$dir/mode" ]; then
    armed=$(cat "$dir/mode" </dev/null)
    case "$armed" in
      once:*) rm -f "$dir/mode"; armed=${armed#once:} ;;
      always:*) armed=${armed#always:} ;;
      *) armed="" ;;
    esac
  fi
  echo "$armed"
}

while IFS= read -r wav; do
  [ -n "$wav" ] || continue
  bytes=$(wc -c < "$wav" 2>/dev/null || echo 0)
  bytes=$(echo "$bytes" | tr -d ' ')
  if [ "$wav" = "$home/check.wav" ]; then
    record text check "$wav" "$bytes"
    echo '{"text": "@CHECK@"}'
    continue
  fi
  case "$(mode)" in
    garbage) record "not json" transcribe "$wav" "$bytes"; echo '@NOISE@' ;;
    error) record error transcribe "$wav" "$bytes"; echo '{"error": "@ERROR@"}' ;;
    die) record exit transcribe "$wav" "$bytes"; exit 0 ;;
    *) record text transcribe "$wav" "$bytes"; echo '{"text": "@TRANSCRIPT@"}' ;;
  esac
done
`

// hostRefusing is the host interpreter's stand-in that records the attempt and refuses:
// python3 -m venv and pip install never run in a test.
const hostRefusing = `#!/bin/sh
# A stand-in for the HOST python (QITS_SPEECH_PYTHON), reached for only when
# <home>/venv/bin/python is absent. It records the attempt and refuses.
home=${0%/host/python3}
dir=$home/engine
mkdir -p "$dir"
tab=$(printf '\t')
line="host-python${tab}1"
for field in "$@"; do line="$line$tab$field"; done
printf '%s\n' "$line" >> "$dir/results.log"
echo '@NO_PYTHON@' >&2
exit 1
`

// hostBuilding is the host interpreter's stand-in that builds a stand-in venv: the
// engine at venv/bin/python and a pip that records and installs nothing.
const hostBuilding = `#!/bin/sh
# A stand-in for the HOST python that "creates" a venv: <target>/bin/python is the
# engine stand-in and <target>/bin/pip records and installs nothing. No network.
home=${0%/host/python3}
dir=$home/engine
mkdir -p "$dir"
tab=$(printf '\t')
line="host-python${tab}0"
for field in "$@"; do line="$line$tab$field"; done
printf '%s\n' "$line" >> "$dir/results.log"
if [ "$1" = "-m" ] && [ "$2" = "venv" ] && [ -n "$3" ]; then
  mkdir -p "$3/bin"
  # Hard links, not cp: on ZFS, cp of a file written a moment ago can block for a pool sync,
  # many seconds. The templates are 0755 already and outlive a venv that is removed.
  ln "$dir/python.template" "$3/bin/python"
  ln "$dir/pip.template" "$3/bin/pip"
  exit 0
fi
exit 2
`

// pipScript is the stand-in venv's pip.
const pipScript = `#!/bin/sh
home=${0%/venv/bin/pip}
dir=$home/engine
mkdir -p "$dir"
tab=$(printf '\t')
line="pip${tab}0"
for field in "$@"; do line="$line$tab$field"; done
printf '%s\n' "$line" >> "$dir/results.log"
exit 0
`
