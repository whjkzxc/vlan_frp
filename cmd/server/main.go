package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/server"
)

func main() {
	configPath := flag.String("c", "", "path to server configuration file (YAML)")
	flag.Parse()

	// Load configuration
	var cfg *config.ServerConfig
	var err error

	if *configPath != "" {
		cfg, err = config.LoadServerConfig(*configPath)
		if err != nil {
			log.Fatalf("Failed to load config: %v", err)
		}
	} else {
		cfg = config.DefaultServerConfig()
		log.Println("[WARN] No config file specified, using default configuration")
	}

	// Create server
	srv, err := server.NewServer(cfg)
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}

	// Start server
	if err := srv.Start(); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigChan
	fmt.Printf("\n[INFO] Received signal: %v\n", sig)

	// Graceful shutdown
	if err := srv.Stop(); err != nil {
		log.Fatalf("Error during shutdown: %v", err)
	}

	log.Println("[INFO] Server exited cleanly")
}
