package speech

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHostPython is a /bin/sh stand-in for <python>: `-m venv <dir>` creates <dir>/bin/python
// and <dir>/bin/pip stubs. The stub pip records its argv, its environment and its netrc
// (with the mode) and installs nothing, or fails with @PIPSAYS@ on stderr when that is set; the stub
// python records the environment of -c (the model fetch: no network) and, given the worker script, records the
// path it is handed and HF_HUB_OFFLINE, then answers as the worker would with @TEXT@.
const fakeHostPython = `#!/bin/sh
[ "$1" = "-m" ] && [ "$2" = "venv" ] || exit 2
mkdir -p "$3/bin"
cat > "$3/bin/pip" <<'PIP'
#!/bin/sh
home=${0%/venv/bin/pip}
echo "$@" > "$home/pip.args"
env > "$home/pip.env"
if [ -n "${NETRC:-}" ]; then { stat -c %a "$NETRC"; cat "$NETRC"; } > "$home/pip.netrc"; fi
[ -z "@PIPSAYS@" ] || { echo "@PIPSAYS@" >&2; exit 1; }
PIP
cat > "$3/bin/python" <<'PY'
#!/bin/sh
home=${0%/venv/bin/python}
case $1 in
  -c) echo "$2" > "$home/fetch.args"; env > "$home/fetch.env" ;;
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

const (
	platformIndex = "https://registry.qits.example.test/artifacts/pypi/pypi/simple"
	platformHub   = "https://registry.qits.example.test/artifacts/huggingface/hf"
	jwt           = "header.payload.signature"
)

// direct is the environment for the registry itself, as the service gives it.
var direct = []string{"PIP_INDEX_URL=" + platformIndex, "HF_ENDPOINT=" + platformHub, "HF_TOKEN=" + jwt}

// stageHome prepares a home holding the scripts and the clip, and the fake host python as
// <bin>/python3.12, answering text and with a pip that fails with pipSays when that is set.
func stageHome(t *testing.T, text, pipSays string) (home, bin string) {
	t.Helper()
	dir := t.TempDir()
	home, bin = filepath.Join(dir, "speech"), filepath.Join(dir, "bin")
	for _, d := range []string{home, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string][]byte{
		filepath.Join(bin, "python3.12"):            []byte(strings.NewReplacer("@TEXT@", text, "@PIPSAYS@", pipSays).Replace(fakeHostPython)),
		filepath.Join(home, "speech-home.sh"):       HomeScript,
		filepath.Join(home, "transcribe_worker.py"): WorkerScript,
		filepath.Join(home, "check.wav"):            CheckClip,
	} {
		if err := os.WriteFile(name, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home, bin
}

// runShell runs sh with args and only PATH (bin first) and env, and returns everything it printed.
func runShell(home, bin string, env []string, args ...string) (output string, err error) {
	cmd := exec.Command("sh", args...)
	cmd.Dir = home
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// runHomeScript runs the real speech-home.sh with the fake host python answering text.
func runHomeScript(t *testing.T, text, pipSays string, env ...string) (home, output string, err error) {
	t.Helper()
	home, bin := stageHome(t, text, pipSays)
	output, err = runShell(home, bin, env, filepath.Join(home, "speech-home.sh"), "python3.12", home)
	return home, output, err
}

// recorded is what a stub wrote into <home>/<name>, "" when it wrote nothing.
func recorded(home, name string) string {
	data, _ := os.ReadFile(filepath.Join(home, name))
	return strings.TrimSpace(string(data))
}

// hasEnv reports whether an environment recorded with env(1) holds the line kv.
func hasEnv(env, kv string) bool { return strings.Contains("\n"+env+"\n", "\n"+kv+"\n") }

// assertNoNetrc fails when pip's credential file is still there, or was not in the venv, which a
// failed or killed bootstrap loses.
func assertNoNetrc(t *testing.T, home string) {
	t.Helper()
	if env := recorded(home, "pip.env"); strings.Contains(env, "NETRC=") && !hasEnv(env, "NETRC="+filepath.Join(home, "venv", "netrc")) {
		t.Fatal("the netrc was not in the venv")
	}
	if _, err := os.Stat(filepath.Join(home, "venv", "netrc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the netrc is still there: %v", err)
	}
}

func TestTheSpeechHomeScriptPinsTheModelsAndPassesTheCheck(t *testing.T) {
	home, stderr, err := runHomeScript(t, jfk, "", direct...)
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
	if args, _ := os.ReadFile(filepath.Join(home, "pip.args")); strings.TrimSpace(string(args)) != "install --quiet --no-cache-dir onnx-asr[cpu,hub]==0.13.0 huggingface_hub==2.8.0" {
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
			home, stderr, err := runHomeScript(t, text, "", direct...)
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

func TestTheSpeechHomeScriptDownloadsThroughThePlatformOnly(t *testing.T) {
	home, output, err := runHomeScript(t, jfk, "", append([]string{
		"PIP_CONFIG_FILE=/etc/pip.conf", "PIP_EXTRA_INDEX_URL=https://pypi.org/simple",
		"PIP_FIND_LINKS=https://pypi.org/simple/numpy", "PIP_PYPI_URL=https://pypi.org/simple",
		"HUGGINGFACE_CO_STAGING=1", "HF_OIDC_RESOURCE=someone", "HF_HUB_OFFLINE=1",
	}, direct...)...)
	if err != nil {
		t.Fatalf("speech-home.sh: %v\n%s", err, output)
	}
	pip, fetch := recorded(home, "pip.env"), recorded(home, "fetch.env")
	for _, kv := range []string{"PIP_INDEX_URL=" + platformIndex, "PIP_CONFIG_FILE=/dev/null", "PIP_DISABLE_PIP_VERSION_CHECK=1"} {
		if !hasEnv(pip, kv) {
			t.Errorf("pip ran without %s", kv)
		}
	}
	for _, kv := range []string{"HF_ENDPOINT=" + platformHub, "HF_TOKEN=" + jwt, "HF_HUB_DISABLE_XET=1", "HF_HUB_DISABLE_TELEMETRY=1", "HF_HUB_OFFLINE=0"} {
		if !hasEnv(fetch, kv) {
			t.Errorf("the model fetch ran without %s", kv)
		}
	}
	for _, name := range []string{"PIP_EXTRA_INDEX_URL=", "PIP_FIND_LINKS=", "PIP_PYPI_URL=", "HUGGINGFACE_CO_STAGING=", "HF_OIDC_RESOURCE="} {
		if strings.Contains(pip, name) || strings.Contains(fetch, name) {
			t.Errorf("%s still names another source", name)
		}
	}
}

func TestTheSpeechHomeScriptHandsPipThePlatformTokenInAPrivateNetrc(t *testing.T) {
	for name, c := range map[string]struct {
		index, pipSays string
	}{
		"success": {platformIndex, ""},
		"a port":  {"https://registry.qits.example.test:8443/simple", ""},
		"failure": {platformIndex, "no matching distribution"},
	} {
		t.Run(name, func(t *testing.T) {
			home, output, err := runHomeScript(t, jfk, c.pipSays, append(direct, "PIP_INDEX_URL="+c.index)...)
			if (err != nil) != (c.pipSays != "") {
				t.Fatalf("speech-home.sh: %v\n%s", err, output)
			}
			if got, want := recorded(home, "pip.netrc"), "600\nmachine registry.qits.example.test login oauth2 password "+jwt; got != want {
				t.Fatalf("netrc %q, want %q", got, want)
			}
			assertNoNetrc(t, home)
			if strings.Contains(output+recorded(home, "pip.args")+recorded(home, "fetch.args"), jwt) {
				t.Fatal("the token is in an argument or in the output")
			}
		})
	}
}

func TestTheSpeechHomeScriptNeverFallsBackToTheInternet(t *testing.T) {
	for missing, env := range map[string][]string{
		"PIP_INDEX_URL": {"HF_ENDPOINT=" + platformHub},
		"HF_ENDPOINT":   {"PIP_INDEX_URL=" + platformIndex, "HF_ENDPOINT="},
	} {
		home, output, err := runHomeScript(t, jfk, "", env...)
		if err == nil || !strings.Contains(output, missing+": speech-home needs the URL of the platform ") {
			t.Fatalf("without %s: %v\n%s", missing, err, output)
		}
		if _, err := os.Stat(filepath.Join(home, "venv")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("without %s it began anyway: %v", missing, err)
		}
	}
}

// The image build: the speech RUN of docker/Dockerfile itself, with its paths moved into the test's
// directory and python3.12 and chown replaced.
func TestTheImageBuildUsesTheRegistryItsGoproxyNames(t *testing.T) {
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "docker", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	const head = "\nARG QITS_DOMAIN\nARG GOPROXY\nRUN --mount=type=secret,id=qits-client-secret \\\n"
	_, run, found := strings.Cut(string(dockerfile), head)
	run, _, ended := strings.Cut(run, "\n\n")
	if !found || !ended || !strings.Contains(run, "speech-home.sh python3.12") {
		t.Fatalf("docker/Dockerfile has no speech RUN after %q", head)
	}
	const mirror = "http://172.17.0.1:47380/artifacts/registry"
	for name, c := range map[string]struct {
		goproxy, secret     string
		base, trusted, sent string
	}{
		"the node mirror": {goproxy: "GOPROXY=" + mirror + "/artifacts/go/go," + mirror + "/artifacts/go/golang,off", secret: jwt,
			base: mirror, trusted: "172.17.0.1:47380"},
		"the registry": {goproxy: "GOPROXY=https://registry.qits.other.test/artifacts/go/go,off", secret: jwt,
			base: "https://registry.qits.other.test", sent: jwt},
		"no GOPROXY":       {secret: jwt, base: "https://registry.qits.example.test", sent: jwt},
		"an empty GOPROXY": {goproxy: "GOPROXY=", secret: jwt, base: "https://registry.qits.example.test", sent: jwt},
		"another GOPROXY":  {goproxy: "GOPROXY=https://proxy.golang.org,direct", secret: jwt, base: "https://registry.qits.example.test", sent: jwt},
		"no secret":        {base: "https://registry.qits.example.test"},
		"an empty secret":  {secret: "empty", base: "https://registry.qits.example.test"},
	} {
		t.Run(name, func(t *testing.T) {
			home, bin := stageHome(t, jfk, "")
			if err := os.WriteFile(filepath.Join(bin, "chown"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if c.secret != "" {
				if err := os.WriteFile(filepath.Join(bin, "qits-client-secret"), []byte(strings.TrimPrefix(c.secret, "empty")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"QITS_DOMAIN=example.test", "HF_HOME=" + home + "/huggingface"}
			if c.goproxy != "" {
				env = append(env, c.goproxy)
			}
			output, err := runShell(home, bin, env, "-c", strings.NewReplacer("/opt/speech", home, "/run/secrets", bin).Replace(run))
			if err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			pip, fetch := recorded(home, "pip.env"), recorded(home, "fetch.env")
			if !hasEnv(pip, "PIP_INDEX_URL="+c.base+"/artifacts/pypi/pypi/simple") || !hasEnv(fetch, "HF_ENDPOINT="+c.base+"/artifacts/huggingface/hf") {
				t.Fatalf("not from %s:\n%s", c.base, pip)
			}
			if trusts := strings.Contains(pip, "PIP_TRUSTED_HOST="); trusts != (c.trusted != "") || trusts && !hasEnv(pip, "PIP_TRUSTED_HOST="+c.trusted) {
				t.Fatalf("trusted host, want %q:\n%s", c.trusted, pip)
			}
			if c.sent != "" {
				if !hasEnv(fetch, "HF_TOKEN="+c.sent) || !strings.Contains(recorded(home, "pip.netrc"), " password "+c.sent) {
					t.Fatal("the credential did not arrive")
				}
			} else if strings.Contains(pip+fetch, jwt) || recorded(home, "pip.netrc") != "" {
				t.Fatal("a credential where none belongs")
			}
			assertNoNetrc(t, home)
			if strings.Contains(output, jwt) {
				t.Fatal("the token is in the output")
			}
		})
	}
}
