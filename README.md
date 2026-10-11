# VLAN-FRP

基于 Go 实现的轻量级虚拟局域网（VPN）组网工具。多台设备上的 `vlan-frpc` 客户端连接到同一台 `vlan-frps` 服务端后，各自获得同一虚拟子网内的独立 IP，客户端之间的 IP 数据包经服务端中继转发（并支持 P2P 打洞直连），从而在公网上组成一个虚拟局域网。内置 Web Dashboard 用于查看在线客户端与 IP 池状态。

## 工作原理

```
┌─────────────┐  TCP 控制通道 + 数据中继   ┌─────────────┐
│  vlan-frpc  │◄─────────────────────────►│  vlan-frps  │◄── Web Dashboard (HTTP)
│  虚拟IP .0.1 │      UDP 数据/心跳通道      │  虚拟IP 池   │
└─────────────┘                           └─────────────┘
       ▲                                         ▲
       │            ┌─────────────┐              │
       └────────────┤  vlan-frpc  ├──────────────┘
                    │  虚拟IP .0.2 │   P2P 打洞直连(可选)
                    └─────────────┘
```

- **注册与认证**：客户端通过 TCP 连接服务端，携带 `client_name` 与 `verify_code` 注册；校验通过后由服务端按顺序从虚拟子网 IP 池中分配虚拟 IP。注意：每次（重）注册都会重新按序分配，不保证 IP 不变。
- **消息协议**（`pkg/proto`）：二进制帧 = 8 字节头（1 字节消息类型 + 1 字节保留 + 2 字节 clientID 长度 + 4 字节 payload 长度）+ clientID + payload；消息类型包括注册/注册应答、心跳、数据、客户端列表、断开、错误，以及 P2P 打洞相关消息（请求/打洞信息/连接确认/模式切换）。
- **数据转发**：客户端读取 TUN 网卡上的 IP 包，解析目的 IP 后封装为 `DataPayload` 发往服务端；服务端按目的虚拟 IP 路由给对应在线客户端；目的 IP 不在线则丢弃。若两端已建立 P2P 直连则绕过服务端直接发送，失败自动回退中继。
- **心跳保活**：客户端定期发送心跳；服务端周期检查，超过 `heartbeat_timeout` 未续期则踢出并回收 IP。客户端断线后按 `reconnect_interval` 自动重连重注册。
- **加密**：`verify_code` 使用 SHA-256 常量时间比较；P2P 连接令牌由服务端随机生成。当前数据面为明文传输，部署时请通过 TLS 隧道或可信网络保护（见"已知限制"）。

## 目录结构

```
vlan-frp/
├── cmd/
│   ├── server/        # 服务端入口 vlan-frps
│   └── client/        # 客户端入口 vlan-frpc
├── server/            # 服务端实现（监听、客户端管理、路由、Dashboard）
├── client/            # 客户端实现（连接器、TUN、P2P 管理）
├── pkg/
│   ├── config/        # 服务端/客户端 YAML 配置加载与校验
│   ├── proto/         # 私有协议编解码与消息定义
│   ├── crypto/        # AES-GCM、SHA-256、令牌生成
│   └── ippool/        # 虚拟 IP 池分配与回收
├── configs/           # 示例配置（与服务端/客户端默认行为一致）
├── scripts/           # 启动脚本（release 包布局）
├── test/
│   ├── e2e_test.sh    # 端到端测试（构建 + 进程级全链路验证）
│   └── dataplane/     # 数据面中继测试工具
└── build.sh           # 一键构建脚本
```

## 构建

依赖 Go 1.18+。

```bash
# 本机构建 (输出到 release/ 并打包)
./build.sh darwin arm64    # 或 linux amd64 / windows amd64 等

# 手动构建到指定目录
go build -o bin/vlan-frps ./cmd/server/
go build -o bin/vlan-frpc ./cmd/client/
```

交叉编译示例（在任意平台构建 linux/amd64 版本）：

```bash
GOOS=linux GOARCH=amd64 go build -o vlan-frps ./cmd/server/
GOOS=linux GOARCH=amd64 go build -o vlan-frpc ./cmd/client/
```

## 服务端配置与运行

服务端使用 YAML 配置（`-c` 指定路径，缺省使用内置默认值）：

```yaml
# configs/server.yaml
listen: ":7000"              # TCP 监听地址（控制通道 + 数据中继）
udp_listen: ":7001"          # UDP 监听地址（数据/心跳）
subnet: "10.0.0.0/24"        # 虚拟 IP 子网
verify_code: "change-me"     # 客户端接入验证码
heartbeat_interval: 10s      # 心跳检查周期
heartbeat_timeout: 30s       # 心跳超时（必须大于 heartbeat_interval）
dashboard_addr: ":7500"      # Dashboard 监听地址（留空则不启动）
dashboard_user: "admin"      # Dashboard 用户名
dashboard_pass: "admin"      # Dashboard 密码
log_file: ""                 # 日志文件路径，留空输出到 stdout
```

