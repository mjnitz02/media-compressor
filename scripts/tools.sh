#!/usr/bin/env bash
# Downloads the pinned command-line tools into .tools/, which is gitignored.
# Nothing is installed system-wide, and deleting .tools removes all of it.
#
# Dependabot can't read these pins, so bump them by hand: change the version and
# both checksums. The next task that needs a tool downloads it.
set -euo pipefail

GITLEAKS_VERSION=8.30.1
GOLANGCI_VERSION=2.16.0

case "$(uname -s)-$(uname -m)" in
  Darwin-arm64)
    GITLEAKS_PLATFORM=darwin_arm64
    GITLEAKS_SHA=b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5
    GOLANGCI_PLATFORM=darwin-arm64
    GOLANGCI_SHA=8f3104e0d219eab74e020263cc3b7a19f5b8868bbf4778ccce2eaaa86bfe5bcf
    ;;
  Linux-x86_64)
    GITLEAKS_PLATFORM=linux_x64
    GITLEAKS_SHA=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb
    GOLANGCI_PLATFORM=linux-amd64
    GOLANGCI_SHA=9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758
    ;;
  *)
    echo "Unsupported platform: $(uname -sm). Use Apple Silicon macOS or x86-64 Linux." >&2
    exit 1
    ;;
esac

cd "$(dirname "${BASH_SOURCE[0]}")/.."
mkdir -p .tools/bin .tools/dl

# fetch URL SHA256 FILE: skips the download if FILE is already the right one.
fetch() {
  echo "$2  $3" | shasum -a 256 -c - >/dev/null 2>&1 && return
  echo "Downloading ${1##*/}"
  curl -fsSL --retry 3 -o "$3" "$1"
  echo "$2  $3" | shasum -a 256 -c - >/dev/null || {
    echo "Checksum mismatch: $1" >&2
    exit 1
  }
}

# The stamp is written last, so an interrupted install runs again.
stamp="gitleaks $GITLEAKS_VERSION golangci-lint $GOLANGCI_VERSION"
if [ "$(cat .tools/versions 2>/dev/null)" = "$stamp" ]; then exit 0; fi

fetch "https://github.com/gitleaks/gitleaks/releases/download/v$GITLEAKS_VERSION/gitleaks_${GITLEAKS_VERSION}_$GITLEAKS_PLATFORM.tar.gz" \
  "$GITLEAKS_SHA" .tools/dl/gitleaks.tar.gz
tar -xzf .tools/dl/gitleaks.tar.gz -C .tools/bin gitleaks
fetch "https://github.com/golangci/golangci-lint/releases/download/v$GOLANGCI_VERSION/golangci-lint-$GOLANGCI_VERSION-$GOLANGCI_PLATFORM.tar.gz" \
  "$GOLANGCI_SHA" .tools/dl/golangci-lint.tar.gz
tar -xzf .tools/dl/golangci-lint.tar.gz -C .tools/bin --strip-components 1 \
  "golangci-lint-$GOLANGCI_VERSION-$GOLANGCI_PLATFORM/golangci-lint"

echo "$stamp" >.tools/versions
