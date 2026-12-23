# qits-stt-goservice — working notes

## Conventions

- **The host-side python is the design, not a bug.** The model must be loaded once and stay
  loaded, or per-utterance latency is startup rather than inference; and transcription is not
  workspace-scoped. Do not "containerize" the worker or move it into a workspace daemon; if that
  ever changes, it changes as a designed migration with a new wire protocol.
- **`internal/speech/transcribe_worker.py` is the Java service's, byte for byte.** Change it only
  deliberately: it is the protocol's other half, and `TestTheWorkerScriptIsParakeetOverTheLineProtocol`
  pins the lines `speech.Worker` relies on.
- **stdout of the worker is protocol only.** Anything else the child says goes to stderr, which
  `drainStderr` keeps moving so the child never blocks on a full pipe.
- **One lock per concern, as in the Java service**: `Service.mu` makes a warmup and a first request
  bootstrap once; `Worker.mu` serializes requests on the one pipe. Each spawned process has its own
  line channel, so a reader abandoned on a timeout can never answer a later request.
- **No test creates a venv, runs pip or downloads a model.** The engine is `internal/testkit`'s
  `/bin/sh` stand-in at `<home>/venv/bin/python`, recording every call into
  `<home>/engine/results.log`; the host interpreter is a stand-in that refuses (or, for the
  fresh-home story, builds a stand-in venv, against which the real `speech-home.sh` runs: the
  engine does nothing with `-c` and answers the check clip). Assert on that recording, not on log
  lines.
- **One script prepares a speech home: `internal/speech/speech-home.sh <python> <home>`.** The image
  build runs it (`/opt/speech`) and so does the lazy bootstrap (`Service.EnsureReady`, when
  `<home>/venv/bin/python` is missing, as `sh <home>/speech-home.sh <python> <home>`); never prepare
  a home anywhere else. It creates the venv, installs `onnx-asr[cpu,hub]==0.13.0` and
  `huggingface_hub==2.8.0`, fetches Parakeet and silero at pinned hub revisions, writes each
  cache's `refs/main`, and checks the home: the worker, offline, must transcribe the embedded
  `check.wav` (whisper.cpp's MIT `samples/jfk.wav`) to text containing "ask not what your country can do for you". On failure it removes `<home>/venv`.
  All pins are variables at its top: the current int8 Parakeet upload transcribes everything to "",
  so never unpin them; the check is what vets a moved pin. The worker is always spawned with
  `HF_HUB_OFFLINE=1`. The container needs no download and has no volume.
- **The speech home downloads through qits-artifacts' caches only (qits-4723).** The script requires
  `PIP_INDEX_URL` and `HF_ENDPOINT` and fails without them: never add a fallback to pypi.org or
  huggingface.co. `HF_TOKEN` is the platform JWT; the script also writes it to `<home>/venv/netrc`
  for pip (user `oauth2`, any other is a 401) and removes that right after the install.
  `docker/Dockerfile` derives the registry from `GOPROXY` (the node mirror in a release build, no
  credential), `Service.EnsureReady` uses `https://registry.qits.<QITS_DOMAIN>` with the service's own
  token. Never put the token in an argument.
- **python3.12, not python3**, in the image: ubi9's python3 is 3.9 and onnx-asr does not publish
  for it. `QITS_SPEECH_PYTHON` only creates the venv; every later call goes through
  `<home>/venv/bin/python`, so changing it after a venv exists changes nothing.
- **No database, no event stream.** Nothing here may start needing one without a design change:
  `exposure: private` rests on it.
- **qits:system is admitted** on the transcription route, as on every Go service's role check
  (golib `auth.Validator`, owner ruling qits-3092). The Java service answered it 403.
- **Contracts**: `internal/contracts/` verifies `docs/openapi.yml` with its roles, `golden-masters/`
  (`QITS_GOLDEN_UPDATE=true` rewrites the bodies; `index.json` is the declaration), every deployed
  consumer pact against `qits-stt-service` (none yet: it skips), the own `qits-idp-service` and
  `qits-certificates-service` pacts in `pacts/`, and the outbound call guard. It needs CGO with
  libpact_ffi.
