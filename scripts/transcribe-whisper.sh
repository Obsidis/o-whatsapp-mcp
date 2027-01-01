#!/bin/sh
# Transcribes one audio file on this machine and prints only the text.
#
# Use it with:  wa-mcp serve --transcribe-cmd /path/to/transcribe-whisper.sh
#
# Needs whisper-ctranslate2 (pipx install whisper-ctranslate2). The first
# run downloads the model; after that nothing leaves the machine.
#
# Settings (environment variables):
#   WA_WHISPER_MODEL    model name (default: large-v3-turbo)
#   WA_WHISPER_DEVICE   cpu or cuda (default: cpu)
#   WA_WHISPER_COMPUTE  compute type (default: int8)
#   WA_WHISPER_BIN      path to whisper-ctranslate2
set -eu

file=${1:?usage: transcribe-whisper.sh <audio file>}
bin=${WA_WHISPER_BIN:-}
if [ -z "$bin" ]; then
  bin=$(command -v whisper-ctranslate2 || true)
  [ -n "$bin" ] || bin="$HOME/.local/bin/whisper-ctranslate2"
fi

# The tool writes its result to a file. Use a private directory next to
# the audio and remove it on exit, whatever happens.
out=$(mktemp -d "$(dirname "$file")/whisper.XXXXXX")
trap 'rm -rf "$out"' EXIT
trap 'exit 1' INT TERM

"$bin" "$file" \
  --model "${WA_WHISPER_MODEL:-large-v3-turbo}" \
  --device "${WA_WHISPER_DEVICE:-cpu}" \
  --compute_type "${WA_WHISPER_COMPUTE:-int8}" \
  --output_dir "$out" --output_format txt \
  --verbose False --print_colors False >/dev/null 2>&1

# One line of text, whatever the file was called.
cat "$out"/*.txt | tr '\n' ' '
