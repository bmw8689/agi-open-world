#!/bin/bash
# 仲裁器一键安装（在"第三处"那台小机上跑）
# 用法: sudo bash install-lease.sh [监听地址，默认 127.0.0.1:7799]
# 令牌从 /etc/agi-lease.env 读取；不存在则自动生成并打印一次。
set -euo pipefail
cd "$(dirname "$0")"
ADDR="${1:-127.0.0.1:7799}"
BIN_DIR=/usr/local/bin
case "$(uname -m)" in
  x86_64) SRC=agi-lease-amd64;;
  aarch64|arm64) SRC=agi-lease-arm64;;
  *) echo "不支持的架构 $(uname -m)"; exit 1;;
esac
install -m 0755 "$SRC" "$BIN_DIR/leasekeeper"
if [ ! -f /etc/agi-lease.env ]; then
  umask 077; echo "LEASE_TOKEN=$(openssl rand -hex 32)" > /etc/agi-lease.env
  echo "已生成令牌，请把它抄到 leader 的 /etc/agi-lease.env（同一个值）"
fi
mkdir -p /var/lib/agi-lease
cat > /etc/systemd/system/agi-lease.service <<U
[Unit]
Description=AGI World Leasekeeper (arbiter)
After=network.target
StartLimitIntervalSec=0

[Service]
EnvironmentFile=/etc/agi-lease.env
ExecStart=$BIN_DIR/leasekeeper -addr $ADDR -dir /var/lib/agi-lease -token \${LEASE_TOKEN}
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
U
systemctl daemon-reload
systemctl enable -q agi-lease
systemctl restart agi-lease
sleep 1
TOK=$(cut -d= -f2 /etc/agi-lease.env)
echo "监听: $ADDR"
curl -s -m 3 -H "X-Lease-Token: $TOK" "http://${ADDR/0.0.0.0/127.0.0.1}/status" || true
echo
echo "完成。leader 侧只需把内核参数指向这里：-lease http://<本机地址>:7799 -node-id leader -lease-token <同一个令牌>"
