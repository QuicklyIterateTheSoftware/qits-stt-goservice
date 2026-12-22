package speech

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHostPython is a /bin/sh stand-in for <python>: `-m venv <dir>` creates <dir>/bin/python
// and <dir>/bin/pip stubs. The stub pip records its argv and installs nothing; the stub python
// does nothing with -c (the model fetch: no network) and, given the worker script, records the
// path it is handed and HF_HUB_OFFLINE, then answers as the worker would with @TEXT@.
const fakeHostPython = `#!/bin/sh
[ "$1" = "-m" ] && [ "$2" = "venv" ] || exit 2
mkdir -p "$3/bin"
cat > "$3/bin/pip" <<'PIP'
#!/bin/sh
echo "$@" > "${0%/venv/bin/pip}/pip.args"
PIP
cat > "$3/bin/python" <<'PY'
#!/bin/sh
home=${0%/venv/bin/python}
case $1 in
  -c) exit 0 ;;
  */transcribe_worker.py)
    echo '{"ready": true}'
    IFS= read -r wav
    printf '%s\n' "$wav" > "$home/check.path"
    printf '%s\n' "${HF_HUB_OFFLINE:-unset}" > "$home/check.offline"
    echo '{"text": "@TEXT@"}'
    ;;
  *) exit 2 ;;
esac
PY
chmod 755 "$3/bin/pip" "$3/bin/python"
`

const jfk = "And so, my fellow Americans, ask not what your country can do for you, ask what you can do for your country."

// runHomeScript runs the real speech-home.sh under sh with the fake host python answering
// text, in a home holding the worker script and the clip, HF_HOME unset.
func runHomeScript(t *testing.T, text string) (home string, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	home = filepath.Join(dir, "speech")
	python := filepath.Join(dir, "python3")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		python:                                []byte(strings.ReplaceAll(fakeHostPython, "@TEXT@", text)),
		filepath.Join(home, "speech-home.sh"): HomeScript,
		filepath.Join(home, "transcribe_worker.py"): WorkerScript,
		filepath.Join(home, "check.wav"):            CheckClip,
	} {
		if err := os.WriteFile(name, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", filepath.Join(home, "speech-home.sh"), python, home)
	cmd.Dir = home
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HF_HOME=") && !strings.HasPrefix(kv, "HF_HUB_OFFLINE=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return home, errBuf.String(), err
}

func TestTheSpeechHomeScriptPinsTheModelsAndPassesTheCheck(t *testing.T) {
	home, stderr, err := runHomeScript(t, jfk)
	if err != nil {
		t.Fatalf("speech-home.sh: %v\n%s", err, stderr)
	}
	for repo, sha := range map[string]string{
		"parakeet-tdt-0.6b-v2-onnx": "adf8a747f5575a5305f17542fba5c695b2adea18",
		"silero-vad-onnx":           "b3e3ee3cce4c11ceb63b1a0b229d916069c1ddf6",
	} {
		ref := filepath.Join(home, "huggingface", "hub", "models--istupakov--"+repo, "refs", "main")
		if got, err := os.ReadFile(ref); err != nil || string(got) != sha {
			t.Fatalf("%s holds %q (%v), want %s", ref, got, err, sha)
		}
	}
	if args, _ := os.ReadFile(filepath.Join(home, "pip.args")); strings.TrimSpace(string(args)) != "install --quiet --no-cache-dir onnx-asr[cpu,hub]==0.13.0" {
		t.Fatalf("pip %q", args)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "check.path")); strings.TrimSpace(string(got)) != filepath.Join(home, "check.wav") {
		t.Fatalf("the check handed the worker %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "check.offline")); strings.TrimSpace(string(got)) != "1" {
		t.Fatalf("the check ran with HF_HUB_OFFLINE=%q", got)
	}
	if _, err := os.Stat(filepath.Join(home, "venv", "bin", "python")); err != nil {
		t.Fatalf("the venv is gone after a passed check: %v", err)
	}
}

func TestTheSpeechHomeScriptFailsOnAWrongTranscriptAndRemovesTheVenv(t *testing.T) {
	for name, text := range map[string]string{"empty": "", "wrong": "the release train leaves at nine"} {
		t.Run(name, func(t *testing.T) {
			home, stderr, err := runHomeScript(t, text)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("speech-home.sh passed a %s transcript: %v", name, err)
			}
			if !strings.Contains(stderr, "the check failed") || !strings.Contains(stderr, `{"text": "`+text+`"}`) {
				t.Fatalf("stderr does not say what the worker printed: %s", stderr)
			}
			if _, err := os.Stat(filepath.Join(home, "venv")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the venv survived a failed check: %v", err)
			}
		})
	}
}
