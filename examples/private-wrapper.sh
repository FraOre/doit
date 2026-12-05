#!/bin/sh
set -e

if [ -z "$DOIT_NATIVE_CLI" ]; then
  echo "DOIT_NATIVE_CLI must name the private native CLI executable" >&2
  exit 64
fi

case "$DOIT_NATIVE_CLI" in
  /*) ;;
  *)
    echo "DOIT_NATIVE_CLI must be an absolute path" >&2
    exit 64
    ;;
esac

if [ ! -x "$DOIT_NATIVE_CLI" ]; then
  echo "DOIT_NATIVE_CLI is not executable" >&2
  exit 126
fi

exec "$DOIT_NATIVE_CLI" "$@"
