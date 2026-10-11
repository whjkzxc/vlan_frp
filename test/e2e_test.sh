#!/usr/bin/env bash
# VLAN-FRP 端到端测试
#
# 从源码构建服务端与客户端，拉起完整的进程拓扑后验证:
#   1. go vet / go build 通过
#   2. 服务端启动，Dashboard 登录认证与 API 正常
#   3. 客户端注册、虚拟 IP 分配、客户端列表广播
#   4. 心跳保活
#   5. 数据面中继 (test/dataplane, 经真实 TCP 连接)
#   6. 错误验证码被拒绝
#   7. UDP P2P 打洞建立与中继兜底
#   8. 优雅退出与连接清理
#
# 用法: bash test/e2e_test.sh
# 日志与临时文件位于 test/.e2e_work/，测试失败时保留供排查。

set -u

cd "$(dirname "$0")/.."
ROOT="$(pwd)"
WORK="$ROOT/test/.e2e_work"
LOGS="$WORK/logs"
BIN="$WORK/bin"

# 测试专用端口与参数 (避免与常用端口冲突)
TCP_PORT=19700
UDP_PORT=19701
DASH_PORT=17500
SERVER="127.0.0.1:${TCP_PORT}"
DASHBOARD="127.0.0.1:${DASH_PORT}"
CODE="e2e-code-2026"
SUBNET="10.77.0.0/24"
IP_A="10.77.0.1"
IP_B="10.77.0.2"

PASS_COUNT=0
FAIL_COUNT=0
FAILED_CASES=()
CLIENT_PIDS=()
EXTRA_PIDS=()
SERVER_PID=""

pass() {
    PASS_COUNT=$((PASS_COUNT + 1))
    echo "[PASS] $1"
}

fail() {
    FAIL_COUNT=$((FAIL_COUNT + 1))
    FAILED_CASES+=("$1")
    echo "[FAIL] $1"
}

# wait_for <超时秒> <命令...>: 轮询执行命令，成功(退出码0)立即返回0，超时返回1
wait_for() {
    local timeout="$1"; shift
    local deadline=$((SECONDS + timeout))
    while :; do
        if "$@" >/dev/null 2>&1; then
            return 0
        fi
        [ $SECONDS -ge $deadline ] && return 1
        sleep 0.3
    done
}

proc_alive() { kill -0 "$1" 2>/dev/null; }
proc_exited() { ! proc_alive "$1"; }

dashboard_clients_count() {
    curl -s -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/clients" 2>/dev/null |
        python3 -c 'import json,sys; print(len(json.load(sys.stdin)))' 2>/dev/null
}

virtual_ips_ok() {
    curl -s -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/clients" 2>/dev/null |
        python3 -c '
import json, sys
clients = {c["client_name"]: c["virtual_ip"] for c in json.load(sys.stdin)}
ok = clients.get("client-a") == "10.77.0.1" and clients.get("client-b") == "10.77.0.2"
sys.exit(0 if ok else 1)
'
}

cleanup() {
    local pid
    for pid in "${EXTRA_PIDS[@]:-}" "${CLIENT_PIDS[@]:-}" "${SERVER_PID:-}"; do
        [ -n "$pid" ] && proc_alive "$pid" && kill -TERM "$pid" 2>/dev/null
    done
    for pid in "${EXTRA_PIDS[@]:-}" "${CLIENT_PIDS[@]:-}" "${SERVER_PID:-}"; do
        [ -n "$pid" ] && wait "$pid" 2>/dev/null
    done
}
trap cleanup EXIT

mkdir -p "$LOGS" "$BIN"

echo "=========================================="
echo " VLAN-FRP 端到端测试"
echo " 工作目录: $WORK"
echo "=========================================="

# ---------- T0: 静态检查与构建 ----------
echo ""
echo "--- T0 静态检查与构建 ---"

if go vet ./... >"$LOGS/go_vet.log" 2>&1; then
    pass "go vet ./..."
else
    fail "go vet ./... (见 $LOGS/go_vet.log)"
fi

if go build -o "$BIN/vlan-frps" ./cmd/server/ &&
    go build -o "$BIN/vlan-frpc" ./cmd/client/; then
    pass "go build server + client"
else
    echo "构建失败，测试无法继续 (见上方输出)。"
    exit 1
fi

