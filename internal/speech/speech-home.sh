#!/bin/sh
# speech-home.sh <python> <home>: the ONE place a speech home is prepared. docker/Dockerfile runs
# it at release (`sh /opt/speech/speech-home.sh python3.12 /opt/speech`) and speech.Service runs it
# lazily when <home>/venv/bin/python is missing (the binary embeds it and writes it into <home>).
#
# It expects <home>/transcribe_worker.py and <home>/check.wav to be there already. It creates
# <home>/venv, installs onnx-asr into it, fetches the Parakeet and silero models at the pinned hub
# revisions into $HF_HOME (<home>/huggingface unless set), points each cache's refs/main at its pin,
# and then CHECKS the home: the worker, offline, must greet and transcribe the known clip. On any
# failure <home>/venv is removed again, so the next attempt starts over rather than finding a venv
# and skipping the bootstrap.
#
# The packages and the models come from the platform's pull-through caches only (qits-4723), never
# from pypi.org or huggingface.co. The caller names them in the environment:
#
#   PIP_INDEX_URL     required: <registry>/artifacts/pypi/pypi/simple
#   HF_ENDPOINT       required: <registry>/artifacts/huggingface/hf
#   HF_TOKEN          the platform JWT, for the registry itself; the node mirror takes none
#   PIP_TRUSTED_HOST  <host:port> of the node mirror, which is plain http
#
# Four pins, all deliberate:
#
#   - onnx-asr[cpu,hub]==0.13.0;
#   - huggingface_hub==2.8.0, because the Hugging Face cache follows this client's protocol;
#   - the Parakeet model repository istupakov/parakeet-tdt-0.6b-v2-onnx at adf8a747 (2026-02-17)
#     and silero's istupakov/silero-vad-onnx at b3e3ee3c (2026-03-22). The hub repositories are
#     not stable: the int8 Parakeet files were re-uploaded from 2026-12-12 on, and from 41d4fb3b
#     (2026-12-17) to today's main (5493f90c, "Update INT8 decoder quantization", 2026-12-20) int8
#     transcribes every clip to "" (measured 2026-12-22 against whisper.cpp's jfk.wav, with
#     onnxruntime 1.22 to 1.32, numpy 1.26 and 2.4, and onnx-asr 0.7 to 0.13: only the model
#     revision mattered). adf8a747 and 0b347285 (2026-12-12) transcribe it correctly.
#
# transcribe_worker.py stays as it is (owner ruling, qits-4335): it asks the hub for `main`. So the
# models are fetched at the pinned revisions, and each cache's refs/main is pointed at that revision
# (a fetch by full sha writes no ref at all); the worker always runs with HF_HUB_OFFLINE=1, so it
# resolves `main` to the pins from the cache alone. Loading is not enough proof: a broken upload
# loads fine and answers "". So the check transcribes check.wav (whisper.cpp's MIT-licensed
# samples/jfk.wav, JFK's public-domain inaugural address) and requires the words in it. Moving a pin
# is a change here, and this check is what vets it.
set -eu

ONNX_ASR='onnx-asr[cpu,hub]==0.13.0'
HUGGINGFACE_HUB='huggingface_hub==2.8.0'
PARAKEET_REVISION=adf8a747f5575a5305f17542fba5c695b2adea18
SILERO_REVISION=b3e3ee3cce4c11ceb63b1a0b229d916069c1ddf6
CHECK_PHRASE='ask not what your country can do for you'

if [ "$#" -ne 2 ]; then
  echo "usage: speech-home.sh <python> <home>" >&2
  exit 2
fi
python=$1
home=$2
HF_HOME=${HF_HOME:-$home/huggingface}
export HF_HOME

: "${PIP_INDEX_URL:?speech-home needs the URL of the platform PyPI cache and never uses pypi.org}"
: "${HF_ENDPOINT:?speech-home needs the URL of the platform Hugging Face cache and never uses huggingface.co}"
export PIP_INDEX_URL HF_ENDPOINT
export PIP_DISABLE_PIP_VERSION_CHECK=1 HF_HUB_DISABLE_XET=1 HF_HUB_DISABLE_TELEMETRY=1
# What could name another source: pip's configuration files (/dev/null turns all of them off) and
# variables, the hub's staging switch, which overrides HF_ENDPOINT, and its own token exchange.
export PIP_CONFIG_FILE=/dev/null
unset PIP_EXTRA_INDEX_URL PIP_FIND_LINKS PIP_PYPI_URL HUGGINGFACE_CO_STAGING HF_OIDC_RESOURCE

for needed in transcribe_worker.py check.wav; do
  if [ ! -f "$home/$needed" ]; then
    echo "speech-home: $home/$needed is missing" >&2
    exit 1
  fi
done

# From here on a failure takes the venv with it: a venv/bin/python left behind would make the next
# request skip the bootstrap and spawn a worker on a home that never passed the check.
trap 'status=$?; if [ "$status" -ne 0 ]; then rm -rf "$home/venv"; fi' EXIT
trap 'exit 143' HUP INT TERM

"$python" -m venv "$home/venv"
# pip takes the credential from a netrc. It lies in the venv, so whatever removes an unfinished
# venv removes it too.
if [ -n "${HF_TOKEN:-}" ]; then
  host=${PIP_INDEX_URL#*://}
  export NETRC="$home/venv/netrc"
  (umask 077; printf 'machine %s login oauth2 password %s\n' "${host%%[:/]*}" "$HF_TOKEN" > "$NETRC")
fi
"$home/venv/bin/pip" install --quiet --no-cache-dir "$ONNX_ASR" "$HUGGINGFACE_HUB"
rm -f "$home/venv/netrc"

# The one step that needs the hub: online even where the caller's environment says offline.
HF_HUB_OFFLINE=0 "$home/venv/bin/python" -c "import onnx_asr; \
onnx_asr.load_model('nemo-parakeet-tdt-0.6b-v2', quantization='int8', revision='$PARAKEET_REVISION'); \
onnx_asr.load_vad('silero', revision='$SILERO_REVISION')"

for pin in "parakeet-tdt-0.6b-v2-onnx $PARAKEET_REVISION" "silero-vad-onnx $SILERO_REVISION"; do
  set -- $pin
  mkdir -p "$HF_HOME/hub/models--istupakov--$1/refs"
  printf %s "$2" > "$HF_HOME/hub/models--istupakov--$1/refs/main"
done

# The check: the worker as the service runs it, offline, handed the known clip and then EOF.
status=0
got=$(printf '%s\n' "$home/check.wav" |
  HF_HUB_OFFLINE=1 "$home/venv/bin/python" "$home/transcribe_worker.py") || status=$?
lines=$(printf '%s\n' "$got" | wc -l | tr -d ' ')
first=$(printf '%s\n' "$got" | sed -n 1p)
second=$(printf '%s\n' "$got" | sed -n 2p)
ok=1
[ "$status" -eq 0 ] || ok=0
[ "$lines" -eq 2 ] || ok=0
[ "$first" = '{"ready": true}' ] || ok=0
case $second in
  '{"text": '*) printf '%s\n' "$second" | grep -qi "$CHECK_PHRASE" || ok=0 ;;
  *) ok=0 ;;
esac
if [ "$ok" -ne 1 ]; then
  {
    echo "speech-home: the check failed: the worker (exit $status) did not greet and transcribe"
    echo "$home/check.wav to a text containing \"$CHECK_PHRASE\". It printed:"
    printf '%s\n' "$got"
  } >&2
  exit 1
fi
printf '%s\n' "$second"
