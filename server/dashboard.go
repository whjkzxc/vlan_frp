package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/vlan-frp/pkg/config"
)

// Dashboard serves a web-based management panel for the server.
type Dashboard struct {
	server     *Server
	httpServer *http.Server
	config     *config.ServerConfig
	logger     *log.Logger
	sessions   map[string]time.Time
	sessionMu  sync.RWMutex
}

// NewDashboard creates a new Dashboard.
func NewDashboard(s *Server) *Dashboard {
	return &Dashboard{
		server:   s,
		config:   s.config,
		logger:   log.Default(),
		sessions: make(map[string]time.Time),
	}
}

// Start starts the dashboard HTTP server.
func (d *Dashboard) Start() error {
	if d.config.DashboardAddr == "" {
		return fmt.Errorf("dashboard address not configured")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", d.handleIndex)
	mux.HandleFunc("/api/login", d.handleLogin)
	mux.HandleFunc("/api/status", d.authMiddleware(d.handleStatus))
	mux.HandleFunc("/api/clients", d.authMiddleware(d.handleClients))
	mux.HandleFunc("/api/ippool", d.authMiddleware(d.handleIPPool))
	mux.HandleFunc("/api/reservations", d.authMiddleware(d.handleReservations))
	mux.HandleFunc("/api/kick", d.authMiddleware(d.handleKick))

	d.httpServer = &http.Server{
		Addr:    d.config.DashboardAddr,
		Handler: mux,
	}

	go func() {
		if err := d.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			d.logger.Printf("[ERROR] Dashboard server error: %v", err)
		}
	}()

	d.logger.Printf("[INFO] Dashboard started on %s", d.config.DashboardAddr)
	return nil
}

// Stop stops the dashboard HTTP server.
func (d *Dashboard) Stop() error {
	if d.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return d.httpServer.Shutdown(ctx)
	}
	return nil
}

// handleIndex serves the main dashboard page.
func (d *Dashboard) handleIndex(w http.ResponseWriter, r *http.Request) {
	// Check if already authenticated via cookie
	if d.isAuthenticated(r) {
		d.serveDashboardPage(w, r)
		return
	}

	if r.Method == "POST" && r.URL.Path == "/" {
		d.handleLogin(w, r)
		return
	}

	// Serve login page
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, loginPageHTML)
}

// serveDashboardPage serves the authenticated dashboard page.
func (d *Dashboard) serveDashboardPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, dashboardPageHTML)
}

// handleLogin handles login authentication.
func (d *Dashboard) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}

	if r.Header.Get("Content-Type") == "application/json" {
		if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
			http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
			return
		}
	} else {
		r.ParseForm()
		creds.Username = r.FormValue("username")
		creds.Password = r.FormValue("password")
	}

	if creds.Username == d.config.DashboardUser && creds.Password == d.config.DashboardPass {
		token := fmt.Sprintf("%d", time.Now().UnixNano())
		d.sessionMu.Lock()
		d.sessions[token] = time.Now()
		d.sessionMu.Unlock()

		http.SetCookie(w, &http.Cookie{
			Name:     "session_token",
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			MaxAge:   86400,
		})

		if r.Header.Get("Content-Type") == "application/json" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		} else {
			http.Redirect(w, r, "/", http.StatusFound)
		}
		return
	}

	http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
}

// handleStatus returns server status.
func (d *Dashboard) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(d.server.GetStatus())
}

// handleClients returns the list of connected clients.
func (d *Dashboard) handleClients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(d.server.GetClientListJSON())
}

// handleIPPool returns IP pool information.
func (d *Dashboard) handleIPPool(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(d.server.GetIPPoolJSON())
}

