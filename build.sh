#!/bin/bash
# VLAN-FRP 一键构建脚本
# 用法: ./build.sh [linux|windows|darwin] [amd64|arm64]

set -e

OS=${1:-linux}
ARCH=${2:-amd64}
VERSION="1.3.1"
BUILD_DIR="./bin"
OUTPUT_DIR="./release/vlan-frp-${VERSION}-${OS}-${ARCH}"

echo "========================================="
echo "  VLAN-FRP Build Script v${VERSION}"
echo "  Target: ${OS}/${ARCH}"
echo "========================================="

# 创建输出目录
mkdir -p "${OUTPUT_DIR}"

# Windows 可执行文件需要 .exe 后缀
EXE_EXT=""
if [ "${OS}" = "windows" ]; then
    EXE_EXT=".exe"
fi

# 编译服务端
echo "[1/2] 编译服务端 vlan-frps..."
CGO_ENABLED=0 GOOS=${OS} GOARCH=${ARCH} go build \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o "${OUTPUT_DIR}/vlan-frps${EXE_EXT}" \
    ./cmd/server/

# 编译客户端
echo "[2/2] 编译客户端 vlan-frpc..."
CGO_ENABLED=0 GOOS=${OS} GOARCH=${ARCH} go build \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o "${OUTPUT_DIR}/vlan-frpc${EXE_EXT}" \
    ./cmd/client/

# 复制配置文件
echo "[3/3] 复制配置文件..."
cp ./configs/server.yaml "${OUTPUT_DIR}/server.yaml"
cp ./configs/client.yaml "${OUTPUT_DIR}/client.yaml"

if [ "${OS}" = "windows" ]; then
    # Windows 提供 bat 启动脚本 (内容保持 ASCII，避免代码页乱码)
    cat > "${OUTPUT_DIR}/start-server.bat" << 'EOF'
@echo off
rem VLAN-FRP server launcher
set "CONFIG_FILE=%~dp0server.yaml"
if not exist "%CONFIG_FILE%" (
    echo Config file not found: %CONFIG_FILE%
    exit /b 1
)
"%~dp0vlan-frps.exe" -c "%CONFIG_FILE%"
EOF
    cat > "${OUTPUT_DIR}/start-client.bat" << 'EOF'
@echo off
rem VLAN-FRP client launcher
set "CONFIG_FILE=%~dp0client.yaml"
if not exist "%CONFIG_FILE%" (
    echo Config file not found: %CONFIG_FILE%
    exit /b 1
)
"%~dp0vlan-frpc.exe" -c "%CONFIG_FILE%"
EOF
else
    # 复制脚本
    cp ./scripts/install.sh "${OUTPUT_DIR}/install.sh" 2>/dev/null || true
    cp ./scripts/start-server.sh "${OUTPUT_DIR}/start-server.sh" 2>/dev/null || true
    cp ./scripts/start-client.sh "${OUTPUT_DIR}/start-client.sh" 2>/dev/null || true
    chmod +x "${OUTPUT_DIR}"/start-*.sh 2>/dev/null || true
fi

# 打包
cd release
if [ "${OS}" = "windows" ]; then
    zip -r "vlan-frp-${VERSION}-${OS}-${ARCH}.zip" "vlan-frp-${VERSION}-${OS}-${ARCH}/"
    echo ""
    echo "✅ 构建完成: release/vlan-frp-${VERSION}-${OS}-${ARCH}.zip"
else
    tar czf "vlan-frp-${VERSION}-${OS}-${ARCH}.tar.gz" "vlan-frp-${VERSION}-${OS}-${ARCH}/"
    echo ""
    echo "✅ 构建完成: release/vlan-frp-${VERSION}-${OS}-${ARCH}.tar.gz"
fi
cd ..

echo ""
echo "========================================="
echo "  构建产物:"
ls -lh "${OUTPUT_DIR}/"
echo "========================================="
