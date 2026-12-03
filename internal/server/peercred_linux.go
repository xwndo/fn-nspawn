//go:build linux

package server

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var (
	pkgUserOnce sync.Once
	pkgUserUID  uint32
	hasPkgUser  bool
)

func lookupPkgUserUID() (uint32, bool) {
	pkgUserOnce.Do(func() {
		u, err := user.Lookup("fn_nspawn")
		if err != nil || u == nil {
			return
		}
		if parsed, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			pkgUserUID = uint32(parsed)
			hasPkgUser = true
		}
	})
	return pkgUserUID, hasPkgUser
}

func readPeerProcComm(pid int32) string {
	if pid <= 0 {
		return ""
	}
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
		if comm := strings.TrimSpace(string(raw)); comm != "" {
			return comm
		}
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		exe = strings.TrimSuffix(strings.TrimSpace(exe), " (deleted)")
		if base := filepath.Base(exe); base != "" && base != "." && base != "/" {
			return base
		}
	}
	return ""
}

func inspectUnixPeerAllowed(uc *net.UnixConn) bool {
	if os.Getenv("FN_NSPAWN_SOCKET_ALLOW_ALL") == "1" {
		return true
	}
	rawConn, err := uc.SyscallConn()
	if err != nil {
		log.Printf("[WARN] 获取 Unix Socket SyscallConn 失败: %v", err)
		return false
	}
	var cred *syscall.Ucred
	var credErr error
	if cErr := rawConn.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); cErr != nil || credErr != nil || cred == nil {
		log.Printf("[WARN] 获取 Unix Socket SO_PEERCRED 失败: controlErr=%v credErr=%v", cErr, credErr)
		return false
	}

	pkgUID, hasPkg := lookupPkgUserUID()
	comm := readPeerProcComm(cred.Pid)
	allowed := isPeerAllowedByPolicy(
		cred.Uid,
		uint32(os.Geteuid()),
		pkgUID,
		hasPkg,
		comm,
		os.Getenv("FN_NSPAWN_ALLOWED_PEER_UIDS"),
		os.Getenv("FN_NSPAWN_ALLOWED_PEER_COMMS"),
	)
	if !allowed {
		log.Printf("[WARN] 拒绝未授权 Unix Socket 连接: uid=%d pid=%d comm=%q", cred.Uid, cred.Pid, comm)
	}
	return allowed
}

// ConfigureUnixSocketPermissions applies restrictive group ownership/permissions when
// configured, falling back to 0666 with kernel SO_PEERCRED enforcement.
func ConfigureUnixSocketPermissions(socketPath string) {
	mode := os.FileMode(0666)
	hasExplicitGroup := false

	if grpName := strings.TrimSpace(os.Getenv("FN_NSPAWN_SOCKET_GROUP")); grpName != "" {
		if grp, err := user.LookupGroup(grpName); err == nil {
			if gid, pErr := strconv.Atoi(grp.Gid); pErr == nil {
				if cErr := os.Chown(socketPath, -1, gid); cErr == nil {
					mode = 0660
					hasExplicitGroup = true
				} else {
					log.Printf("[WARN] 设置 Unix Socket 属组 (%s) 失败: %v", grpName, cErr)
				}
			}
		} else {
			log.Printf("[WARN] 未找到 Unix Socket 属组 (%s): %v", grpName, err)
		}
	}

	if rawMode := strings.TrimSpace(os.Getenv("FN_NSPAWN_SOCKET_MODE")); rawMode != "" {
		if parsed, err := strconv.ParseUint(rawMode, 8, 32); err == nil && parsed <= 0777 {
			mode = os.FileMode(parsed)
		} else {
			log.Printf("[WARN] 忽略非法的 FN_NSPAWN_SOCKET_MODE=%q", rawMode)
		}
	} else if !hasExplicitGroup {
		mode = 0666
	}

	if err := os.Chmod(socketPath, mode); err != nil {
		log.Printf("[WARN] 设置 Unix Socket 权限 (%#o) 失败: %v", mode, err)
	}
}