// handleReservations manages name->IP reservations.
// GET returns the list; POST sets/updates one; DELETE removes by client_name.
func (d *Dashboard) handleReservations(w http.ResponseWriter, r *http.Request) {
	if d.server.reservations == nil {
		http.Error(w, `{"error":"reservations disabled"}`, http.StatusNotImplemented)
		return
	}

	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(d.server.reservations.List())

	case http.MethodPost:
		var req struct {
			ClientName string `json:"client_name"`
			IP         string `json:"ip"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
			return
		}
		if err := d.server.reservations.Set(req.ClientName, req.IP, "manual"); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		d.logger.Printf("[INFO] Reservation set via dashboard: %s -> %s", req.ClientName, req.IP)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	case http.MethodDelete:
		name := r.URL.Query().Get("client_name")
		if name == "" {
			http.Error(w, `{"error":"client_name is required"}`, http.StatusBadRequest)
			return
		}
		if err := d.server.reservations.Delete(name); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		d.logger.Printf("[INFO] Reservation deleted via dashboard: %s", name)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// handleKick disconnects a client by name so it re-registers (and picks up
// its reserved IP). The client reconnects automatically.
func (d *Dashboard) handleKick(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ClientName string `json:"client_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ClientName == "" {
		http.Error(w, `{"error":"client_name is required"}`, http.StatusBadRequest)
		return
	}
	kicked := d.server.clientManager.KickByName(req.ClientName)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "kicked": len(kicked)})
}

// authMiddleware checks for valid session token.
func (d *Dashboard) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !d.isAuthenticated(r) {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// isAuthenticated checks if the request has a valid session.
func (d *Dashboard) isAuthenticated(r *http.Request) bool {
	cookie, err := r.Cookie("session_token")
	if err != nil {
		// Also check Authorization header
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token := strings.TrimPrefix(auth, "Bearer ")
			d.sessionMu.RLock()
			_, ok := d.sessions[token]
			d.sessionMu.RUnlock()
			return ok
		}
		return false
	}

	d.sessionMu.RLock()
	_, ok := d.sessions[cookie.Value]
	d.sessionMu.RUnlock()
	return ok
}

