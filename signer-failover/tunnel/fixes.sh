#!/bin/bash
# published override + watchdog, then a corrected override
D=/etc/systemd/system/wg-quick@wg0.service.d; W=/etc/systemd/system/networking.service.d
row(){ printf '%-52s unit=%-9s dev=%-7s signer=%s\n' "$1" "$(systemctl is-active wg-quick@wg0)" "$([ -e /sys/class/net/wg0 ] && echo present || echo MISSING)" "$(curl -s -o /dev/null -m 2 http://10.10.0.2:9000/upcheck && echo ok || echo FAIL)"; }
clean(){ rm -rf $D $W; systemctl daemon-reload; systemctl start networking; systemctl restart wg-quick@wg0; sleep 1; }
bind(){ mkdir -p $D; printf '[Unit]\nBindsTo=networking.service\nAfter=networking.service\n' > $D/o.conf; systemctl daemon-reload; systemctl restart wg-quick@wg0; sleep 1; }
published_watchdog(){ ip link show wg0 >/dev/null 2>&1 && ping -c1 -W1 10.10.0.2 >/dev/null || { echo "   watchdog: restarting tunnel"; systemctl restart wg-quick@wg0; sleep 1; }; }
clean; bind
systemctl stop networking; systemctl start networking; sleep 1; row "published override, stop+start"; published_watchdog; row "  + published watchdog"
ip link del wg0; row "wg0 deleted"; published_watchdog; row "  + published watchdog"
systemctl kill -s STOP signer; row "signer hung"; published_watchdog; row "  + published watchdog"; systemctl kill -s CONT signer
clean; bind; mkdir -p $W; printf '[Unit]\nWants=wg-quick@wg0.service\n' > $W/o.conf; systemctl daemon-reload
systemctl stop networking; systemctl start networking; sleep 2; row "corrected (BindsTo + Wants), stop+start"
systemctl restart networking; sleep 2; row "corrected (BindsTo + Wants), restart"
clean
