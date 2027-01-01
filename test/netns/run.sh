#!/bin/sh
# The P2 checkpoint of docs/swarm.md: agents in separate network namespaces,
# each home network behind its own NAT with UDP dropped, pair through a real
# `factor rendezvous` on the "internet" between them and complete tasks
# through it.
#
# Run it as root, with each one-way WAN delay to measure at; results land in
# $NETNS_OUT (default /tmp/factor-netns):
#
#   make build && go test -c -tags netns -o /tmp/swarm.test ./internal/swarm
#   pkexec --keep-cwd /usr/bin/env NETNS_OUT=/tmp/factor-netns /bin/sh test/netns/run.sh ./factor /tmp/swarm.test 0 20
set -eu
BIN=$(realpath "$1") TEST=$(realpath "$2")
shift 2
OUT=${NETNS_OUT:-/tmp/factor-netns}
UDP=drop
. "$(dirname "$0")/net.sh"
trap cleanup EXIT

agents() { # agents DELAY
  dir="$OUT/delay-${1}ms"
  rm -rf "$dir" && mkdir -p "$dir/shared"
  ip netns exec fx-wan "$BIN" rendezvous --listen 10.99.1.1:8740 --data "$dir/rendezvous" --init \
    >"$dir/rendezvous.log" 2>&1 &
  sleep 1
  ip netns exec fx-desk ping -c 3 -q 10.99.1.1 | tail -1 >"$dir/rtt.txt"
  pids=""
  for role in desk home lap; do
    ip netns exec "fx-$role" env NETNS_ROLE=$role NETNS_DIR="$dir/shared" NETNS_RENDEZVOUS=ws://10.99.1.1:8740 \
      "$TEST" -test.run '^TestNetnsAgent$' -test.v -test.timeout 180s >"$dir/$role.log" 2>&1 &
    pids="$pids $!"
  done
  rc=0
  for p in $pids; do wait "$p" || rc=1; done
  echo "==> one-way WAN delay ${1} ms: $( [ $rc = 0 ] && echo pass || echo FAIL ), $(cat "$dir/rtt.txt")"
  [ -f "$dir/shared/result.json" ] && cat "$dir/shared/result.json"
  return $rc
}

[ $# -gt 0 ] || set -- 0
status=0
for d in "$@"; do
  setup "$d"
  agents "$d" || status=1
done
[ -n "${PKEXEC_UID:-}" ] && chown -R "$PKEXEC_UID" "$OUT"
exit $status
