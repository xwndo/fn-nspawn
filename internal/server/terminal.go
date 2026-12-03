package server

import (
	"bufio"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"fn-nspawn/internal/nspawn"
	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

func normalizeHostPort(hostPort, scheme string) string {
	h := strings.TrimSpace(strings.ToLower(hostPort))
	if h == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return strings.Trim(h, "[]")
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return host
	}
	return net.JoinHostPort(host, port)
}

func isLoopbackOrLocalGatewayHost(hostPort string) bool {
	h := strings.TrimSpace(strings.ToLower(hostPort))
	if h == "" {
		return true
	}
	host, _, err := net.SplitHostPort(h)
	if err != nil {
		host = strings.Trim(h, "[]")
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func hostMatchesOrigin(candidateHost, reqScheme string, originURL *url.URL) bool {
	c := strings.TrimSpace(strings.ToLower(candidateHost))
	if c == "" || originURL == nil {
		return false
	}
	if normalizeHostPort(c, reqScheme) == normalizeHostPort(originURL.Host, originURL.Scheme) {
		return true
	}
	if _, _, err := net.SplitHostPort(c); err != nil {
		return strings.Trim(c, "[]") == strings.ToLower(originURL.Hostname())
	}
	return false
}

func isSameOriginWS(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	reqScheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		reqScheme = "https"
	} else if strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")) == "" {
		reqScheme = u.Scheme
	}

	var candidates []string
	if xfHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfHost != "" {
		first := strings.TrimSpace(strings.Split(xfHost, ",")[0])
		if first != "" {
			candidates = append(candidates, first)
		}
	}
	if xoHost := strings.TrimSpace(r.Header.Get("X-Original-Host")); xoHost != "" {
		candidates = append(candidates, xoHost)
	}
	if r.Host != "" {
		candidates = append(candidates, r.Host)
	}
	for _, cand := range candidates {
		if hostMatchesOrigin(cand, reqScheme, u) {
			return true
		}
	}

	// Production requests arriving over the fnOS Unix-socket gateway are already authenticated by
	// SO_PEERCRED + X-Trim-Isadmin + per-process ws_token; the gateway may rewrite Host to
	// localhost/internal address or proxy an external FN Connect / reverse-proxy domain.
	if transport, _ := r.Context().Value(ctxKeyConnTransport).(string); transport == "unix" {
		if peerOK, _ := r.Context().Value(ctxKeyUnixPeerOK).(bool); peerOK || isLoopbackOrLocalGatewayHost(r.Host) {
			return true
		}
	}
	return false
}

var (
	wsUpgrader = websocket.Upgrader{
		CheckOrigin: isSameOriginWS,
	}
	reSafeUser    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}[$]?$`)
	reSafeMachine = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
)

func isValidServiceParam(svc string) bool {
	if svc == "" || strings.HasPrefix(svc, "-") || strings.Contains(svc, "..") || strings.ContainsAny(svc, "/\\\r\n\x00") {
		return false
	}
	return strings.HasPrefix(svc, "nspawn-") && strings.HasSuffix(svc, ".service") ||
		strings.HasPrefix(svc, "systemd-nspawn@") && strings.HasSuffix(svc, ".service")
}

type termControlMsg struct {
	Type string `json:"type"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

