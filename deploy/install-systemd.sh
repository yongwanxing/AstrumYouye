#!/usr/bin/env bash
# 安装并启动 AstrumYouye 主程序 + 纯 Go 小女仆执行器 systemd 守护服务（幂等，可重复执行）
set -euo pipefail

ROOT="${ASTRUM_ROOT:-/root/AstrumYouye}"

install_unit() {
  local svc="$1"
  local src="$ROOT/deploy/${svc}.service"
  local dst="/etc/systemd/system/${svc}.service"
  if [[ ! -f "$src" ]]; then
    echo "[ERROR] 未找到服务文件: $src" >&2
    exit 1
  fi
  sed "s|/root/AstrumYouye|$ROOT|g" "$src" > "$dst"
  chmod 644 "$dst"
}

chmod +x "$ROOT/bin/AstrumYouye-linux-amd64" "$ROOT/bin/AstrumMaidRunner-linux-amd64" "$ROOT/bin/migrate-linux-amd64" "$ROOT/start.sh" 2>/dev/null || true

install_unit "astrumyouye"
install_unit "astrum-maid-runner"

# 将当前登录 shell 的 PATH 写入小女仆服务（保留 nvm/fnm/conda/python3/rembg 等全部工具路径）
if [[ -n "${PATH:-}" ]]; then
  sed -i "s|^Environment=TZ=Asia/Shanghai$|Environment=TZ=Asia/Shanghai\nEnvironment=\"PATH=${PATH}\"|" /etc/systemd/system/astrum-maid-runner.service
fi

systemctl daemon-reload
systemctl enable astrumyouye astrum-maid-runner
systemctl restart astrumyouye
systemctl restart astrum-maid-runner

sleep 2
echo "=== astrumyouye ==="
systemctl --no-pager --lines=8 status astrumyouye || true
echo "=== astrum-maid-runner ==="
systemctl --no-pager --lines=8 status astrum-maid-runner || true
echo "=== 小女仆环境自检 ==="
"$ROOT/bin/AstrumMaidRunner-linux-amd64" --root "$ROOT" --print-env || true