```bash
./vlan-frps -c configs/server.yaml
```

### Dashboard

浏览器打开 `http://<server>:7500`，输入用户名密码登录，可查看：运行时长、在线客户端数、IP 池使用情况（可视化地址格）、每个客户端的虚拟 IP / 真实地址 / 最近心跳。

JSON API（需登录会话或 `Authorization: Bearer <token>`）：

| 接口 | 方法 | 说明 |
|---|---|---|
| `/api/login` | POST | 登录，Body: `{"username":"...","password":"..."}` |
| `/api/status` | GET | 服务端运行状态 |
| `/api/clients` | GET | 在线客户端列表 |
| `/api/ippool` | GET | IP 池分配明细 |
| `/api/reservations` | GET/POST/DELETE | 名称→IP 保留表（GET 列表；POST `{"client_name","ip"}`；DELETE `?client_name=`） |
| `/api/kick` | POST | 按名称断开客户端（`{"client_name"}`），客户端自动重连并应用保留 IP |

## 客户端配置与运行

客户端使用 YAML 配置（`-c` 指定路径），仓库示例见 `configs/client.yaml`：

```yaml
server_addr: "1.2.3.4:7000"   # 服务端地址 host:port
verify_code: "change-me"      # 接入验证码，须与服务端一致
client_name: "office-pc"      # 客户端名称，集群内需唯一
tun_name: "vlan0"             # TUN 设备名（仅 Linux 生效）
tun_enabled: true             # 是否启用 TUN 虚拟网卡
reconnect_interval: 5s        # 断线重连间隔
heartbeat_interval: 10s       # 心跳间隔，须小于服务端 heartbeat_timeout
data_encrypt: true            # 数据面 AES-256-GCM 加密（默认开启，各端须一致）
# max_reconnect_times: 0      # 最大重连次数，0 表示不限制
```

> 时间字段为 duration 字符串（如 `5s`）。`heartbeat_interval` 必须小于服务端的 `heartbeat_timeout`，否则会被误判离线。

命令行参数：

```bash
./vlan-frpc -s 1.2.3.4:7000 -v change-me -n office-pc [-tun vlan0] [-c client.yaml] [-version]
```

| 参数 | 说明 |
|---|---|
| `-c` | YAML 配置文件路径 |
| `-s` | 服务端地址 `host:port` |
| `-v` | 验证码 |
| `-n` | 客户端名称 |
| `-ip` | 请求的虚拟 IP（当前服务端不处理该请求，仍自动分配） |
| `-tun` | TUN 设备名 |

## 测试

```bash
# 单元测试（配置加载、协议编解码回环等）
go test ./...

# 静态检查
go vet ./...
gofmt -l .

# 端到端测试: 自动构建服务端/客户端，拉起真实进程，
# 验证 Dashboard 认证、注册、虚拟 IP 分配、列表广播、心跳、
# 数据面中继、错误验证码拒绝、优雅退出等全链路行为
bash test/e2e_test.sh

# 仅运行数据面中继测试（需先启动服务端）
go run ./test/dataplane -server 127.0.0.1:7000 -code <verify_code>
```

`./build.sh` 产物为自包含的 release 目录（二进制 + `server.yaml`/`client.yaml` + 启动脚本）并打包为 `release/` 下的 tar.gz/zip，可直接解压运行：Linux/macOS 使用 `./start-server.sh` / `./start-client.sh`，Windows 使用 `start-server.bat` / `start-client.bat`；通过环境变量 `SERVER_CONFIG` / `CLIENT_CONFIG` 可指定其他配置文件路径。

## v1.3.1 变更

- **修复与企业 VPN（Sangfor aTrust 等）的路由冲突（macOS）**：
  - utun 接口显式指定 `/32` 掩码。此前 `ifconfig utunN inet <vip> <vip>` 未带 netmask，macOS 按地址类别给 `10.x` 地址默认配 `255.0.0.0`（/8），使本机对外宣称整个 `10.0.0.0/8` 挂在 utun 上，干扰企业 VPN 推送的 10.x 内网路由。
  - 不再整段下发虚拟子网 `/24` 路由，改为按服务端广播的在线客户端列表逐个增删对端 `/32` 主机路由（`SyncPeerRoutes`）。虚拟子网内非对端地址不再被本地黑洞，企业网若使用重叠网段（如虚拟子网 `10.0.0.0/24` 落在企业 `10/8` 内）也不会被遮蔽。
  - Linux/Windows 行为不变（仍为整段子网路由），`SyncPeerRoutes` 为 no-op 占位。
