package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/vlan-frp/client"
	"github.com/vlan-frp/pkg/config"
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	// 命令行参数
	configFile := flag.String("c", "", "配置文件路径 (YAML)")
	serverAddr := flag.String("s", "", "服务器地址 (格式: host:port)")
	authCode := flag.String("v", "", "验证码")
	clientName := flag.String("n", "", "客户端名称")
	requestedIP := flag.String("ip", "", "请求的虚拟IP地址")
	tunName := flag.String("tun", "", "TUN设备名称")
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

	// 日志文件（留空输出到 stderr）
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			log.Fatalf("open log file %s: %v", cfg.LogFile, err)
		}
		defer f.Close()
		log.SetOutput(f)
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
