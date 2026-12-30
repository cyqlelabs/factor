#!/bin/sh
# Builds libtinyasr-linux-x86_64.so, the speech recognizer speechserver.py
# downloads (TINYASR_LIBRARY). To publish a new one: attach it to a release tag
# of its own, and move TINYASR_LIBRARY_URL and TINYASR_LIBRARY_SHA256 to it.
#
# old-cpu.patch does two things to Telegram's source. It adds kernels for
# processors without AVX2, where TinyASR runs plain code too slow to keep up
# with speech. And it has a recording read again when the detector heard speech
# in it and the recognizer wrote nothing, which is how it missed a word said
# alone ("hola", "dale").
#
# Needs cargo, zig and cargo-zigbuild (pip install ziglang cargo-zigbuild), which
# is what makes a library that loads on a C library from 2012.
set -eu

COMMIT=c2e03f26442ab2e4b9e14c3919a85eede2f86d84
here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$PWD/libtinyasr-linux-x86_64.so}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

git -C "$work" init -q
git -C "$work" fetch -q --depth 1 https://github.com/dkaraush/tinyasr "$COMMIT"
git -C "$work" checkout -q FETCH_HEAD
git -C "$work" apply "$here/old-cpu.patch"
cd "$work"
# The plain kernels and the ones an old processor gets have to agree.
cargo test -q --release
TINYASR_X86=sse2 cargo test -q --release
cargo zigbuild -q --release --lib --features c-api --target x86_64-unknown-linux-gnu.2.17
cp target/x86_64-unknown-linux-gnu/release/libtinyasr.so "$out"
sha256sum "$out"
