#!/usr/bin/env bash
# Replace each Windows executable in dist with a ZIP that adds LAME, its license
# and the matching MSYS2 source package. LAME 3.100 needs no extra decoder DLL.
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() {
  curl -fsSL --retry 3 "https://repo.msys2.org/mingw/$1" -o "$tmp/${1##*/}"
  echo "$2  $tmp/${1##*/}" | sha256sum -c -
}

source_pkg=mingw-w64-lame-3.100-3.src.tar.zst
fetch "sources/$source_pkg" dfd51143ea25aa0b67f5d355127b8a89a27379b1b128f0b2f9eed7c3327656ab
tar -xOf "$tmp/$source_pkg" mingw-w64-lame/lame-3.100.tar.gz |
  tar -xzOf - lame-3.100/COPYING > "$tmp/COPYING-LAME.txt"

package() {
  local exe=$1 pkg=$2 sha256=$3
  fetch "$pkg" "$sha256"
  tar -xOf "$tmp/${pkg##*/}" "${pkg%%/*}/bin/libmp3lame-0.dll" > "$tmp/libmp3lame-0.dll"
  mv "$exe" "$tmp/encoder.exe"
  zip -qj -MM "${exe%.exe}.zip" "$tmp/encoder.exe" "$tmp/libmp3lame-0.dll" \
    LICENSE.md THIRD_PARTY_NOTICES "$tmp/COPYING-LAME.txt" "$tmp/$source_pkg"
}

package dist/*-windows-amd64.exe clang64/mingw-w64-clang-x86_64-lame-3.100-3-any.pkg.tar.zst \
  0ee7bab16c09fbe321ec1e8a7614da31ccd3658997645743559a4f1010d57b0d
package dist/*-windows-arm64.exe clangarm64/mingw-w64-clang-aarch64-lame-3.100-3-any.pkg.tar.zst \
  d5d3b5c7df1464c2dba2ccd1b42b84dca489d0eb5502f8b75ac3a566df932cb1
