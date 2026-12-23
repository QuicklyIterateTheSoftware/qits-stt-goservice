# qits-stt-goservice

Speech-to-text for qits, in Go: a browser-recorded WAV goes in, a transcript comes out.
Transcription runs server-side with NVIDIA Parakeet (ONNX, CPU) via
[onnx-asr](https://pypi.org/project/onnx-asr/). It replaces the Quarkus `qits-stt-service`
(qits-4335) with the same behaviour, the same worker script and the same contracts.

    go run qits.wohlben.eu/qits-integrations-golib/openapigen generate   # after a change in docs/openapi.yml
    go vet ./...
    go test ./...      # no python, no venv, no model: the engine is a /bin/sh stand-in

`internal/contracts` needs CGO and libpact_ffi (pact-go), as every Go service's does.

## Why this is its own service

It is host-side and not workspace-scoped:

- `speech.Worker` keeps a **resident python process** alive (`<home>/venv/bin/python
  <home>/transcribe_worker.py`) with the model loaded in memory. Loading Parakeet costs seconds, so
  a python run per request would make live-ish transcription impossible; one worker stays up and
  requests stream over its pipes: one WAV path in, one JSON line out (`{"ready": true}` once, then
  `{"text": …}` or `{"error": …}`).
- `speech.Service` **bootstraps the speech home** lazily and once, when `<home>/venv/bin/python` is
  missing, by running `sh <home>/speech-home.sh <python> <home>`. `internal/speech/speech-home.sh` is
  the ONE place a speech home is prepared, used by the image build and by this lazy path alike: the
  venv, `onnx-asr[cpu,hub]==0.13.0` and `huggingface_hub==2.8.0`, the Parakeet and silero
  models (~620 MB) at pinned hub revisions, and a check that the worker transcribes a known clip. The image ran it at release (see
  "Operating it"), so there the bootstrap finds the venv and does nothing.

`internal/speech/transcribe_worker.py` is the Java service's script byte for byte (owner ruling:
Parakeet unchanged). It, `speech-home.sh` and the check clip `check.wav` are embedded in the binary
and rewritten into `<home>` on every bootstrap check, so a change to any of them deploys with the
binary. The worker is always spawned with `HF_HUB_OFFLINE=1` (and `HF_HOME=<home>/huggingface`
unless `HF_HOME` is set): the home is prepared, so it never needs the hub.

`internal/speech/check.wav` is whisper.cpp's `samples/jfk.wav` (MIT-licensed; 16 kHz mono, 11 s):
JFK's public-domain 1961 inaugural address, "And so, my fellow Americans, ask not what your country
can do for you, ask what you can do for your country".

## Layout

    main.go, logger.go     run(): config, idp client, certificate, telemetry, gate, listeners
    internal/config        the environment
    internal/speech        the bootstrap, the resident worker, the process plumbing
    internal/api           POST /stt/api/transcriptions, health, the API document
    internal/apidocs       /stt/q/openapi and swagger-ui (swagger-ui-dist 5.35.1)
    internal/ingress       the direct-ingress gate: bearer, qits_tok_, session paths, CORS
    internal/testkit       a fake idp, the recording stand-in engine, WAV clips
    internal/contracts     OpenAPI, golden masters, consumer pacts, own pacts, call guard
    docs/openapi.yml       the API document; internal/apigen, the types and routes, is generated from it
    openapigen.yaml        the routes that are no operation, each with a reason; the release refuses others
    golden-masters/        the provider golden masters (application qits-stt)
    pacts/                 this service's consumer pacts (idp, certificates)

## The API

`POST /stt/api/transcriptions`, `{"audioBase64": "…"}` -> `{"text": "…"}`, for `qits:admin`,
`qits:admin-agent`, `qits:desk-admin` and `qits:desk` (and `qits:system`, which the platform library
admits on every role check). No credential is 401, another role 403. A blank or missing
`audioBase64` is 400 with the constraint-violation body; invalid base64, empty audio and a clip over
30 MiB are 400 with `{"message": …}`; an engine failure is 500 with `{"message": …}`.

Base64 in JSON rather than multipart, deliberately: the clips are small and it keeps the generated
client trivial.

Health is `/stt/q/health/{live,ready}` (anonymous); the API document `/stt/q/openapi` and
swagger-ui `/stt/q/swagger-ui` open with a bearer or a signed-in browser's session cookie.

## Configuration

