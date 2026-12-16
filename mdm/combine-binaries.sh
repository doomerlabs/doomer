#!/bin/bash
set -euo pipefail

inputs="${1:?Expected a directory with verified macOS binaries}"
/usr/bin/lipo -create "$inputs/doomer-arm64" "$inputs/doomer-amd64" -output "$inputs/doomer"
# Some lipo versions parse a second architecture as another input file.
/usr/bin/lipo "$inputs/doomer" -verify_arch arm64
/usr/bin/lipo "$inputs/doomer" -verify_arch x86_64
