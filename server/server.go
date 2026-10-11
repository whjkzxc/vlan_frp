package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/ippool"
	"github.com/vlan-frp/pkg/proto"
)

// Server is the main server structure.
type Server struct {
	config        *config.ServerConfig
	clientManager *ClientManager
	ipPool        *ippool.IPPool
	reservations  *ReservationManager
	listener      *Listener
	dashboard     *Dashboard
	logger        *log.Logger
	startTime     time.Time
	stopChan      chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
}

// NewServer creates and initializes a new Server.
func NewServer(cfg *config.ServerConfig) (*Server, error) {
	// Initialize logger
	var logger *log.Logger
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("open log file: %w", err)
		}
		logger = log.New(f, "", log.LstdFlags)
	} else {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}

	// Initialize IP pool
	pool, err := ippool.NewIPPool(cfg.Subnet)
	if err != nil {
		return nil, fmt.Errorf("create IP pool: %w", err)
	}

	// Initialize name->IP reservations (sticky assignment)
	resv, err := NewReservationManager(cfg.Subnet, cfg.ReservationsFile)
	if err != nil {
		return nil, fmt.Errorf("create reservations: %w", err)
	}
	if err := resv.ensureDir(); err != nil {
		return nil, fmt.Errorf("prepare reservations dir: %w", err)
	}

	s := &Server{
		config:       cfg,
		ipPool:       pool,
		reservations: resv,
		logger:       logger,
		stopChan:     make(chan struct{}),
	}

	// Initialize client manager
	s.clientManager = NewClientManager(cfg, pool, resv)
	s.clientManager.logger = logger

	// Initialize listener
	s.listener = NewListener(s)
	s.listener.logger = logger

	// Initialize dashboard
	s.dashboard = NewDashboard(s)
	s.dashboard.logger = logger

	return s, nil
}

// Start starts the server (TCP, UDP, heartbeat checker, dashboard).
func (s *Server) Start() error {
	s.startTime = time.Now()
	s.logger.Printf("[INFO] Server starting...")

	// Start TCP listener
	if err := s.listener.StartTCP(); err != nil {
		return fmt.Errorf("start TCP listener: %w", err)
	}

	// Start UDP listener
	if err := s.listener.StartUDP(); err != nil {
		s.listener.Stop()
		return fmt.Errorf("start UDP listener: %w", err)
	}

	// Start heartbeat checker
	s.startHeartbeatChecker()

	// Start dashboard
	if err := s.dashboard.Start(); err != nil {
		s.logger.Printf("[WARN] Dashboard failed to start: %v", err)
	}

	s.logger.Printf("[INFO] Server started successfully (TCP: %s, UDP: %s, Dashboard: %s)",
		s.config.Listen, s.config.UDPListen, s.config.DashboardAddr)

	return nil
}

// Stop gracefully stops the server.
func (s *Server) Stop() error {
	var errs []error

	s.stopOnce.Do(func() {
		s.logger.Printf("[INFO] Server shutting down...")
		close(s.stopChan)

		if err := s.dashboard.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop dashboard: %w", err))
		}

		if err := s.listener.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop listener: %w", err))
		}

		s.wg.Wait()

		clients := s.clientManager.GetAllClients()
		for _, c := range clients {
			s.clientManager.RemoveClient(c.ClientID)
		}

		s.logger.Printf("[INFO] Server stopped")
	})

	if len(errs) > 0 {
		return fmt.Errorf("server stop errors: %v", errs)
	}
	return nil
}

// handleTCPConn handles a new TCP connection.
func (s *Server) handleTCPConn(conn net.Conn) {
	s.clientManager.HandleConnection(conn)
}