- 建议：虚拟子网尽量选企业网未用的地址段（服务端 `subnet` 配置），从根源避免重叠。

## v1.3.0 变更

- **真实 UDP 打洞（P2P 直连）**：客户端间 P2P 数据面由无效的 TCP 直拨改为标准 UDP 打洞——双方经服务端交换打洞信息与 UDP 端点映射，向对端公网映射和自报本地地址同时发打洞包，洞开即切换直连；同网段/同主机场景通过本地地址直连。
- **本地地址探测修复**：客户端注册时自报本机 IPv4 地址（原服务端误用自身连接地址作为对端本地地址）。
- **秒级模式切换**：中继模式下每 60s 周期探测 + 客户端列表更新即时探测（20s 限频）；打洞成功立即切直连；直连发送失败当包回退中继；直连 15s 无对端流量立即回退中继并进入下轮探测。
- **服务端 UDP 端点登记**：注册应答下发服务端 UDP 端口，客户端经 UDP 上报 P2P 端点，服务端定向刷新配对双方打洞信息。

## v1.2.0 变更

- **名称固定 IP（Reservations）**：注册时优先按 `client_name` 分配保留 IP；无保留的名称首次分配后自动固化（`auto`），重启后各节点 IP 稳定。保留表持久化为 JSON（服务端配置 `reservations_file`）。
- **Dashboard 可视化配置**：新增 "IP Reservations" 区域——查看/新增/修改/删除名称→IP 保留、在线状态与冲突提示（IP 被其他客户端占用时高亮）、一键「重连生效」（kick 客户端自动重连并应用新保留）；IP 池网格以第三种颜色标出离线保留。
- **新 API**：`GET/POST/DELETE /api/reservations`、`POST /api/kick`（详见上表）。

## v1.1.0 变更

- **TUN 三平台支持**：Linux（`/dev/net/tun`）、macOS（utun，需 root）、Windows（wintun 驱动 + wintun.dll，需管理员）。Windows 使用 wintun（WireGuard 同款驱动），`vlan-frpc.exe` 同目录需放置 `wintun.dll`；适配器名取 `tun_name`。
- **数据面加密**：`data_encrypt: true`（默认开启）时，中继与 P2P 数据以 AES-256-GCM 端到端加密，密钥由 `verify_code` 派生（SHA-256），服务端仅按目的 IP 路由、不解密。各端 verify_code 必须一致。
- **修复接收路径**：1.0.0 客户端未启动 TUN 写循环（`WriteLoop`），服务端下发数据无法写入虚拟网卡，1.1.0 已修复。
- **客户端 `log_file` 配置生效**（1.0.0 未实现，日志仅输出 stderr）。
- **心跳 Ack 回填 clientID**。

## 已知限制与注意事项

- **TUN 权限要求**：macOS 需以 `sudo` 运行（创建 utun），Windows 需管理员权限（创建 wintun 适配器），Linux 需 root/CAP_NET_ADMIN。无权限时客户端自动降级为 socket-only 模式（仅控制面，无数据面）。
- **数据面加密需各端一致**：`data_encrypt` 开关与 `verify_code` 需所有互通节点一致，否则密文无法解密（表现为丢包）。
- **macOS utun 由内核命名**（utunN），`tun_name` 不生效。
- **虚拟 IP 按注册顺序分配**：重启后各节点的虚拟 IP 可能变化（指定 IP 功能未实现），可用 Dashboard 查询当前分配。

### macOS 开机自启（LaunchDaemon）

macOS 客户端需要 root 创建 utun，可用 LaunchDaemon 常驻（开机自启 + 崩溃自动重启）：

```bash
sudo cp com.vlan-frp.client.plist /Library/LaunchDaemons/   # 见 scripts/com.vlan-frp.client.plist
sudo launchctl bootstrap system /Library/LaunchDaemons/com.vlan-frp.client.plist
# 停止: sudo launchctl bootout system/com.vlan-frp.client
```

> 模板中的 `/Users/yourname/...` 路径为占位符，复制前请先改为实际的部署路径（二进制、配置与日志位置）。
- **默认端口 7000 与 macOS AirPlay 冲突**：macOS 的 AirPlay 接收器（ControlCenter）会占用 TCP 7000 端口，本机部署时请修改 `listen`/`server_addr` 换用其他端口。
- **P2P 打洞**：受 NAT 类型限制，对称 NAT 等场景下无法直连，客户端会自动回退服务端中继。
- **UDP 通道**：`udp_listen` 当前仅处理心跳与数据消息的路由，注册仍走 TCP。
- **指定 IP 未实现**：客户端的 `-ip` / `request_ip` / `requested_ip` 字段不会被服务端处理（注册报文中未携带），一律按序自动分配。
