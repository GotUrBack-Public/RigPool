#!/usr/bin/env bash
# Collects the llama.cpp files that differ from the official package.
# Usage: pack.sh <folder with the programs> <license of llama.cpp> <target folder>
set -euo pipefail
from=$1 license=$2 to=$3

mkdir -p "$to"
if [ -e "$from/llama-server.exe" ]; then
  files=(llama-server.exe llama-server-impl.dll llama-common.dll llama.dll ggml-rpc.dll)
  for f in "${files[@]}"; do cp "$from/$f" "$to/"; done
else
  # The official package has links to these names. Copying onto the versioned
  # file keeps them intact.
  for f in llama-server libllama-server-impl.so libggml-rpc.so; do cp "$from/$f" "$to/"; done
  for lib in libllama-common.so libllama.so; do
    real=$(readlink -f "$from/$lib")
    cp "$real" "$to/$(basename "$real")"
  done
fi
cp "$license" "$to/LICENSE-llama.cpp"
ls -l "$to"