// handleUDPData handles incoming UDP data packets.
func (s *Server) handleUDPData(data []byte, addr *net.UDPAddr) {
	msg, err := proto.DecodeBytes(data)
	if err != nil {
		s.logger.Printf("[WARN] Failed to decode UDP packet from %s: %v", addr, err)
		return
	}

	switch msg.Type {
	case proto.MsgTypeHeartbeat:
		s.clientManager.mutex.RLock()
		for _, c := range s.clientManager.clients {
			if c.RealAddr == addr.String() {
				c.LastHeartbeat = time.Now()
				break
			}
		}
		s.clientManager.mutex.RUnlock()

	case proto.MsgTypeData:
		if dataPayload, ok := msg.Data.(proto.DataPayload); ok {
			s.routeData(&dataPayload)
		}

	case proto.MsgTypeP2PPunchReg:
		// 客户端P2P UDP端点上报：记录映射并刷新配对双方的打洞信息
		if reg, ok := msg.Data.(proto.P2PPunchRegPayload); ok {
			s.clientManager.HandleP2PPunchReg(reg.ClientID, addr.String(), reg.LocalPort)
		}
	}
}

// routeData routes data to the target client.
func (s *Server) routeData(data *proto.DataPayload) {
	targetClient, ok := s.clientManager.GetClientByIP(data.DstIP)
	if !ok {
		s.logger.Printf("[WARN] Route: no client with IP %s", data.DstIP)
		return
	}

	msg := proto.NewDataMessage(data.SrcIP, data.DstIP, data.Data, data.Protocol, data.SrcPort, data.DstPort)
	if err := targetClient.Send(msg); err != nil {
		s.logger.Printf("[ERROR] Route: failed to send to client %s: %v", targetClient.ClientID, err)
	}
}

// startHeartbeatChecker starts a goroutine that periodically checks client heartbeats.
func (s *Server) startHeartbeatChecker() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.config.HeartbeatInterval)
		defer ticker.Stop()

		for {
			select {
			case <-s.stopChan:
				return
			case <-ticker.C:
				s.clientManager.CheckHeartbeats()
			}
		}
	}()
}

// GetStatus returns the server status as a map for the dashboard API.
func (s *Server) GetStatus() map[string]interface{} {
	return map[string]interface{}{
		"uptime":       time.Since(s.startTime).String(),
		"client_count": s.clientManager.ClientCount(),
		"ip_total":     s.ipPool.Total(),
		"ip_available": s.ipPool.Available(),
		"ip_allocated": s.ipPool.Allocated(),
		"subnet":       s.ipPool.Subnet(),
		"tcp_addr":     s.config.Listen,
		"udp_addr":     s.config.UDPListen,
		"start_time":   s.startTime.Format(time.RFC3339),
	}
}

// GetClientListJSON returns the client list as JSON.
func (s *Server) GetClientListJSON() []byte {
	clients := s.clientManager.GetAllClients()
	type clientJSON struct {
		ClientID      string `json:"client_id"`
		ClientName    string `json:"client_name"`
		VirtualIP     string `json:"virtual_ip"`
		RealAddr      string `json:"real_addr"`
		ConnectedAt   string `json:"connected_at"`
		LastHeartbeat string `json:"last_heartbeat"`
	}

	list := make([]clientJSON, 0, len(clients))
	for _, c := range clients {
		list = append(list, clientJSON{
			ClientID:      c.ClientID,
			ClientName:    c.ClientName,
			VirtualIP:     c.VirtualIP,
			RealAddr:      c.RealAddr,
			ConnectedAt:   c.ConnectedAt.Format(time.RFC3339),
			LastHeartbeat: c.LastHeartbeat.Format(time.RFC3339),
		})
	}

	data, _ := json.MarshalIndent(list, "", "  ")
	return data
}

// GetIPPoolJSON returns the IP pool info as JSON.
func (s *Server) GetIPPoolJSON() []byte {
	allocated := s.ipPool.AllAllocated()
	type ipInfo struct {
		IP       string `json:"ip"`
		ClientID string `json:"client_id"`
		Status   string `json:"status"`
	}

	list := make([]ipInfo, 0)
	for ip, clientID := range allocated {
		list = append(list, ipInfo{
			IP:       ip,
			ClientID: clientID,
			Status:   "allocated",
		})
	}

	result := map[string]interface{}{
		"subnet":    s.ipPool.Subnet(),
		"total":     s.ipPool.Total(),
		"available": s.ipPool.Available(),
		"allocated": s.ipPool.Allocated(),
		"addresses": list,
	}

	data, _ := json.MarshalIndent(result, "", "  ")
	return data
}