# ---------- 生成测试配置 ----------
# 注意: 使用与代码 (pkg/config) 实际一致的字段名。
cat > "$WORK/server.yaml" <<EOF
listen: "127.0.0.1:${TCP_PORT}"
udp_listen: "127.0.0.1:${UDP_PORT}"
subnet: "${SUBNET}"
verify_code: "${CODE}"
heartbeat_interval: 10s
heartbeat_timeout: 45s
dashboard_addr: "127.0.0.1:${DASH_PORT}"
dashboard_user: "e2eadmin"
dashboard_pass: "e2epass"
log_file: ""
reservations_file: "${WORK}/reservations.json"
EOF

make_client_config() { # $1=文件 $2=名称 $3=验证码
    cat > "$1" <<EOF
server_addr: "${SERVER}"
verify_code: "$3"
client_name: "$2"
tun_enabled: false
heartbeat_interval: 3s
reconnect_interval: 2s
EOF
}
make_client_config "$WORK/client-a.yaml" "client-a" "$CODE"
make_client_config "$WORK/client-b.yaml" "client-b" "$CODE"
make_client_config "$WORK/client-c.yaml" "client-c" "wrong-code"

# ---------- T1: 服务端启动与 Dashboard ----------
echo ""
echo "--- T1 服务端启动与 Dashboard ---"

"$BIN/vlan-frps" -c "$WORK/server.yaml" >"$LOGS/server.log" 2>&1 &
SERVER_PID=$!

if wait_for 10 curl -s -o /dev/null "http://${DASHBOARD}/"; then
    pass "服务端启动，Dashboard 可访问"
else
    echo "服务端未能启动，日志:"
    cat "$LOGS/server.log"
    exit 1
fi

http_code=$(curl -s -o /dev/null -w '%{http_code}' "http://${DASHBOARD}/api/status")
if [ "$http_code" = "401" ]; then
    pass "未认证访问 /api/status 返回 401"
else
    fail "未认证访问 /api/status 期望 401，实际 $http_code"
fi

http_code=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H 'Content-Type: application/json' \
    -d '{"username":"e2eadmin","password":"nope"}' \
    "http://${DASHBOARD}/api/login")
if [ "$http_code" = "401" ]; then
    pass "错误口令登录返回 401"
else
    fail "错误口令登录期望 401，实际 $http_code"
fi

login_body=$(curl -s -c "$WORK/cookies.txt" -X POST \
    -H 'Content-Type: application/json' \
    -d '{"username":"e2eadmin","password":"e2epass"}' \
    "http://${DASHBOARD}/api/login")
if [ "$login_body" = '{"status":"ok"}' ]; then
    pass "Dashboard 登录成功"
else
    fail "Dashboard 登录失败: $login_body"
fi

