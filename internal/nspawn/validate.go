package nspawn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reTmpSizeFmt         = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[KMGTPkmgtp]?$`)
	reMemoryMaxFmt       = regexp.MustCompile(`^(infinity|[0-9]+(\.[0-9]+)?([KMGTPBkmgtpb](i?[Bb])?|%))$`)
	reCPUQuotaFmt        = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?%$`)
	reTasksMaxFmt        = regexp.MustCompile(`^(infinity|[0-9]+)$`)
	reSafeNICName        = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,15}$`)
	reSafeSuite          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	reManagedServiceName = regexp.MustCompile(`^nspawn-[a-zA-Z0-9][a-zA-Z0-9_.-]*\.service$`)
	reExtServiceName     = regexp.MustCompile(`^systemd-nspawn@[a-zA-Z0-9][a-zA-Z0-9_.@-]*\.service$`)
)

func hasControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func sanitizeSingleLineText(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(s))
}

func isAbsHostOrContainerPath(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`)
}

func hasUnescapedBindColon(p string) bool {
	rest := p
	if vol := filepath.VolumeName(p); vol != "" {
		rest = strings.TrimPrefix(p, vol)
	}
	return strings.Contains(rest, ":")
}

func validateTmpSize(s string) error {
	val := strings.TrimSpace(s)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || !reTmpSizeFmt.MatchString(val) {
		return fmt.Errorf("无效的 /tmp 容量格式: %s（示例：4G、512M）", s)
	}
	return nil
}

func validateMemoryMax(s string) error {
	val := strings.TrimSpace(s)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || !reMemoryMaxFmt.MatchString(val) {
		return fmt.Errorf("无效的 MemoryMax 格式: %s（示例：4G、512M、80%%、infinity）", s)
	}
	return nil
}

func validateCPUQuota(s string) error {
	val := strings.TrimSpace(s)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || !reCPUQuotaFmt.MatchString(val) {
		return fmt.Errorf("无效的 CPUQuota 格式: %s（示例：100%%、200%%）", s)
	}
	return nil
}

func validateTasksMax(s string) error {
	val := strings.TrimSpace(s)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || !reTasksMaxFmt.MatchString(val) {
		return fmt.Errorf("无效的 TasksMax 格式: %s（示例：4096、infinity）", s)
	}
	return nil
}

func validatePhysicalNIC(nic string) error {
	val := strings.TrimSpace(nic)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || strings.HasPrefix(val, "-") || !reSafeNICName.MatchString(val) {
		return fmt.Errorf("非法的物理网卡名称: %s", nic)
	}
	return nil
}

func validateSuite(suite string) error {
	val := strings.TrimSpace(suite)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || !reSafeSuite.MatchString(val) {
		return fmt.Errorf("非法的系统版本代号 (Suite): %s", suite)
	}
	return nil
}

func validateMirrorURL(raw string) error {
	val := strings.TrimSpace(raw)
	if val == "" {
		return nil
	}
	if strings.ContainsAny(val, " \t\r\n\x00\"'") {
		return fmt.Errorf("软件源镜像地址包含非法空白或引号字符")
	}
	u, err := url.Parse(val)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("软件源镜像地址必须是有效的 http/https URL: %s", raw)
	}
	return nil
}

func validatePassword(pw string) error {
	if hasControlChars(pw) {
		return errors.New("密码不能包含换行符或空字节")
	}
	return nil
}

func validateMachineName(machine string) error {
	val := strings.TrimSpace(machine)
	if val == "" {
		return errors.New("容器名称 (machine) 不能为空")
	}
	if hasControlChars(val) || strings.Contains(val, "..") || len(val) > 64 || !reMachineName.MatchString(val) {
		return fmt.Errorf("非法的容器名称 (machine): %s", machine)
	}
	return nil
}

func validateManagedServiceName(serviceName string) error {
	if hasControlChars(serviceName) {
		return fmt.Errorf("非法的受管 systemd 服务名称: %s", serviceName)
	}
	name := strings.TrimSpace(serviceName)
	if name == "" {
		return errors.New("systemd 服务名称 (service_name) 不能为空")
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") || !reManagedServiceName.MatchString(name) {
		return fmt.Errorf("非法的受管 systemd 服务名称: %s", serviceName)
	}
	return nil
}

