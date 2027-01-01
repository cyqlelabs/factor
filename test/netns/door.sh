#!/bin/sh
# The direct path of docs/connect.md across two home networks: an outside agent on one
# (lap) is let in by a Factor on the other (home) through a real `factor rendezvous`. With
# UDP let through, the two find each other and go on once the rendezvous is gone. With it
# dropped, the agent keeps to the relay and no request is late for it.
#
# Run it as root:
#
#   make build && go test -c -tags netns -o /tmp/guest.test ./internal/connections/guest
#   pkexec --keep-cwd /usr/bin/env NETNS_OUT=/tmp/factor-netns /bin/sh test/netns/door.sh ./factor /tmp/guest.test
set -eu
BIN=$(realpath "$1") TEST=$(realpath "$2")
OUT=${NETNS_OUT:-/tmp/factor-netns}
. "$(dirname "$0")/net.sh"
trap cleanup EXIT

door() { # door pass|drop
  UDP=$1
  setup 20
  dir="$OUT/udp-$UDP"
  rm -rf "$dir" && mkdir -p "$dir/shared"
  ip netns exec fx-wan "$BIN" rendezvous --listen 10.99.1.1:8740 --stun 10.99.1.1:3478 --data "$dir/rendezvous" --init \
    >"$dir/rendezvous.log" 2>&1 &
  rendezvous=$!
  sleep 1
  pids=""
  for role in home lap; do
    ip netns exec "fx-$role" env NETNS_ROLE=$role NETNS_UDP="$UDP" NETNS_DIR="$dir/shared" NETNS_RENDEZVOUS=ws://10.99.1.1:8740 \
      "$TEST" -test.run '^TestNetnsDoor$' -test.v -test.timeout 60s >"$dir/$role.log" 2>&1 &
    pids="$pids $!"
  done
  for _ in $(seq 300); do
    [ -f "$dir/shared/cut" ] && { kill $rendezvous; touch "$dir/shared/gone"; break; }
    [ -f "$dir/shared/done" ] && break
    sleep 0.2
  done
  rc=0
  for p in $pids; do wait "$p" || rc=1; done
  echo "==> UDP $UDP: $( [ $rc = 0 ] && echo pass || echo FAIL )"
  grep -h "took\|_test.go" "$dir/lap.log" "$dir/home.log" || true
  return $rc
}

status=0
for udp in pass drop; do door $udp || status=1; done
[ -n "${PKEXEC_UID:-}" ] && chown -R "$PKEXEC_UID" "$OUT"
exit $status
