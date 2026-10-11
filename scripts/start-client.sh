#!/bin/bash
# VLAN-FRP 客户端启动脚本
# 期望与 vlan-frpc、client.yaml 位于同一目录 (release 包布局)

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
BIN_FILE="${SCRIPT_DIR}/vlan-frpc"
CONFIG_FILE="${CLIENT_CONFIG:-${SCRIPT_DIR}/client.yaml}"

# 检查二进制
if [ ! -x "${BIN_FILE}" ]; then
    echo "❌ 未找到客户端二进制: ${BIN_FILE}"
    echo "   请先执行 ./build.sh 构建release包"
    exit 1
fi

# 检查配置文件，不存在时生成默认配置 (与 configs/client.yaml 保持一致)
if [ ! -f "${CONFIG_FILE}" ]; then
    echo "⚠️  配置文件不存在: ${CONFIG_FILE}"
    echo "正在创建默认配置..."
    cat > "${CONFIG_FILE}" << 'EOF'
server_addr: "127.0.0.1:7000"  # 服务端地址 host:port
verify_code: "vlan-frp-2024"   # 接入验证码，须与服务端一致
client_name: "client-1"        # 客户端名称，集群内需唯一
tun_name: "vlan0"              # TUN 设备名（仅 Linux 生效）
tun_enabled: true              # 是否启用 TUN 虚拟网卡，非 Linux 平台自动降级
reconnect_interval: 5s         # 断线重连间隔
heartbeat_interval: 30s        # 心跳间隔，必须小于服务端 heartbeat_timeout
EOF
    echo "✅ 默认配置已创建，请编辑 ${CONFIG_FILE} 修改配置"
fi

echo "========================================="
echo "  VLAN-FRP Client"
echo "========================================="
echo "配置文件: ${CONFIG_FILE}"

exec "${BIN_FILE}" -c "${CONFIG_FILE}"
