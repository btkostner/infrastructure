#!/bin/sh
set -eu
exec /usr/bin/tini -g -- /usr/local/bin/opencode-coordinator worker