status_json=$(curl -s -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/status")
count0=$(printf '%s' "$status_json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["client_count"])' 2>/dev/null)
subnet_got=$(printf '%s' "$status_json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["subnet"])' 2>/dev/null)
if [ "$count0" = "0" ] && [ "$subnet_got" = "$SUBNET" ]; then
    pass "/api/status 初始状态正确 (client_count=0, subnet=$SUBNET)"
else
    fail "/api/status 异常: $status_json"
fi

# ---------- T2: 客户端注册与虚拟 IP 分配 ----------
echo ""
echo "--- T2 客户端注册与虚拟 IP 分配 ---"

"$BIN/vlan-frpc" -c "$WORK/client-a.yaml" >"$LOGS/client-a.log" 2>&1 &
CLIENT_PIDS+=($!)
if wait_for 10 grep -q "registered: clientID=" "$LOGS/client-a.log"; then
    pass "client-a 注册成功"
else
    fail "client-a 未能完成注册 (见 $LOGS/client-a.log)"
fi

"$BIN/vlan-frpc" -c "$WORK/client-b.yaml" >"$LOGS/client-b.log" 2>&1 &
CLIENT_PIDS+=($!)
if wait_for 10 grep -q "registered: clientID=" "$LOGS/client-b.log"; then
    pass "client-b 注册成功"
else
    fail "client-b 未能完成注册 (见 $LOGS/client-b.log)"
fi

if wait_for 10 virtual_ips_ok; then
    pass "虚拟 IP 按序分配: client-a=$IP_A, client-b=$IP_B"
else
    fail "虚拟 IP 分配不符合预期: $(curl -s -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/clients")"
fi

if wait_for 10 grep -q "client list updated: 2 clients" "$LOGS/client-a.log"; then
    pass "客户端列表广播到达 client-a (2 clients)"
else
    fail "client-a 未收到 2 客户端列表广播"
fi

# ---------- T3: 心跳保活 ----------
echo ""
echo "--- T3 心跳保活 ---"

# 客户端心跳间隔 3s，等待首个心跳应答
if wait_for 15 grep -q "heartbeat acknowledged" "$LOGS/client-a.log"; then
    hb_sent=$(grep -c "heartbeat sent" "$LOGS/client-a.log" 2>/dev/null || true)
    pass "心跳往返正常 (client-a 已发送 ${hb_sent} 次心跳)"
else
    fail "15s 内未收到心跳应答 (见 $LOGS/client-a.log)"
fi

if ! grep -qi "heartbeat timeout" "$LOGS/server.log" 2>/dev/null; then
    pass "服务端无误判心跳超时"
else
    fail "服务端日志出现心跳超时: $(grep -i 'heartbeat timeout' "$LOGS/server.log" | head -1)"
fi

# ---------- T4: 数据面中继 ----------
echo ""
echo "--- T4 数据面中继 (test/dataplane) ---"

go run ./test/dataplane -server "$SERVER" -code "$CODE" -a relay-a -b relay-b \
    >"$LOGS/dataplane.log" 2>&1 &
DP_PID=$!
EXTRA_PIDS+=("$DP_PID")

if wait_for 60 proc_exited "$DP_PID"; then
    wait "$DP_PID" 2>/dev/null
    dp_code=$?
    if [ "$dp_code" -eq 0 ]; then
        pass "数据面中继通过 ($(grep -c '^PASS' "$LOGS/dataplane.log" 2>/dev/null || true) 项断言)"
    else
        fail "数据面测试失败 (exit=$dp_code): $(tail -2 "$LOGS/dataplane.log")"
    fi
else
    kill -9 "$DP_PID" 2>/dev/null
    fail "数据面测试超时未完成 (见 $LOGS/dataplane.log)"
fi

# ---------- T5: 错误验证码被拒绝 ----------
echo ""
echo "--- T5 错误验证码被拒绝 ---"

"$BIN/vlan-frpc" -c "$WORK/client-c.yaml" >"$LOGS/client-c.log" 2>&1 &
C_PID=$!
EXTRA_PIDS+=("$C_PID")

if wait_for 10 proc_exited "$C_PID"; then
    wait "$C_PID" 2>/dev/null
    c_code=$?
    if [ "$c_code" -ne 0 ] && grep -q "expected register ack" "$LOGS/client-c.log"; then
        pass "错误验证码客户端被拒绝并退出 (exit=$c_code)"
    else
        fail "client-c 行为异常: exit=$c_code, 日志尾部: $(tail -2 "$LOGS/client-c.log")"
    fi
else
    kill -9 "$C_PID" 2>/dev/null
    fail "client-c 使用错误验证码仍存活 10s"
fi

if grep -qi "invalid verify code" "$LOGS/server.log" 2>/dev/null; then
    pass "服务端记录无效验证码告警"
else
    fail "服务端未记录无效验证码告警"
fi

# ---------- T6: 名称固定 IP（保留表） ----------
echo ""
echo "--- T6 名称固定 IP（保留表） ---"

# 6.1 注册后自动固化保留
resv_auto_ok() {
    curl -sf -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/reservations" |
        grep -q '"client_name":"client-a"'
}
if wait_for 10 resv_auto_ok; then
    pass "注册后自动生成 client-a 的保留记录 (auto)"
else
    fail "未找到 client-a 的自动保留记录"
fi

# 6.2 手动设置保留: client-a 固定为 10.77.0.50
resv_code=$(curl -s -o "$WORK/resv_resp.json" -w "%{http_code}" -b "$WORK/cookies.txt" \
    -X POST "http://${DASHBOARD}/api/reservations" \
    -H 'Content-Type: application/json' \
    -d '{"client_name":"client-a","ip":"10.77.0.50"}')
if [ "$resv_code" = "200" ]; then
    pass "Dashboard API 设置手动保留 client-a=10.77.0.50"
else
    fail "设置手动保留失败 (http_code=$resv_code): $(cat "$WORK/resv_resp.json" 2>/dev/null)"
fi

# 6.3 非法 IP 应被拒绝
resv_code=$(curl -s -o /dev/null -w "%{http_code}" -b "$WORK/cookies.txt" \
    -X POST "http://${DASHBOARD}/api/reservations" \
    -H 'Content-Type: application/json' \
    -d '{"client_name":"bad","ip":"192.168.1.1"}')
if [ "$resv_code" = "400" ]; then
    pass "子网外 IP 被拒绝 (400)"
else
    fail "子网外 IP 未被拒绝 (http_code=$resv_code)"
fi

# 6.4 kick client-a 后应自动重连并获得保留 IP 10.77.0.50
kick_kicked=$(curl -s -b "$WORK/cookies.txt" -X POST "http://${DASHBOARD}/api/kick" \
    -H 'Content-Type: application/json' -d '{"client_name":"client-a"}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["kicked"])')
if [ "$kick_kicked" = "1" ]; then
    pass "kick API 断开 client-a (kicked=1)"
else
    fail "kick API 未命中 (kicked=$kick_kicked)"
fi

if wait_for 15 grep -q "reconnected successfully" "$LOGS/client-a.log" && \
   curl -s -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/clients" | grep -q '"virtual_ip": "10.77.0.50"'; then
    pass "client-a 重连后获得保留 IP 10.77.0.50"
else
    fail "client-a 重连后未获得保留 IP"
fi

# 6.5 重启 server 后保留仍然生效（重启 client-a 前 IP 已是 10.77.0.50，
#     这里仅校验保留文件已持久化）
if grep -q '"10.77.0.50"' "$WORK/reservations.json" 2>/dev/null; then
    pass "保留表已持久化到磁盘"
else
    fail "保留文件缺失或内容不对"
fi

# ---------- T7: UDP P2P 打洞（本机互打） ----------
echo ""
echo "--- T7 UDP P2P 打洞（client-a/client-b 本机直连） ---"

if wait_for 25 grep -q "P2P connection established.*via UDP" "$LOGS/client-a.log" && \
   grep -q "P2P connection established.*via UDP" "$LOGS/client-b.log"; then
    pass "client-a/client-b UDP 打洞成功并建立直连"
else
    fail "UDP 打洞未在窗口期内建立 (见 $LOGS/client-{a,b}.log)"
fi

# 打洞成功后中继仍可用（数据面 T4 已验证，此处确认 P2P 模式下客户端存活）
sleep 2
if curl -sf -b "$WORK/cookies.txt" "http://${DASHBOARD}/api/clients" | grep -q '"client_name": "client-a"'; then
    pass "P2P 建立后客户端在线状态正常"
else
    fail "P2P 建立后 client-a 不在线"
fi

# ---------- T8: 优雅退出与清理 ----------
echo ""
echo "--- T6 优雅退出与清理 ---"

all_clients_exited() {
    local p
    for p in "${CLIENT_PIDS[@]}"; do
        proc_alive "$p" && return 1
    done
    return 0
}

for pid in "${CLIENT_PIDS[@]}"; do
    kill -TERM "$pid" 2>/dev/null
done
if wait_for 10 all_clients_exited; then
    pass "全部客户端进程优雅退出"
else
    fail "客户端进程未在超时内退出"
fi

if [ "$(dashboard_clients_count)" = "0" ]; then
    pass "服务端在线客户端数归零 (连接清理正常)"
else
    fail "断开后服务端仍存在在线客户端 (count=$(dashboard_clients_count))"
fi

kill -TERM "$SERVER_PID" 2>/dev/null
if wait_for 10 proc_exited "$SERVER_PID"; then
    wait "$SERVER_PID" 2>/dev/null
    server_exit=$?
    if [ "$server_exit" -eq 0 ]; then
        pass "服务端优雅退出 (exit=0)"
    else
        fail "服务端退出码异常: $server_exit"
    fi
else
    kill -9 "$SERVER_PID" 2>/dev/null
    fail "服务端未在超时内退出"
fi

if grep -q "Server stopped" "$LOGS/server.log" 2>/dev/null; then
    pass "服务端记录完整关闭流程"
else
    fail "服务端日志缺少 'Server stopped'"
fi

# ---------- 汇总 ----------
echo ""
echo "=========================================="
if [ "$FAIL_COUNT" -eq 0 ]; then
    echo " ✅ 全部通过: ${PASS_COUNT} 项断言"
    echo "=========================================="
    exit 0
else
    echo " ❌ 通过 ${PASS_COUNT} 项，失败 ${FAIL_COUNT} 项:"
    for c in "${FAILED_CASES[@]}"; do
        echo "   - $c"
    done
    echo " 日志目录: $LOGS"
    echo "=========================================="
    exit 1
fi