func validateServiceNameAny(serviceName string) error {
	if hasControlChars(serviceName) {
		return fmt.Errorf("非法的 systemd 服务名称: %s", serviceName)
	}
	name := strings.TrimSpace(serviceName)
	if name == "" {
		return errors.New("systemd 服务名称 (service_name) 不能为空")
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("非法的 systemd 服务名称: %s", serviceName)
	}
	if reManagedServiceName.MatchString(name) || reExtServiceName.MatchString(name) {
		return nil
	}
	return fmt.Errorf("不支持的 systemd 服务名称: %s", serviceName)
}

func validateVethName(veth string) error {
	val := strings.TrimSpace(veth)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || strings.HasPrefix(val, "-") || !reSafeNICName.MatchString(val) {
		return fmt.Errorf("非法的 veth 网卡名称: %s", veth)
	}
	return nil
}

func validateRelativeSpecSubdir(field, raw string) error {
	val := strings.TrimSpace(raw)
	if val == "" {
		return nil
	}
	if hasControlChars(val) || isAbsHostOrContainerPath(val) || filepath.VolumeName(val) != "" {
		return fmt.Errorf("非法的目录布局字段 %s: %s（必须为相对路径）", field, raw)
	}
	cleaned := filepath.Clean(filepath.FromSlash(val))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("目录布局字段 %s 不能包含路径穿越: %s", field, raw)
	}
	return nil
}

func validateBindMountSyntax(binds []BindMount) error {
	for _, b := range binds {
		hp := strings.TrimSpace(b.HostPath)
		cp := strings.TrimSpace(b.ContainerPath)
		if hp == "" || cp == "" {
			return errors.New("Bind Mount 宿主机路径和容器路径均不能为空")
		}
		if hasControlChars(hp) || hasControlChars(cp) {
			return errors.New("Bind Mount 路径不能包含换行符或控制字符")
		}
		if hasUnescapedBindColon(hp) || hasUnescapedBindColon(cp) {
			return fmt.Errorf("Bind Mount 路径不能包含冒号 ':' 字符: %s -> %s", hp, cp)
		}
		if !isAbsHostOrContainerPath(hp) || !isAbsHostOrContainerPath(cp) {
			return fmt.Errorf("Bind Mount 必须使用绝对路径: %s -> %s", hp, cp)
		}
	}
	return nil
}

func ValidateContainerSpec(spec *ContainerSpec) error {
	if spec == nil {
		return errors.New("容器配置为空")
	}
	if err := validateMachineName(spec.Machine); err != nil {
		return err
	}
	if err := validateManagedServiceName(spec.System.ServiceName); err != nil {
		return err
	}
	if strings.TrimSpace(spec.System.Hostname) != "" {
		if err := validateMachineName(spec.System.Hostname); err != nil {
			return fmt.Errorf("非法的容器主机名 (hostname): %w", err)
		}
	}
	if u := strings.TrimSpace(spec.System.ContainerUser); u != "" {
		if hasControlChars(u) || !reUserName.MatchString(u) {
			return fmt.Errorf("非法的容器用户名: %s", spec.System.ContainerUser)
		}
	}
	switch strings.TrimSpace(spec.System.InitMode) {
	case "", InitModeSystemd, InitModeOpenWrt:
	default:
		return fmt.Errorf("非法的初始化模式 (init_mode): %s", spec.System.InitMode)
	}
	layoutFields := []struct {
		name string
		val  string
	}{
		{"rootfs_dir", spec.Layout.RootfsDir},
		{"config_dir", spec.Layout.ConfigDir},
		{"images_dir", spec.Layout.ImagesDir},
		{"snapshots_dir", spec.Layout.SnapshotsDir},
		{"exports_dir", spec.Layout.ExportsDir},
	}
	for _, lf := range layoutFields {
		if err := validateRelativeSpecSubdir(lf.name, lf.val); err != nil {
			return err
		}
	}
	if err := validatePhysicalNIC(spec.Network.PhysicalNIC); err != nil {
		return err
	}
	if err := validateVethName(spec.Network.Veth); err != nil {
		return err
	}
	if err := validateTmpSize(spec.Resources.TmpSize); err != nil {
		return err
	}
	if err := validateMemoryMax(spec.Resources.MemoryMax); err != nil {
		return err
	}
	if err := validateCPUQuota(spec.Resources.CPUQuota); err != nil {
		return err
	}
	if err := validateTasksMax(spec.Resources.TasksMax); err != nil {
		return err
	}
	if err := validateSuite(spec.Image.Suite); err != nil {
		return err
	}
	if err := validateMirrorURL(spec.Image.Mirror); err != nil {
		return err
	}
	if err := validateMirrorURL(spec.Image.SecurityMirror); err != nil {
		return err
	}
	return validateBindMountSyntax(spec.BindMounts)
}

