package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/vlan-frp/client"
	"github.com/vlan-frp/client/webui"
	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/logfile"
)

// defaultUIAddr Web UI 默认监听地址（仅本机回环，避免暴露到网络）。
const defaultUIAddr = "127.0.0.1:7200"

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	// 兼容不带参数的 -ui（flag 包要求必须带值，此处预处理为默认地址）
	os.Args = normalizeUIFlag(os.Args)

	// 命令行参数
	configFile := flag.String("c", "", "配置文件路径 (YAML)")
	serverAddr := flag.String("s", "", "服务器地址 (格式: host:port)")
	authCode := flag.String("v", "", "验证码")
	clientName := flag.String("n", "", "客户端名称")
	requestedIP := flag.String("ip", "", "请求的虚拟IP地址")
	tunName := flag.String("tun", "", "TUN设备名称")
	uiAddr := flag.String("ui", "", "启用 Web UI 并监听该地址 (如 "+defaultUIAddr+"；也可在配置文件中设置 ui_addr)")
	showVersion := flag.Bool("version", false, "显示版本信息")
	flag.Parse()

	if *showVersion {
		fmt.Printf("vlan-frp client %s (built at %s)\n", version, buildTime)
		os.Exit(0)
	}

	// 加载配置
	var cfg *config.ClientConfig
	var err error

	if *configFile != "" {
		cfg, err = config.LoadClientConfig(*configFile)
		if err != nil {
			log.Fatalf("failed to load config file: %v", err)
		}
		log.Printf("loaded config from %s", *configFile)
	} else {
		cfg = config.DefaultClientConfig()
		log.Println("using default config")
	}

	// 命令行参数覆盖配置文件
	if *serverAddr != "" {
		cfg.ServerAddr = *serverAddr
	}
	if *authCode != "" {
		cfg.AuthCode = *authCode
		cfg.VerifyCode = *authCode
	}
	if *clientName != "" {
		cfg.ClientName = *clientName
	}
	if *requestedIP != "" {
		cfg.RequestedIP = *requestedIP
	}
	if *tunName != "" {
		cfg.TUNName = *tunName
	}

	// 验证配置
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}

	// Web UI 模式：配置/连接/断开均由浏览器界面控制，不自动连接
	effectiveUI := *uiAddr
	if effectiveUI == "" {
		effectiveUI = cfg.UIAddr
	}
	if effectiveUI != "" {
		runUIMode(cfg, *configFile, effectiveUI)
		return
	}

	// 日志文件（留空输出到 stderr），按大小轮转（log_rotate_mb，默认 50MB）
	if cfg.LogFile != "" {
		lw, err := logfile.Open(cfg.LogFile, cfg.LogRotateMB, cfg.LogRotateKeep)
		if err != nil {
			log.Fatalf("open log file %s: %v", cfg.LogFile, err)
		}
		defer lw.Close()
		log.SetOutput(lw)
	}

	// 打印配置信息
	log.Printf("server: %s", cfg.GetServerAddr())
	log.Printf("client: %s", cfg.ClientName)
	log.Printf("tun enabled: %v", cfg.TUNEnabled)

	// 创建客户端
	cli, err := client.NewClient(cfg)
	if err != nil {
		log.Fatalf("failed to create client: %v", err)
	}

	// 启动客户端
	if err := cli.Start(); err != nil {
		log.Fatalf("failed to start client: %v", err)
	}

	log.Printf("vlan-frp client started (version=%s)", version)

	// 处理信号量，优雅关闭
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// 等待信号
	sig := <-sigChan
	log.Printf("received signal: %v", sig)

	// 优雅关闭
	log.Println("shutting down...")
	if err := cli.Stop(); err != nil {
		log.Printf("error during shutdown: %v", err)
	}

	log.Println("client exited")
}

// runUIMode 启动 Web UI 并等待退出信号。
// 连接的建立/断开由 UI 触发，配置修改持久化到 configFile（如指定）。
func runUIMode(cfg *config.ClientConfig, configFile, addr string) {
	ui := webui.New(cfg, configFile, version)

	// 全局日志同时输出到原目标（stderr 或日志文件）与 UI 日志面板
	var baseWriter io.Writer = os.Stderr
	if cfg.LogFile != "" {
		lw, err := logfile.Open(cfg.LogFile, cfg.LogRotateMB, cfg.LogRotateKeep)
		if err != nil {
			log.Fatalf("open log file %s: %v", cfg.LogFile, err)
		}
		defer lw.Close()
		baseWriter = lw
	}
	log.SetOutput(io.MultiWriter(baseWriter, ui))

	if err := ui.Start(addr); err != nil {
		log.Fatalf("failed to start web ui: %v", err)
	}

	fmt.Printf("vlan-frp client %s Web UI: http://%s\n", version, ui.DisplayAddr())
	log.Printf("web ui mode: configure and control the client at http://%s", ui.DisplayAddr())

	// 启动即按当前配置自动发起一次连接（支持开机自启/LaunchDaemon 场景）；
	// 失败原因会显示在 UI 中，可改配置后手动重连
	if err := ui.Connect(); err != nil {
		log.Printf("[webui] auto connect on startup: %v", err)
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	sig := <-sigChan
	log.Printf("received signal: %v", sig)

	log.Println("shutting down...")
	if err := ui.Stop(); err != nil {
		log.Printf("error during shutdown: %v", err)
	}
	log.Println("client exited")
}

// normalizeUIFlag 将不带值的 "-ui" 参数补全为默认地址，
// 使 `-ui` 等价于 `-ui 127.0.0.1:7200`。
func normalizeUIFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if a == "-ui" && (i+1 >= len(args) || strings.HasPrefix(args[i+1], "-")) {
			out = append(out, "-ui="+defaultUIAddr)
			continue
		}
		out = append(out, a)
	}
	return out
}
