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
  fresh-home story, builds a stand-in venv). Assert on that recording, not on log lines.
- **The venv and the models are built into the image at release, never downloaded at runtime.**
  `docker/Dockerfile` creates `/opt/speech/venv`, installs `onnx-asr[cpu,hub]==0.13.0`, loads both
  models once (the build fails unless the worker prints `{"ready": true}`), then sets
  `HF_HUB_OFFLINE=1`. The release build needs PyPI and huggingface.co; the container needs neither
  and has no volume. A new onnx-asr version is a change of the pin in the Dockerfile and
  `speech.Package` together. The Parakeet and silero hub revisions are pinned (ARGs in the
  Dockerfile): the current int8 Parakeet upload transcribes everything to "", so never unpin them,
  and check a moved pin with a real clip, not with the ready greeting. The lazy bootstrap stays for runs outside the image. Follow-up
  qits-4723: PyPI and Hugging Face pull-through caches in qits-artifacts.
- **python3.12, not python3**, in the image: ubi9's python3 is 3.9 and onnx-asr does not publish
  for it. `QITS_SPEECH_PYTHON` only creates the venv; every later call goes through
  `<home>/venv/bin/python`, so changing it after a venv exists changes nothing.
- **No database, no event stream.** Nothing here may start needing one without a design change:
  `exposure: private` rests on it.
- **qits:system is admitted** on the transcription route, as on every Go service's role check
  (golib `auth.Validator`, owner ruling qits-3092). The Java service answered it 403.
- **Contracts**: `internal/contracts/` verifies `docs/openapi.yml`, `golden-masters/`
  (`QITS_GOLDEN_UPDATE=true` rewrites the bodies; `index.json` is the declaration), every deployed
  consumer pact against `qits-stt-service` (none yet: it skips), the own `qits-idp-service` and
  `qits-certificates-service` pacts in `pacts/`, and the outbound call guard. It needs CGO with
  libpact_ffi.
