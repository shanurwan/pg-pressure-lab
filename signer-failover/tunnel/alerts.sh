#!/bin/bash
# published vs corrected detection, evaluated by a real Prometheus (2 s scrape)
noov(){ rm -rf /etc/systemd/system/wg-quick@wg0.service.d; systemctl daemon-reload; }; noov
systemctl start networking; systemctl restart wg-quick@wg0
mkdir -p /run/textfile; systemctl stop ne sprobe prom 2>/dev/null; sleep 1
cat > /usr/local/bin/sprobe.sh <<'X'
#!/bin/bash
# end-to-end check: tunnel handshake age and a real answer from the signer
while :; do
 h=$(wg show wg0 latest-handshakes 2>/dev/null | awk '{print $2}'); u=0; curl -sf -m 1 -o /dev/null http://10.10.0.2:9000/upcheck && u=1
 { echo "signer_reachable $u"; echo "signer_tunnel_last_handshake_seconds ${h:-0}"; } > /run/textfile/s.tmp; mv /run/textfile/s.tmp /run/textfile/signer.prom; sleep 1
done
X
chmod +x /usr/local/bin/sprobe.sh; systemd-run -q --unit sprobe /usr/local/bin/sprobe.sh
systemd-run -q --unit ne /usr/local/bin/node_exporter --web.listen-address=127.0.0.1:9100 --collector.textfile.directory=/run/textfile
mkdir -p /run/p; cat > /run/p/rules.yml <<'X'
groups:
- name: tunnel
  interval: 2s
  rules:
  - {alert: node_network_up_eq_0, expr: 'node_network_up{device="wg0"} == 0'}
  - {alert: wg0_absent, expr: 'absent(node_network_info{device="wg0"})'}
  - {alert: signer_unreachable, expr: 'signer_reachable == 0 or absent(signer_reachable)'}
X
cat > /run/p/p.yml <<'X'
global: {scrape_interval: 2s, evaluation_interval: 2s}
rule_files: [/run/p/rules.yml]
scrape_configs: [{job_name: n, static_configs: [{targets: ['127.0.0.1:9100']}]}]
X
promtool check config /run/p/p.yml | tail -2
systemd-run -q --unit prom prometheus --config.file=/run/p/p.yml --storage.tsdb.path=/run/p/d --web.listen-address=127.0.0.1:9090
show(){ sleep 14; printf '%-28s ping=%-4s firing: %s\n' "$1" "$(ping -c1 -W1 10.10.0.2 >/dev/null && echo ok || echo FAIL)" "$(curl -s 127.0.0.1:9090/api/v1/alerts | jq -r '[.data.alerts[]|select(.state=="firing").labels.alertname]|sort|join(", ")')"; }
sleep 5; show "healthy"
ip link del wg0; show "wg0 gone"; systemctl restart wg-quick@wg0; show "healthy again"

systemctl kill -s STOP signer; show "signer process hung"; systemctl kill -s CONT signer; show "healthy again"
