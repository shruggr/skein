#!/usr/bin/env bash
# Refresh the chain instance image's committed copies of the chain app and the signer app
# (image/apps/chain, image/apps/signer: each app's etc/app.json and bin/*.wasm) from their folders:
# SKEIN_CHAIN_DIR (default: the skein-chain worktree beside this repository, ../wt-skein-chain-next) and
# SKEIN_SIGNER_DIR (default ../wt-skein-signer-next). Run it in the same commit as a change of either
# app the stock host should carry.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
chain="${SKEIN_CHAIN_DIR:-$root/../wt-skein-chain-next}"
signer="${SKEIN_SIGNER_DIR:-$root/../wt-skein-signer-next}"
for pair in "chain:$chain" "signer:$signer"; do
  name="${pair%%:*}"
  src="${pair#*:}"
  dst="$here/image/apps/$name"
  rm -rf "$dst"
  mkdir -p "$dst/etc" "$dst/bin"
  cp "$src/etc/app.json" "$dst/etc/app.json"
  cp "$src"/bin/*.wasm "$dst/bin/"
  sha256sum "$dst"/bin/*.wasm
done
