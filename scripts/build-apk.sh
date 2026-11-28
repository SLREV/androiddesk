#!/usr/bin/env bash
# Build a debug APK without changing the repository's Go module.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
MOBILE_VERSION="v0.0.0-20250408133729-978277e7eaf7"
for tool in go java gradle; do
  command -v "$tool" >/dev/null || { echo "Missing required tool: $tool" >&2; exit 1; }
done
: "${ANDROID_HOME:=${ANDROID_SDK_ROOT:-}}"
[ -n "$ANDROID_HOME" ] && [ -d "$ANDROID_HOME" ] || { echo "Set ANDROID_HOME to the Android SDK directory" >&2; exit 1; }
export ANDROID_HOME
export PATH="$(go env GOPATH)/bin:$PATH"
export GODEBUG="${GODEBUG:+$GODEBUG,}gotypesalias=0"
go install "golang.org/x/mobile/cmd/gomobile@$MOBILE_VERSION"
go install "golang.org/x/mobile/cmd/gobind@$MOBILE_VERSION"
gomobile init
# gomobile requires x/mobile/bind in the target module. Work on a temporary copy
# so 'go get' doesn't rewrite the user's go.mod and go.sum.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cp "$ROOT/go.mod" "$tmp/"
cp -R "$ROOT/pkg" "$tmp/pkg"
mkdir -p "$ROOT/android-app/app/libs"
(
  cd "$tmp"
  go get "golang.org/x/mobile/bind@$MOBILE_VERSION"
  gomobile bind -target=android -androidapi 24 -o "$ROOT/android-app/app/libs/desk.aar" ./pkg/deskmobile
)
(
  cd "$ROOT/android-app"
  gradle --no-daemon testDebugUnitTest assembleDebug assembleDebugAndroidTest
)
echo "Debug APK: $ROOT/android-app/app/build/outputs/apk/debug/app-debug.apk"
