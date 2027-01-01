# Two home networks behind a router each, with the "internet" between them, in network
# namespaces. Sourced by the checks here, which run as root.
#
#   wan        10.99.1.1  the rendezvous
#   r1         NAT for lan 1: desk 192.168.1.2, lap 192.168.1.3
#   r2         NAT for lan 2: home 192.168.1.3 (the same address as lap)
NS="fx-wan fx-r1 fx-r2 fx-desk fx-lap fx-home"

cleanup() {
  for n in $NS; do
    ip netns pids "$n" 2>/dev/null | xargs -r kill 2>/dev/null || true
    ip netns del "$n" 2>/dev/null || true
  done
}

veth() { # veth NS1 IF1 NS2 IF2
  ip link add "$2" netns "$1" type veth peer name "$4" netns "$3"
  ip -n "$1" link set "$2" up
  ip -n "$3" link set "$4" up
}

# A router lets in only what somebody behind it asked for, and with $UDP set to drop no
# UDP either way.
router() { # router NS WAN-ADDR
  ip -n "$1" addr add "$2/24" dev wan
  ip -n "$1" route add default via "${2%.*}.1"
  ip netns exec "$1" sysctl -qw net.ipv4.ip_forward=1
  ip netns exec "$1" nft -f - <<EOF
table ip nat {
  chain postrouting {
    type nat hook postrouting priority srcnat; policy accept;
    oifname "wan" masquerade
  }
}
table ip filter {
  chain input {
    type filter hook input priority 0; policy accept;
    iifname "wan" ct state established,related accept
    iifname "wan" meta l4proto udp drop
  }
  chain forward {
    type filter hook forward priority 0; policy accept;
    $([ "${UDP:-pass}" = drop ] && echo meta l4proto udp drop)
    iifname "wan" ct state established,related accept
    iifname "wan" drop
  }
}
EOF
  ip -n "$1" link add lan type bridge
  ip -n "$1" addr add 192.168.1.1/24 dev lan
  ip -n "$1" link set lan up
}

host() { # host NS ROUTER ADDR
  veth "$1" eth0 "$2" "p-$1"
  ip -n "$2" link set "p-$1" master lan
  ip -n "$1" addr add "$3/24" dev eth0
  ip -n "$1" route add default via 192.168.1.1
}

delay() { # delay MS: one way, on every WAN link in both directions
  ip netns exec fx-wan tc qdisc replace dev w1 root netem delay "${1}ms"
  ip netns exec fx-wan tc qdisc replace dev w2 root netem delay "${1}ms"
  ip netns exec fx-r1 tc qdisc replace dev wan root netem delay "${1}ms"
  ip netns exec fx-r2 tc qdisc replace dev wan root netem delay "${1}ms"
}

# setup builds the networks. It runs under set -e, so a step that fails
# stops the script instead of reading later as an agent timing out.
setup() { # setup DELAY
  cleanup
  for n in $NS; do ip netns add "$n"; ip -n "$n" link set lo up; done
  veth fx-wan w1 fx-r1 wan
  veth fx-wan w2 fx-r2 wan
  ip -n fx-wan addr add 10.99.1.1/24 dev w1
  ip -n fx-wan addr add 10.99.2.1/24 dev w2
  ip netns exec fx-wan sysctl -qw net.ipv4.ip_forward=1
  router fx-r1 10.99.1.2
  router fx-r2 10.99.2.2
  host fx-desk fx-r1 192.168.1.2
  host fx-lap fx-r1 192.168.1.3
  host fx-home fx-r2 192.168.1.3
  delay "$1"
}
