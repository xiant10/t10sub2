#!/bin/sh
set -e

# Fix data directory permissions when running as root.
# Docker named volumes / host bind-mounts may be owned by root,
# preventing the non-root t10sub2 user from writing files.
if [ "$(id -u)" = "0" ]; then
    mkdir -p /app/data
    # Use || true to avoid failure on read-only mounted files (e.g. config.yaml:ro)
    chown -R t10sub2:t10sub2 /app/data 2>/dev/null || true
    # Re-invoke this script as t10sub2 so the flag-detection below
    # also runs under the correct user.
    exec su-exec t10sub2 "$0" "$@"
fi

# Compatibility: if the first arg looks like a flag (e.g. --help),
# prepend the default binary so it behaves the same as the old
# ENTRYPOINT ["/app/t10sub2"] style.
if [ "${1#-}" != "$1" ]; then
    set -- /app/t10sub2 "$@"
fi

exec "$@"