// loginPageHTML is the login page template.
const loginPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>VLAN-FRP - Login</title>
<style>
* { margin: 0; padding: 0; box-sizing: border-box; }
body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #1a1a2e; color: #eee; display: flex; justify-content: center; align-items: center; min-height: 100vh; }
.login-box { background: #16213e; border-radius: 12px; padding: 40px; width: 360px; box-shadow: 0 8px 32px rgba(0,0,0,0.3); }
.login-box h1 { text-align: center; margin-bottom: 8px; font-size: 24px; color: #0f3460; background: linear-gradient(135deg, #e94560, #0f3460); -webkit-background-clip: text; -webkit-text-fill-color: transparent; }
.login-box p { text-align: center; color: #888; margin-bottom: 24px; font-size: 14px; }
.form-group { margin-bottom: 16px; }
.form-group label { display: block; margin-bottom: 6px; font-size: 14px; color: #aaa; }
.form-group input { width: 100%; padding: 10px 12px; border: 1px solid #333; border-radius: 6px; background: #0f3460; color: #eee; font-size: 14px; outline: none; transition: border-color 0.2s; }
.form-group input:focus { border-color: #e94560; }
.btn { width: 100%; padding: 12px; border: none; border-radius: 6px; background: linear-gradient(135deg, #e94560, #c23152); color: white; font-size: 16px; cursor: pointer; transition: opacity 0.2s; }
.btn:hover { opacity: 0.9; }
.error { color: #e94560; font-size: 13px; text-align: center; margin-top: 12px; display: none; }
</style>
</head>
<body>
<div class="login-box">
  <h1>VLAN-FRP</h1>
  <p>Server Dashboard</p>
  <form id="loginForm">
    <div class="form-group">
      <label>Username</label>
      <input type="text" id="username" name="username" required autocomplete="username">
    </div>
    <div class="form-group">
      <label>Password</label>
      <input type="password" id="password" name="password" required autocomplete="current-password">
    </div>
    <button type="submit" class="btn">Login</button>
    <div class="error" id="error"></div>
  </form>
</div>
<script>
document.getElementById('loginForm').addEventListener('submit', function(e) {
  e.preventDefault();
  var errEl = document.getElementById('error');
  errEl.style.display = 'none';
  fetch('/api/login', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({
      username: document.getElementById('username').value,
      password: document.getElementById('password').value
    })
  }).then(function(r) {
    if (r.ok) { window.location.reload(); }
    else { return r.json(); }
  }).then(function(d) {
    if (d && d.error) { errEl.textContent = d.error; errEl.style.display = 'block'; }
  });
});
</script>
</body>
</html>`

// dashboardPageHTML is the main dashboard page with inline CSS and JavaScript.
const dashboardPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>VLAN-FRP Dashboard</title>
<style>
* { margin: 0; padding: 0; box-sizing: border-box; }
body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #1a1a2e; color: #eee; }
.header { background: #16213e; padding: 16px 24px; display: flex; justify-content: space-between; align-items: center; border-bottom: 1px solid #0f3460; }
.header h1 { font-size: 20px; background: linear-gradient(135deg, #e94560, #0f3460); -webkit-background-clip: text; -webkit-text-fill-color: transparent; }
.header .logout { color: #e94560; cursor: pointer; font-size: 14px; text-decoration: none; border: 1px solid #e94560; padding: 4px 12px; border-radius: 4px; }
.header .logout:hover { background: #e94560; color: white; }
.container { max-width: 1200px; margin: 0 auto; padding: 24px; }
.stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 16px; margin-bottom: 24px; }
.stat-card { background: #16213e; border-radius: 8px; padding: 20px; border-left: 4px solid #e94560; }
.stat-card .label { font-size: 12px; color: #888; text-transform: uppercase; letter-spacing: 1px; }
.stat-card .value { font-size: 28px; font-weight: bold; margin-top: 4px; color: #e94560; }
.stat-card .sub { font-size: 12px; color: #666; margin-top: 4px; }
.section { background: #16213e; border-radius: 8px; padding: 20px; margin-bottom: 24px; }
.section h2 { font-size: 16px; margin-bottom: 16px; color: #0f3460; border-bottom: 1px solid #333; padding-bottom: 8px; }
table { width: 100%; border-collapse: collapse; }
th, td { text-align: left; padding: 10px 12px; border-bottom: 1px solid #222; font-size: 13px; }
th { color: #888; font-weight: 600; text-transform: uppercase; font-size: 11px; letter-spacing: 0.5px; }
tr:hover { background: rgba(233, 69, 96, 0.05); }
.ip-grid { display: flex; flex-wrap: wrap; gap: 4px; }
.ip-cell { width: 48px; height: 24px; border-radius: 3px; font-size: 9px; display: flex; align-items: center; justify-content: center; }
.ip-free { background: #1a3a2a; color: #4caf50; }
.ip-used { background: #3a1a1a; color: #e94560; }
.legend { display: flex; gap: 16px; margin-bottom: 12px; font-size: 12px; }
.legend span { display: flex; align-items: center; gap: 6px; }
.legend .dot { width: 12px; height: 12px; border-radius: 2px; }
.dot-free { background: #4caf50; }
.dot-used { background: #e94560; }
.refresh-info { font-size: 12px; color: #666; }
.ip-resv { background: #2a2333; color: #b388ff; border: 1px solid #b388ff; }
.dot-resv { background: #b388ff; }
.resv-form { display: flex; gap: 8px; margin-bottom: 16px; flex-wrap: wrap; }
.resv-form input { padding: 8px 12px; border: 1px solid #333; border-radius: 6px; background: #0f3460; color: #eee; font-size: 13px; outline: none; }
.resv-form input:focus { border-color: #e94560; }
.resv-form input.name { flex: 1; min-width: 160px; }
.resv-form input.ip { width: 140px; }
.btn-sm { padding: 6px 12px; border: none; border-radius: 4px; font-size: 12px; cursor: pointer; color: white; }
.btn-primary { background: #e94560; }
.btn-primary:hover { opacity: 0.85; }
.btn-ghost { background: transparent; border: 1px solid #e94560; color: #e94560; }
.btn-ghost:hover { background: #e94560; }
.badge { display: inline-block; padding: 2px 8px; border-radius: 10px; font-size: 11px; }
.badge-ok { background: #1a3a2a; color: #4caf50; }
.badge-warn { background: #3a2a1a; color: #ffb74d; }
.badge-err { background: #3a1a1a; color: #e94560; }
.badge-gray { background: #222; color: #888; }
.hint { font-size: 12px; color: #666; margin-top: 8px; }
.msg { font-size: 12px; margin-left: 12px; }
.msg-ok { color: #4caf50; }
.msg-err { color: #e94560; }
</style>
</head>
<body>
<div class="header">
  <h1>VLAN-FRP Dashboard</h1>
  <a class="logout" href="#" onclick="fetch('/api/login',{method:'DELETE'});document.cookie='session_token=;expires=0';location.reload();">Logout</a>
</div>
<div class="container">
  <div class="stats" id="stats"></div>
  <div class="section">
    <h2>Connected Clients <span class="refresh-info" id="refreshInfo"></span></h2>
    <table>
      <thead><tr><th>Name</th><th>Virtual IP</th><th>Real Address</th><th>Connected At</th><th>Last Heartbeat</th></tr></thead>
      <tbody id="clientTable"></tbody>
    </table>
  </div>
  <div class="section">
    <h2>IP Reservations &mdash; 固定 IP（按名称）</h2>
    <div class="resv-form">
      <input class="name" id="resvName" placeholder="客户端名称，如 win-dengb">
      <input class="ip" id="resvIP" placeholder="IP，如 10.0.0.4">
      <button class="btn-sm btn-primary" onclick="saveResv()">保存 / 更新</button>
      <span class="msg" id="resvMsg"></span>
    </div>
    <table>
      <thead><tr><th>Name</th><th>Reserved IP</th><th>Source</th><th>Status</th><th style="width:200px;">Actions</th></tr></thead>
      <tbody id="resvTable"></tbody>
    </table>
    <div class="hint">注册时优先分配保留 IP；无保留的名称首次分配后自动固化（auto）。修改保留后点击「重连生效」让客户端立即重新注册（自动重连，无需人工干预）。</div>
  </div>
  <div class="section">
    <h2>IP Address Pool</h2>
    <div class="legend"><span><div class="dot dot-free"></div> Available</span><span><div class="dot dot-used"></div> Allocated</span><span><div class="dot dot-resv"></div> Reserved (offline)</span></div>
    <div class="ip-grid" id="ipGrid"></div>
  </div>
</div>
<script>
function load() {
  Promise.all([
    fetch('/api/status').then(r=>r.json()),
    fetch('/api/clients').then(r=>r.json()),
    fetch('/api/ippool').then(r=>r.json()),
    fetch('/api/reservations').then(r=>r.json())
  ]).then(function(data) {
    var status = data[0], clients = data[1], pool = data[2], resvs = data[3];
    // Stats
    document.getElementById('stats').innerHTML =
      '<div class="stat-card"><div class="label">Uptime</div><div class="value">' + status.uptime + '</div></div>' +
      '<div class="stat-card"><div class="label">Clients</div><div class="value">' + status.client_count + '</div><div class="sub">connected</div></div>' +
      '<div class="stat-card"><div class="label">IP Pool</div><div class="value">' + status.ip_allocated + ' / ' + status.ip_total + '</div><div class="sub">' + status.ip_available + ' available</div></div>' +
      '<div class="stat-card"><div class="label">Subnet</div><div class="value">' + status.subnet + '</div></div>';

    // Clients table
    var tbody = document.getElementById('clientTable');
    if (clients.length === 0) {
      tbody.innerHTML = '<tr><td colspan="5" style="text-align:center;color:#666;">No clients connected</td></tr>';
    } else {
      tbody.innerHTML = clients.map(function(c) {
        return '<tr><td>' + esc(c.client_name) + '</td><td><code>' + esc(c.virtual_ip) + '</code></td><td>' + esc(c.real_addr) + '</td><td>' + esc(c.connected_at) + '</td><td>' + esc(c.last_heartbeat) + '</td></tr>';
      }).join('');
    }

    // Reservations table (join with online clients)
    var resvIPs = {};
    var rbody = document.getElementById('resvTable');
    if (!resvs || resvs.length === 0) {
      rbody.innerHTML = '<tr><td colspan="5" style="text-align:center;color:#666;">暂无保留记录（客户端注册后将自动固化）</td></tr>';
    } else {
      rbody.innerHTML = resvs.map(function(r) {
        resvIPs[r.ip] = r.client_name;
        var online = clients.filter(function(c) { return c.client_name === r.client_name; });
        var holder = clients.filter(function(c) { return c.virtual_ip === r.ip && c.client_name !== r.client_name; });
        var statusHtml, actionHtml = '';
        if (holder.length > 0) {
          statusHtml = '<span class="badge badge-err">IP 被 ' + esc(holder[0].client_name) + ' 占用</span>';
          actionHtml = '<button class="btn-sm btn-ghost" onclick="kick(\'' + esc(r.client_name) + '\')">重连生效</button>';
        } else if (online.length === 0) {
          statusHtml = '<span class="badge badge-gray">离线（下次注册生效）</span>';
        } else if (online.some(function(c) { return c.virtual_ip === r.ip; })) {
          statusHtml = '<span class="badge badge-ok">在线 · IP 一致</span>';
        } else {
          statusHtml = '<span class="badge badge-warn">在线 · 当前 ' + esc(online[0].virtual_ip) + '，待重连生效</span>';
          actionHtml = '<button class="btn-sm btn-ghost" onclick="kick(\'' + esc(r.client_name) + '\')">重连生效</button>';
        }
        actionHtml += ' <button class="btn-sm btn-primary" onclick="delResv(\'' + esc(r.client_name) + '\')">删除</button>';
        return '<tr><td>' + esc(r.client_name) + '</td><td><code>' + esc(r.ip) + '</code></td><td><span class="badge badge-gray">' + esc(r.source) + '</span></td><td>' + statusHtml + '</td><td>' + actionHtml + '</td></tr>';
      }).join('');
    }

    // IP grid
    var grid = document.getElementById('ipGrid');
    var usedIPs = {};
    pool.addresses.forEach(function(a) { usedIPs[a.ip] = true; });
    var parts = pool.subnet.split('/');
    var base = parts[0].split('.').slice(0,3).join('.');
    var html = '';
    for (var i = 1; i <= 254; i++) {
      var ip = base + '.' + i;
      var cls = usedIPs[ip] ? 'ip-used' : 'ip-free';
      if (cls === 'ip-free' && resvIPs[ip]) { cls = 'ip-resv'; }
      html += '<div class="ip-cell ' + cls + '" title="' + ip + (resvIPs[ip] ? ' → ' + resvIPs[ip] : '') + '">' + i + '</div>';
    }
    grid.innerHTML = html;

    document.getElementById('refreshInfo').textContent = 'Auto-refresh: 5s';
  }).catch(function(err) {
    console.error('Load error:', err);
  });
}

function esc(s) { var d = document.createElement('div'); d.textContent = s; return d.innerHTML; }

function resvMsg(text, ok) {
  var el = document.getElementById('resvMsg');
  el.textContent = text;
  el.className = 'msg ' + (ok ? 'msg-ok' : 'msg-err');
  setTimeout(function() { el.textContent = ''; }, 4000);
}

function saveResv() {
  var name = document.getElementById('resvName').value.trim();
  var ip = document.getElementById('resvIP').value.trim();
  if (!name || !ip) { resvMsg('请填写名称和 IP', false); return; }
  fetch('/api/reservations', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({client_name: name, ip: ip})
  }).then(function(r) { return r.json().then(function(d) { return {ok: r.ok, d: d}; }); })
    .then(function(res) {
      if (res.ok) { resvMsg('已保存：' + name + ' → ' + ip, true); load(); }
      else { resvMsg(res.d.error || '保存失败', false); }
    });
}

function delResv(name) {
  if (!confirm('删除 ' + name + ' 的 IP 保留？')) return;
  fetch('/api/reservations?client_name=' + encodeURIComponent(name), {method: 'DELETE'})
    .then(function(r) { return r.json(); })
    .then(function(d) {
      if (d.status === 'ok') { resvMsg('已删除 ' + name, true); load(); }
      else { resvMsg(d.error || '删除失败', false); }
    });
}

function kick(name) {
  fetch('/api/kick', {
    method: 'POST',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({client_name: name})
  }).then(function(r) { return r.json(); })
    .then(function(d) {
      if (d.status === 'ok') { resvMsg('已断开 ' + name + '，将自动重连并应用保留 IP', true); setTimeout(load, 2000); }
    });
}

load();
setInterval(load, 5000);
</script>
</body>
</html>`
