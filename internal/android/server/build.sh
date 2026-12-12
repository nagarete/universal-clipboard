#!/bin/sh
# Rebuild internal/android/uclip-server.dex. Needs a JDK and the Android SDK
# (any platform jar plus build-tools for d8).
set -eu
cd "$(dirname "$0")"
SDK=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Android/Sdk}}
JAR=$(ls -d "$SDK"/platforms/android-*/android.jar | sort -V | tail -1)
D8=$(ls -d "$SDK"/build-tools/*/d8 | sort -V | tail -1)
OUT=$(mktemp -d)
trap 'rm -rf "$OUT"' EXIT
mkdir -p "$OUT/classes" "$OUT/stubs"
javac -source 11 -target 11 -nowarn -classpath "$JAR" -d "$OUT/stubs" stubs/android/content/*.java
javac -source 11 -target 11 -nowarn -classpath "$JAR:$OUT/stubs" -d "$OUT/classes" src/dev/uclip/*.java
"$D8" --release --min-api 29 --lib "$JAR" --classpath "$OUT/stubs" --output "$OUT" $(find "$OUT/classes" -name '*.class')
cp "$OUT/classes.dex" ../uclip-server.dex
echo "wrote internal/android/uclip-server.dex"
