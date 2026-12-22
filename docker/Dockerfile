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
# talks to over pipes (README.md). So the runtime stage carries python3.12:
#
#   - `<python> -m venv <home>/venv`, then `<home>/venv/bin/pip install --quiet onnx-asr[cpu,hub]`,
#     on the first transcription;
#   - `<home>/venv/bin/python <home>/transcribe_worker.py`, the resident worker.
#
# Absent, the service still starts and serves /stt/q/**; only POST /stt/api/transcriptions fails,
# 500 per request.
#
# It is 3.12 and not `python3` because ubi9's `python3` is 3.9, and onnx-asr does not publish for
# it: `pip install` under 3.9 fails with "Could not find a version that satisfies the requirement
# ... (from versions: none)", which reads as a missing package rather than a too-old interpreter.
# ubi9 gives 3.12 no `python3` alias, so QITS_SPEECH_PYTHON names it outright.
#
# Not here, and cannot be: the venv and the ~700 MB model. They are built under QITS_SPEECH_HOME on
# first use, on the mounted volume (a mount shadows whatever the image had at that path), so the
# container needs outbound access to PyPI and the Hugging Face hub the first time it transcribes.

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

COPY --from=build --chown=1001:root /out/qits-stt-goservice /work/qits-stt-goservice

# The mount point of the speech home, created here so it is OWNED: docker seeds a fresh named
# volume from what the image has at the mount path, ownership included; without it the volume is
# root-owned 0755 and the venv bootstrap dies on a permission error. Group root and group-writable,
# so an arbitrary UID with GID 0 works too.
RUN mkdir -p /data/speech && chown -R 1001:root /data && chmod -R 775 /data

# The speech home on the volume (deployments.yml `volumes: private:data:/data`). HF_HOME is the easy
# one to miss: huggingface_hub caches under $HOME/.cache by default, which is /tmp here and lost on
# every recreate. The worker inherits this environment, so setting it here is what reaches python.
ENV HOME=/tmp \
    QITS_SPEECH_HOME=/data/speech \
    HF_HOME=/data/speech/huggingface \
    QITS_SPEECH_PYTHON=python3.12

# 8080: plain HTTP, where the deployer probes health. 443: TLS with the platform certificate
# (tls: wildcard). uid 1001 may bind 443: docker sets net.ipv4.ip_unprivileged_port_start=0.
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/qits-stt-goservice"]