| Variable | Default | |
|---|---|---|
| `QITS_SPEECH_HOME` | `$HOME/.qits/speech` (`data/speech` without a home) | the venv, the worker script, `tmp/` staging; the image sets `/opt/speech` |
| `QITS_SPEECH_PYTHON` | `python3` | the interpreter that creates the venv; the image sets `python3.12` |
| `QITS_SPEECH_WARMUP_ON_START` | `false` | bootstrap and spawn the worker at start, in the background |
| `HF_HOME` | `<home>/huggingface` | the model cache; the image sets `/opt/speech/huggingface`. The worker always runs with `HF_HUB_OFFLINE=1` |

Plus the platform's: `QITS_DOMAIN`, `QITS_RESOURCE_IDP_*`, `QITS_TLS_*`, `QITS_SERVED_HOSTS`,
`QITS_HTTP_ADDR` (`:8080`), `QITS_HTTPS_ADDR` (`:443`), `QITS_INGRESS_TLS_ENABLED`,
`QITS_INGRESS_CORS_ENABLED`.

## Operating it

The venv and the Parakeet models are built into the image at release (`docker/Dockerfile`): the
speech home is `/opt/speech`, not a volume, and the service declares none. The build runs
`speech-home.sh python3.12 /opt/speech`: it creates the venv, installs `onnx-asr[cpu,hub]==0.13.0`
and `huggingface_hub==2.8.0`, fetches both models at their pins, then runs the worker offline, hands it
`check.wav` and requires exactly `{"ready": true}` and a `{"text": …}` containing "ask not what your country can do for you".
So a build whose models do not load, or load and transcribe wrongly, fails at release rather than on
a first request; on any failure the script removes `<home>/venv`, so a lazy bootstrap is retried by
the next request instead of skipped. The running worker never contacts the hub. The first request
therefore pays only the model load into memory (seconds), not a download. The worker keeps 10
minutes to greet and the bootstrap 20 minutes, for the runs outside the image that still bootstrap
lazily; steady-state transcription has 2 minutes per clip.

Requests are serialized: the worker is single-threaded. A dead or wedged worker is killed and
respawned once per request before the call gives up with a 500. A clip the worker answers with
`{"error": …}` is a 500 without a respawn: the warm model stays loaded.

Clips up to 25 s go through `recognize()` directly; longer ones are segmented with a silero VAD
model, because plain `recognize()` tops out around 30 s.

A speech home takes its Python packages and models from the pull-through caches in qits-artifacts and
never from the internet (qits-4723): `speech-home.sh` fails when `PIP_INDEX_URL` or `HF_ENDPOINT` is
missing.

| | Registry | Credential |
|---|---|---|
| image build | the one `GOPROXY`'s first entry names: the node mirror in a release build; else `https://registry.qits.<QITS_DOMAIN>` | none through the mirror (plain http, so `PIP_TRUSTED_HOST` names it); else the secret `qits-client-secret`, a platform JWT |
| lazy bootstrap | `https://registry.qits.<QITS_DOMAIN>` | the service's own token |

By hand, with `transcribe_worker.py`, `check.wav` and `speech-home.sh` copied into an empty `<home>`
and the platform JWT in `HF_TOKEN`:

    export PIP_INDEX_URL=https://registry.qits.<domain>/artifacts/pypi/pypi/simple
    export HF_ENDPOINT=https://registry.qits.<domain>/artifacts/huggingface/hf
    sh <home>/speech-home.sh python3.12 <home>

The running container needs neither cache, so the repository carries no `.config/qits/egress.yml`
(as qits-stt-service carried none). This is a deliberate change from the Java qits-stt-service, which
downloaded on the first request into a volume; its reason, that a volume shadows the image path, no
longer applies. A new onnx-asr version is a change of the one pin at the top of
`internal/speech/speech-home.sh`.

**The model revisions are pinned too, and must stay pinned.** The hub repositories move: from
2026-12-17 on, the int8 files of `istupakov/parakeet-tdt-0.6b-v2-onnx` transcribe every clip to an
empty string (measured 2026-12-22; only the model revision mattered, not onnx-asr, onnxruntime or
numpy). `speech-home.sh` fetches Parakeet at `adf8a747` and silero at `b3e3ee3c`, points each
cache's `refs/main` at its pin (the unchanged worker asks for `main`), and proves the pair offline by
transcribing the known clip, because `{"ready": true}` alone does not show that the text is right.
Moving a pin is a change of that script, and its check is what vets it.

Memory: the worker holds about 0.95 GiB after `ready` and peaked at 1.2 GiB on a 16-minute clip, so
`memory: 1536m` in `deployments.yml`, which carries the numbers.

The interpreter is python3.12, not ubi9's `python3` (3.9): onnx-asr does not publish for 3.9, and
`pip install` there fails with "Could not find a version that satisfies the requirement", which
reads like a missing package rather than a too-old interpreter.