func validateBindMounts(binds []BindMount) ([]BindMount, error) {
	var clean []BindMount
	for _, b := range binds {
		hp := strings.TrimSpace(b.HostPath)
		cp := strings.TrimSpace(b.ContainerPath)
		if hp == "" || cp == "" {
			return nil, errors.New("Bind Mount 宿主机路径和容器路径均不能为空")
		}
		if hasControlChars(hp) || hasControlChars(cp) {
			return nil, errors.New("Bind Mount 路径不能包含换行符或控制字符")
		}
		if hasUnescapedBindColon(hp) || hasUnescapedBindColon(cp) {
			return nil, fmt.Errorf("Bind Mount 路径不能包含冒号 ':' 字符: %s -> %s", hp, cp)
		}
		if !isAbsHostOrContainerPath(hp) || !isAbsHostOrContainerPath(cp) {
			return nil, fmt.Errorf("Bind Mount 必须使用绝对路径: %s -> %s", hp, cp)
		}
		st, err := os.Stat(hp)
		if err != nil || !st.IsDir() {
			return nil, fmt.Errorf("宿主机源目录不存在或不是目录: %s", hp)
		}
		clean = append(clean, BindMount{
			HostPath:      hp,
			ContainerPath: cp,
			ReadOnly:      b.ReadOnly,
		})
	}
	return clean, nil
}

func (m *Manager) acquireContainerOp(opName string, machines ...string) (func(), error) {
	var keys []string
	seen := make(map[string]bool)
	for _, raw := range machines {
		k := strings.TrimSpace(raw)
		if k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return func() {}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	if m.activeOps == nil {
		m.activeOps = make(map[string]string)
	}
	for _, k := range keys {
		if cur, busy := m.activeOps[k]; busy {
			return nil, fmt.Errorf("容器 %s 当前正在执行 [%s] 操作，请等待其完成后再试", k, cur)
		}
	}
	for _, k := range keys {
		m.activeOps[k] = opName
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			m.opMu.Lock()
			for _, k := range keys {
				delete(m.activeOps, k)
			}
			m.opMu.Unlock()
		})
	}, nil
}

const defaultProbeTimeout = 4 * time.Second

func execOutputTimeout(timeout time.Duration, name string, args ...string) ([]byte, error) {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func execRunTimeout(timeout time.Duration, name string, args ...string) error {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Run()
}

func isCriticalHostDir(raw string) bool {
	p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
	if p == "" || p == "." || p == "/" {
		return true
	}
	switch strings.TrimSuffix(p, "/") {
	case "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64",
		"/media", "/mnt", "/opt", "/proc", "/root", "/run", "/sbin",
		"/srv", "/sys", "/tmp", "/usr", "/var":
		return true
	}
	return false
}

func rejectSymlinkPath(path string) error {
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝操作符号链接路径: %s", path)
		}
	}
	return nil
}

func writeFileNoSymlink(path string, data []byte, perm os.FileMode) error {
	if strings.TrimSpace(path) == "" || hasControlChars(path) {
		return fmt.Errorf("非法的目标文件路径")
	}
	if err := rejectSymlinkPath(path); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

func readFileBounded(path string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("拒绝读取非常规文件: %s", path)
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("文件过大: %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("文件内容超过上限: %s", path)
	}
	return data, nil
}
