#!/bin/bash
# VLAN-FRP 服务端启动脚本
# 期望与 vlan-frps、server.yaml 位于同一目录 (release 包布局)

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
BIN_FILE="${SCRIPT_DIR}/vlan-frps"
CONFIG_FILE="${SERVER_CONFIG:-${SCRIPT_DIR}/server.yaml}"

# 检查二进制
if [ ! -x "${BIN_FILE}" ]; then
    echo "❌ 未找到服务端二进制: ${BIN_FILE}"
    echo "   请先执行 ./build.sh 构建release包"
    exit 1
fi

# 检查配置文件，不存在时生成默认配置 (与 configs/server.yaml 保持一致)
if [ ! -f "${CONFIG_FILE}" ]; then
    echo "⚠️  配置文件不存在: ${CONFIG_FILE}"
    echo "正在创建默认配置..."
    cat > "${CONFIG_FILE}" << 'EOF'
listen: ":7000"                # TCP 监听地址（控制通道 + 数据中继）
udp_listen: ":7001"            # UDP 监听地址（数据/心跳）
subnet: "10.0.0.0/24"          # 虚拟 IP 子网
verify_code: "vlan-frp-2024"   # 客户端接入验证码
heartbeat_interval: 10s        # 心跳检查周期
heartbeat_timeout: 30s         # 心跳超时，必须大于 heartbeat_interval
dashboard_addr: ":7500"        # Dashboard 监听地址，留空则不启动
dashboard_user: "admin"        # Dashboard 用户名
dashboard_pass: "admin"        # Dashboard 密码，生产环境务必修改
log_file: ""                   # 日志文件路径，留空输出到 stdout
EOF
    echo "✅ 默认配置已创建，请编辑 ${CONFIG_FILE} 修改配置"
fi

echo "========================================="
echo "  VLAN-FRP Server"
echo "========================================="
echo "配置文件: ${CONFIG_FILE}"

exec "${BIN_FILE}" -c "${CONFIG_FILE}"