func (s *Server) handleWSTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.verifyWSToken(r.URL.Query().Get("token")) {
		log.Printf("[WS] /api/ws/terminal 拒绝连接: token 无效或缺失 (host=%q origin=%q xfh=%q)",
			r.Host, r.Header.Get("Origin"), r.Header.Get("X-Forwarded-Host"))
		http.Error(w, "invalid or missing websocket token", http.StatusForbidden)
		return
	}
	machine := strings.TrimSpace(r.URL.Query().Get("machine"))
	if !reSafeMachine.MatchString(machine) || strings.Contains(machine, "..") {
		http.Error(w, "invalid machine", http.StatusBadRequest)
		return
	}
	user := strings.TrimSpace(r.URL.Query().Get("user"))
	if user == "" {
		user = "root"
	}
	if len(user) > 32 || !reSafeUser.MatchString(user) {
		http.Error(w, "invalid user", http.StatusBadRequest)
		return
	}

	info, err := s.mgr.GetContainer(machine)
	if err != nil || info.Runtime.ActiveState != "active" {
		http.Error(w, "container not running", http.StatusBadRequest)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WS] /api/ws/terminal 握手失败: %v (host=%q origin=%q xfh=%q xfp=%q)",
			err, r.Host, r.Header.Get("Origin"), r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
		return
	}
	defer conn.Close()
	conn.SetReadLimit(65536)

	var cmd *exec.Cmd
	if info.Config.InitMode == nspawn.InitModeOpenWrt {
		pid := info.Runtime.LeaderPID
		if pid <= 0 {
			pid = info.Runtime.MainPID
		}
		if pid <= 0 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte("\r\n[ERROR] 无法获取 OpenWrt 容器进程 PID，请确认容器已运行\r\n"))
			return
		}
		nsenterBin, nErr := exec.LookPath("nsenter")
		if nErr != nil {
			nsenterBin = "/usr/bin/nsenter"
		}
		shellBin := "/bin/sh"
		if info.Config.Rootfs != "" {
			if _, sErr := os.Stat(filepath.Join(info.Config.Rootfs, "bin/ash")); sErr == nil {
				shellBin = "/bin/ash"
			}
		}
		cmd = exec.Command(nsenterBin, "-t", strconv.Itoa(pid), "-a", "--", shellBin, "-l")
		cmd.Env = []string{
			"TERM=xterm-256color",
			"HOME=/root",
			"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		}
	} else {
		machinectlBin, mErr := exec.LookPath("machinectl")
		if mErr != nil {
			machinectlBin = "/usr/bin/machinectl"
		}
		cmd = exec.Command(machinectlBin, "shell", "--", user+"@"+info.Config.Machine)
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 30, Cols: 110})
	if err != nil {
		_ = conn.WriteMessage(websocket.TextMessage, []byte("\r\n[ERROR] 启动终端失败: "+err.Error()+"\r\n"))
		return
	}

	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			_ = ptmx.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		})
	}
	defer cleanup()

	var wsWriteMu sync.Mutex
	writeWS := func(msgType int, data []byte) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return conn.WriteMessage(msgType, data)
	}

	// PTY -> WebSocket
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				if wErr := writeWS(websocket.BinaryMessage, buf[:n]); wErr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		cleanup()
		_ = conn.Close()
	}()

	// WebSocket -> PTY
	for {
		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if msgType == websocket.TextMessage && len(payload) > 0 && payload[0] == '{' {
			var ctrl termControlMsg
			if json.Unmarshal(payload, &ctrl) == nil && ctrl.Type == "resize" &&
				ctrl.Cols > 0 && ctrl.Cols <= 500 && ctrl.Rows > 0 && ctrl.Rows <= 200 {
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: ctrl.Cols, Rows: ctrl.Rows})
				continue
			}
		}
		if _, err := ptmx.Write(payload); err != nil {
			break
		}
	}
}

func (s *Server) handleWSLogs(w http.ResponseWriter, r *http.Request) {
	if !s.verifyWSToken(r.URL.Query().Get("token")) {
		log.Printf("[WS] /api/ws/logs 拒绝连接: token 无效或缺失 (host=%q origin=%q xfh=%q)",
			r.Host, r.Header.Get("Origin"), r.Header.Get("X-Forwarded-Host"))
		http.Error(w, "invalid or missing websocket token", http.StatusForbidden)
		return
	}
	machine := strings.TrimSpace(r.URL.Query().Get("machine"))
	if !reSafeMachine.MatchString(machine) || strings.Contains(machine, "..") {
		http.Error(w, "invalid machine", http.StatusBadRequest)
		return
	}
	info, err := s.mgr.GetContainer(machine)
	if err != nil {
		http.Error(w, "container not found", http.StatusNotFound)
		return
	}
	if !isValidServiceParam(info.Config.ServiceName) {
		http.Error(w, "invalid service name", http.StatusBadRequest)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WS] /api/ws/logs 握手失败: %v (host=%q origin=%q xfh=%q xfp=%q)",
			err, r.Host, r.Header.Get("Origin"), r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
		return
	}
	defer conn.Close()
	conn.SetReadLimit(4096)

	cmd := exec.Command("journalctl", "-u", info.Config.ServiceName, "-n", "150", "-f", "--no-pager", "-o", "short-iso")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	// Detect client disconnect
	done := make(chan struct{})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				close(done)
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				return
			}
		}
	}()

	sc := bufio.NewScanner(stdout)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, 512*1024)
	for sc.Scan() {
		select {
		case <-done:
			return
		default:
		}
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, []byte(sc.Text())); err != nil {
			return
		}
	}
}
