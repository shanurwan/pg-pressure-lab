#!/bin/bash
# state after each fault, one mitigation at a time
st(){ L=$1; sleep ${2:-1}; printf '%-46s unit=%-9s dev=%-7s ping=%-4s signer=%-4s metric=[%s]\n' "$L" "$(systemctl is-active wg-quick@wg0)" "$([ -e /sys/class/net/wg0 ] && echo present || echo MISSING)" "$(ping -c1 -W1 10.10.0.2 >/dev/null && echo ok || echo FAIL)" "$(curl -s -o /dev/null -m 2 http://10.10.0.2:9000/upcheck && echo ok || echo FAIL)" "$(curl -s 127.0.0.1:9100/metrics | grep '^node_network_up{.*wg0' | tr -d '\n')"; }
D=/etc/systemd/system/wg-quick@wg0.service.d
ov(){ mkdir -p $D; printf '[Unit]\nBindsTo=networking.service\nAfter=networking.service\n' > $D/o.conf; systemctl daemon-reload; }
noov(){ rm -rf $D; systemctl daemon-reload; }
fix(){ systemctl start networking; systemctl restart wg-quick@wg0; sleep 1; }
echo "## no override"; noov; fix; st healthy
systemctl restart networking; st "networking restart"
fix; systemctl stop networking; systemctl start networking; st "networking stop, then start"
fix; ip link del wg0; st "wg0 deleted (state in the post)"; 
echo "## published override"; ov; fix; st healthy
systemctl restart networking; st "networking restart"
fix; systemctl stop networking; st "networking stop"; systemctl start networking; st "networking stop, then start"
fix; ip link del wg0; st "wg0 deleted (state in the post)"
systemctl stop wg-quick@wg0 2>/dev/null; fix; st "recovered?"
echo "## signer-side faults"
systemctl kill -s STOP signer; st "signer process hung"; systemctl kill -s CONT signer; st "resumed"
journalctl -u wg-quick@wg0 -n 6 --no-pager
