#!/bin/bash
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq; apt-get install -y -qq ifupdown wireguard-tools prometheus curl jq iputils-ping >/dev/null 2>&1
systemctl disable --now prometheus prometheus-node-exporter >/dev/null 2>&1
tar xzf ne.tgz --strip-components=1 -C /usr/local/bin --wildcards '*/node_exporter'
cat /etc/network/interfaces; ls /etc/network/interfaces.d
umask 077; cd /etc/wireguard; for h in v s; do [ -f $h.key ] || wg genkey | tee $h.key | wg pubkey > $h.pub; done
cat > wg0.conf <<X
[Interface]
Address = 10.10.0.1/24
PrivateKey = $(cat v.key)
[Peer]
PublicKey = $(cat s.pub)
Endpoint = 10.9.0.2:51820
AllowedIPs = 10.10.0.2/32
PersistentKeepalive = 15
X
umask 022
printf 'auto wan0\niface wan0 inet static\n  address 10.9.0.1/24\n' > /etc/network/interfaces.d/wan0
ip netns add signer; ip link add wan0 type veth peer name s0 netns signer
N="ip netns exec signer"
$N ip addr add 10.9.0.2/24 dev s0; $N ip link set s0 up; $N ip link set lo up
$N ip link add wg0 type wireguard; $N wg set wg0 listen-port 51820 private-key s.key peer $(cat v.pub) allowed-ips 10.10.0.1/32
$N ip addr add 10.10.0.2/24 dev wg0; $N ip link set wg0 up
cat > /usr/local/bin/signer.py <<'X'
from http.server import *
class H(BaseHTTPRequestHandler):
    def do_GET(s): s.send_response(200); s.end_headers(); s.wfile.write(b"OK")
    def log_message(s,*a): pass
ThreadingHTTPServer(("10.10.0.2",9000),H).serve_forever()
X
systemd-run -q --unit signer -p NetworkNamespacePath=/run/netns/signer python3 /usr/local/bin/signer.py
systemd-run -q --unit ne /usr/local/bin/node_exporter --web.listen-address=127.0.0.1:9100
systemctl restart networking; systemctl enable -q --now wg-quick@wg0; sleep 2
systemctl is-active networking wg-quick@wg0 signer ne; systemctl show wg-quick@wg0 -p ActiveState,SubState,Type
curl -s -m 3 http://10.10.0.2:9000/upcheck; echo
echo "HEALTHY operstate=$(cat /sys/class/net/wg0/operstate)"; curl -s 127.0.0.1:9100/metrics | grep -E 'node_network_(up|info|carrier)\{.*wg0'
systemctl cat networking | grep -vE '^#'
