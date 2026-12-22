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
#   - `/opt/speech/venv`, with `onnx-asr[cpu,hub]` pinned, built at release;
#   - the ~700 MB of Parakeet and silero models in `/opt/speech/huggingface`, downloaded at release
#     and proved by loading them once;
#   - `/opt/speech/venv/bin/python /opt/speech/transcribe_worker.py`, the resident worker.
#
# It is 3.12 and not `python3` because ubi9's `python3` is 3.9, and onnx-asr does not publish for
# it: `pip install` under 3.9 fails with "Could not find a version that satisfies the requirement
# ... (from versions: none)", which reads as a missing package rather than a too-old interpreter.
# ubi9 gives 3.12 no `python3` alias, so QITS_SPEECH_PYTHON names it outright.
#
# The release build needs PyPI and huggingface.co (qits-4723 puts pull-through caches for both in
# qits-artifacts); the running container needs neither and HF_HUB_OFFLINE=1 keeps the worker from
# trying. This is a deliberate change from the Java qits-stt-service, which downloaded on the first
# request into a volume; its reason (a volume shadows the image path) no longer applies, because the
# speech home is no longer a volume.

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

# The speech home, in the image and not on a volume. The worker script goes in BEFORE the binary, so
# a Go-only change reuses the cached venv and model layers below.
COPY internal/speech/transcribe_worker.py /opt/speech/transcribe_worker.py

# Built at release, pinned (the pin is also speech.Package in internal/speech/service.go: a new
# onnx-asr version changes both), and verified by loading once: the worker run with stdin at EOF
# downloads and loads Parakeet and silero, prints its `{"ready": true}` greeting and exits, so a
# build whose models do not load fails here and not on a user's first request. HF_HOME is where
# huggingface_hub puts them; it is otherwise under $HOME/.cache, which is /tmp here.
ENV HF_HOME=/opt/speech/huggingface
RUN set -eu; \
    python3.12 -m venv /opt/speech/venv; \
    /opt/speech/venv/bin/pip install --quiet --no-cache-dir 'onnx-asr[cpu,hub]==0.13.0'; \
    /opt/speech/venv/bin/python /opt/speech/transcribe_worker.py </dev/null | tee /tmp/worker.out; \
    grep -qx '{"ready": true}' /tmp/worker.out; \
    rm -f /tmp/worker.out

# Owned by 1001, group root and group-writable (so an arbitrary UID with GID 0 works too): the
# service rewrites transcribe_worker.py here and stages WAVs under /opt/speech/tmp.
RUN chown -R 1001:root /opt/speech && chmod -R g+rwX /opt/speech

COPY --from=build --chown=1001:root /out/qits-stt-goservice /work/qits-stt-goservice

# Offline from here on, and only from here on: set before the download step it would fail the build.
# The worker inherits this environment, so the running container never contacts the hub.
ENV HOME=/tmp \
    QITS_SPEECH_HOME=/opt/speech \
    QITS_SPEECH_PYTHON=python3.12 \
    HF_HUB_OFFLINE=1

# 8080: plain HTTP, where the deployer probes health. 443: TLS with the platform certificate
# (tls: wildcard). uid 1001 may bind 443: docker sets net.ipv4.ip_unprivileged_port_start=0.
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/qits-stt-goservice"]
