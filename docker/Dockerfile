# qits-stt-goservice: one static Go binary on UBI minimal, beside the python interpreter its speech
# worker runs under.
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .
#
# --- the binary is not the whole service ------------------------------------------------------
# The transcription is NVIDIA Parakeet under a resident python process the service spawns and
# talks to over pipes (README.md). So the runtime stage carries python3.12, the venv and the models:
#
#   - `/opt/speech/venv`, with `onnx-asr[cpu,hub]` and `huggingface_hub` pinned, built at release;
#   - the model revisions pinned too (internal/speech/speech-home.sh says why);
#   - the ~620 MB of Parakeet and silero models in `/opt/speech/huggingface`, downloaded at release
#     and proved by transcribing a known clip;
#   - `/opt/speech/venv/bin/python /opt/speech/transcribe_worker.py`, the resident worker.
#
# It is 3.12 and not `python3` because ubi9's `python3` is 3.9, and onnx-asr does not publish for
# it: `pip install` under 3.9 fails with "Could not find a version that satisfies the requirement
# ... (from versions: none)", which reads as a missing package rather than a too-old interpreter.
# ubi9 gives 3.12 no `python3` alias, so QITS_SPEECH_PYTHON names it outright.
#
# The build takes the Python packages and the models from the platform's pull-through caches in
# qits-artifacts only (qits-4723), never from PyPI or huggingface.co; the running container needs
# neither and HF_HUB_OFFLINE=1 keeps the worker from trying. This is a deliberate change from the
# Java qits-stt-service, which downloaded on the first request into a volume; its reason (a volume
# shadows the image path) no longer applies, because the speech home is no longer a volume.

ARG QITS_DOMAIN=wohlben.eu

# --- build: the static binary -----------------------------------------------------------------
# CGO stays off: only the contract tests need it (pact-go's libpact_ffi), and they run in QA, not
# here.
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    exit "$status"
COPY . .
RUN GOPROXY=off go build -trimpath -ldflags '-s -w' -o /out/qits-stt-goservice .

# --- runtime ------------------------------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
WORKDIR /work

# python3.12-pip is what makes `-m venv` produce a working `venv/bin/pip`: ensurepip has no bundled
# wheel without it, and the bootstrap would fail on the pip step rather than on the venv.
RUN microdnf -y --setopt=install_weak_deps=0 --nodocs install python3.12 python3.12-pip \
 && microdnf -y clean all \
 && python3.12 -m venv --help >/dev/null

# The speech home, in the image and not on a volume, prepared by internal/speech/speech-home.sh:
# the ONE script that prepares a speech home, which the service also runs lazily outside the image.
# It holds the pins (onnx-asr, and the Parakeet and silero hub revisions: the hub's current int8
# Parakeet upload transcribes every clip to "", read its header) and ends with a check, the worker
# offline transcribing the known clip check.wav, so a home that loads but transcribes wrongly fails
# the build here and not on a user's first request. The three files go in BEFORE the binary, so a
# Go-only change reuses the cached venv and model layer below.
#
# The chown is in the same RUN: as a layer of its own it would copy the venv and the models into
# the image a second time. Owned by 1001, group root and group-writable (an arbitrary UID with GID 0
# works too): the service rewrites the three files here and stages WAVs under /opt/speech/tmp.
# HF_HOME is where huggingface_hub keeps the models; it is otherwise under $HOME/.cache.
#
# The caches are at the registry GOPROXY's first entry names: a release build is given the node
# mirror there, plain http and without a credential. Without one it is the platform's registry, and
# the client secret, a platform JWT, is the credential.
COPY internal/speech/transcribe_worker.py internal/speech/check.wav internal/speech/speech-home.sh /opt/speech/
ENV HF_HOME=/opt/speech/huggingface
ARG QITS_DOMAIN
ARG GOPROXY
RUN --mount=type=secret,id=qits-client-secret \
    set -eu; \
    base="${GOPROXY:-}"; base="${base%%,*}"; \
    case "$base" in \
      */artifacts/go/go) base="${base%/artifacts/go/go}" ;; \
      *) base="https://registry.qits.$QITS_DOMAIN" ;; \
    esac; \
    export PIP_INDEX_URL="$base/artifacts/pypi/pypi/simple" HF_ENDPOINT="$base/artifacts/huggingface/hf"; \
    case "$base" in \
      http://*) host="${base#http://}"; export PIP_TRUSTED_HOST="${host%%/*}" ;; \
      *) HF_TOKEN="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; export HF_TOKEN ;; \
    esac; \
    sh /opt/speech/speech-home.sh python3.12 /opt/speech; \
    chown -R 1001:root /opt/speech; \
    chmod -R g+rwX /opt/speech

COPY --from=build --chown=1001:root /out/qits-stt-goservice /work/qits-stt-goservice

# Offline from here on (speech-home.sh fetches with HF_HUB_OFFLINE=0 regardless). The service also
# spawns the worker with HF_HUB_OFFLINE=1, so the running container never contacts the hub.
ENV HOME=/tmp \
    QITS_SPEECH_HOME=/opt/speech \
    QITS_SPEECH_PYTHON=python3.12 \
    HF_HUB_OFFLINE=1

# 8080: plain HTTP, where the deployer probes health. 443: TLS with the platform certificate
# (tls: wildcard). uid 1001 may bind 443: docker sets net.ipv4.ip_unprivileged_port_start=0.
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/qits-stt-goservice"]
