package server

import (
	"fmt"
	"log"
	"net"
	"sync"
)

// Listener manages TCP and UDP listeners for the server.
type Listener struct {
	server      *Server
	tcpListener net.Listener
	udpConn     *net.UDPConn
	tcpWg       sync.WaitGroup
	udpWg       sync.WaitGroup
	tcpStop     chan struct{}
	udpStop     chan struct{}
	logger      *log.Logger
}

// NewListener creates a new Listener.
func NewListener(s *Server) *Listener {
	return &Listener{
		server:  s,
		tcpStop: make(chan struct{}),
		udpStop: make(chan struct{}),
		logger:  log.Default(),
	}
}

// StartTCP starts the TCP listener and accepts connections.
func (l *Listener) StartTCP() error {
	addr := l.server.config.Listen
	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return fmt.Errorf("resolve TCP address %s: %w", addr, err)
	}

	ln, err := net.ListenTCP("tcp", tcpAddr)
	if err != nil {
		return fmt.Errorf("listen TCP on %s: %w", addr, err)
	}
	l.tcpListener = ln

	l.logger.Printf("[INFO] TCP listener started on %s", addr)

	l.tcpWg.Add(1)
	go func() {
		defer l.tcpWg.Done()
		l.acceptTCP()
	}()

	return nil
}

// acceptTCP accepts incoming TCP connections.
func (l *Listener) acceptTCP() {
	for {
		select {
		case <-l.tcpStop:
			l.logger.Printf("[INFO] TCP listener stopping")
			return
		default:
		}

		conn, err := l.tcpListener.Accept()
		if err != nil {
			select {
			case <-l.tcpStop:
				return
			default:
				l.logger.Printf("[ERROR] TCP accept error: %v", err)
				continue
			}
		}

		l.logger.Printf("[INFO] Accepted TCP connection from %s", conn.RemoteAddr())
		go l.server.handleTCPConn(conn)
	}
}

// StartUDP starts the UDP listener and reads incoming packets.
func (l *Listener) StartUDP() error {
	addr := l.server.config.UDPListen
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return fmt.Errorf("resolve UDP address %s: %w", addr, err)
	}

	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return fmt.Errorf("listen UDP on %s: %w", addr, err)
	}
	l.udpConn = conn

	l.logger.Printf("[INFO] UDP listener started on %s", addr)

	l.udpWg.Add(1)
	go func() {
		defer l.udpWg.Done()
		l.readUDP()
	}()

	return nil
}

// readUDP reads incoming UDP packets.
func (l *Listener) readUDP() {
	buf := make([]byte, 65535)
	for {
		select {
		case <-l.udpStop:
			l.logger.Printf("[INFO] UDP listener stopping")
			return
		default:
		}

		n, addr, err := l.udpConn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-l.udpStop:
				return
			default:
				l.logger.Printf("[ERROR] UDP read error: %v", err)
				continue
			}
		}

		// Copy data to avoid race condition
		data := make([]byte, n)
		copy(data, buf[:n])

		l.server.handleUDPData(data, addr)
	}
}

// Stop stops all listeners.
func (l *Listener) Stop() error {
	var errs []error

	// Stop TCP
	close(l.tcpStop)
	if l.tcpListener != nil {
		if err := l.tcpListener.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close TCP listener: %w", err))
		}
	}
	l.tcpWg.Wait()

	// Stop UDP
	close(l.udpStop)
	if l.udpConn != nil {
		if err := l.udpConn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close UDP conn: %w", err))
		}
	}
	l.udpWg.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("listener stop errors: %v", errs)
	}
	return nil
}
