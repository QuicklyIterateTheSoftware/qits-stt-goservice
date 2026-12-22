# qits-stt-goservice

Speech-to-text for qits, in Go: a browser-recorded WAV goes in, a transcript comes out.
Transcription runs server-side with NVIDIA Parakeet (ONNX, CPU) via
[onnx-asr](https://pypi.org/project/onnx-asr/). It replaces the Quarkus `qits-stt-service`
(qits-4335) with the same behaviour, the same worker script and the same contracts.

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
- `speech.Service` **bootstraps that venv** lazily and once: `<python> -m venv <home>/venv`, then
  `<home>/venv/bin/pip install --quiet onnx-asr[cpu,hub]`, then a ~700 MB model pull from the Hugging
  Face hub when the worker first starts.

`internal/speech/transcribe_worker.py` is the Java service's script byte for byte (owner ruling:
Parakeet unchanged). It is embedded in the binary and rewritten to `<home>/transcribe_worker.py` on
every bootstrap check, so a script change deploys with the binary.

## Layout

    main.go, logger.go     run(): config, idp client, certificate, telemetry, gate, listeners
    internal/config        the environment
    internal/speech        the bootstrap, the resident worker, the process plumbing
    internal/api           POST /stt/api/transcriptions, health, the API document
    internal/apidocs       /stt/q/openapi and swagger-ui (swagger-ui-dist 5.35.1)
    internal/ingress       the direct-ingress gate: bearer, qits_tok_, session paths, CORS
    internal/testkit       a fake idp, the recording stand-in engine, WAV clips
    internal/contracts     OpenAPI, golden masters, consumer pacts, own pacts, call guard
    docs/openapi.yml       the API document, held to the routes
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
| `QITS_SPEECH_HOME` | `$HOME/.qits/speech` (`data/speech` without a home) | the venv, the worker script, `tmp/` staging; the image sets `/data/speech` |
| `QITS_SPEECH_PYTHON` | `python3` | the interpreter that creates the venv; the image sets `python3.12` |
| `QITS_SPEECH_WARMUP_ON_START` | `false` | bootstrap and spawn the worker at start, in the background |
| `HF_HOME` | huggingface_hub's | the model cache; the image puts it on the volume |

Plus the platform's: `QITS_DOMAIN`, `QITS_RESOURCE_IDP_*`, `QITS_TLS_*`, `QITS_SERVED_HOSTS`,
`QITS_HTTP_ADDR` (`:8080`), `QITS_HTTPS_ADDR` (`:443`), `QITS_INGRESS_TLS_ENABLED`,
`QITS_INGRESS_CORS_ENABLED`.

## Operating it

The first request (or the warmup) is slow and network-bound: venv creation, `pip install`, and a
~700 MB model download. The worker has 10 minutes to greet for exactly that reason, and each
bootstrap command 10 minutes; steady-state transcription has 2 minutes per clip.

Requests are serialized: the worker is single-threaded. A dead or wedged worker is killed and
respawned once per request before the call gives up with a 500. A clip the worker answers with
`{"error": …}` is a 500 without a respawn: the warm model stays loaded.

Clips up to 25 s go through `recognize()` directly; longer ones are segmented with a silero VAD
model, because plain `recognize()` tops out around 30 s.

The speech home is the volume `private:data:/data`: the venv and the model survive a recreate. A
fresh volume pays the bootstrap once. The container needs outbound access to PyPI (`pypi.org`,
`files.pythonhosted.org`) and the Hugging Face hub (`huggingface.co` and its download CDN) on that
first transcription; none of them takes a platform secret, so the repository carries no
`.config/qits/egress.yml` (as qits-stt-service carried none): the calls go out by public name. A deployment that cannot reach them pre-seeds the volume with a built venv
(`/data/speech/venv`) and a warm cache (`/data/speech/huggingface`).

The interpreter is python3.12, not ubi9's `python3` (3.9): onnx-asr does not publish for 3.9, and
`pip install` there fails with "Could not find a version that satisfies the requirement", which
reads like a missing package rather than a too-old interpreter.
