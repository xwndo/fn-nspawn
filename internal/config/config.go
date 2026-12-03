package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var (
	ErrInvalidConfig = errors.New("invalid app config")
	reSafeNICName    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,14}$`)
	reSafeSuite      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	reSafeTmpSize    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[KMGTPkmgtp]?$`)
)

type AppConfig struct {
	StandardBaseRoot      string   `json:"standard_base_root"`
	BaseRoots             []string `json:"base_roots"`
	DefaultPhysicalNIC    string   `json:"default_physical_nic"`
	DefaultMirror         string   `json:"default_mirror"`
	DefaultSecurityMirror string   `json:"default_security_mirror"`
	DefaultSuite          string   `json:"default_suite"`
	DefaultTmpSize        string   `json:"default_tmp_size"`
}

type Store struct {
	mu       sync.RWMutex
	filePath string
	cfg      AppConfig
}

func DefaultAppConfig() AppConfig {
	return AppConfig{
		StandardBaseRoot:      "/vol1/nspawn",
		BaseRoots:             []string{"/vol1/nspawn"},
		DefaultPhysicalNIC:    "",
		DefaultMirror:         "https://mirrors.ustc.edu.cn/debian",
		DefaultSecurityMirror: "https://mirrors.ustc.edu.cn/debian-security",
		DefaultSuite:          "trixie",
		DefaultTmpSize:        "4G",
	}
}

func sanitizeSingleLine(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(s))
}

func hasControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func isAbsHostPath(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`)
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

func validateMirrorURL(label, raw string) error {
	val := strings.TrimSpace(raw)
	if val == "" {
		return nil
	}
	if strings.ContainsAny(val, " \t\r\n\x00\"'") {
		return fmt.Errorf("%w: %s 包含非法空白或引号字符", ErrInvalidConfig, label)
	}
	u, err := url.Parse(val)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: %s 必须是有效的 http/https URL: %s", ErrInvalidConfig, label, raw)
	}
	return nil
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("拒绝读取非常规配置文件: %s", path)
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("配置文件过大: %s", path)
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
		return nil, fmt.Errorf("配置文件内容超过上限: %s", path)
	}
	return data, nil
}

func NewStore(etcDir string) (*Store, error) {
	if etcDir == "" {
		etcDir = "./data"
	}
	if err := os.MkdirAll(etcDir, 0755); err != nil {
		return nil, err
	}
	fp := filepath.Join(etcDir, "config.json")
	s := &Store{
		filePath: fp,
		cfg:      DefaultAppConfig(),
	}
	if data, err := readRegularFileBounded(fp, 1<<20); err == nil {
		var loaded AppConfig
		if uErr := json.Unmarshal(data, &loaded); uErr == nil {
			s.cfg = mergeDefaults(loaded)
		} else {
			bak := fp + ".corrupt"
			if lst, lErr := os.Lstat(bak); lErr != nil || lst.Mode()&os.ModeSymlink == 0 {
				_ = os.WriteFile(bak, data, 0600)
			}
			log.Printf("[WARN] 解析配置文件 %s 失败 (%v)，已备份至 %s 并回退默认配置", fp, uErr, bak)
			_ = s.Save(s.cfg)
		}
	} else {
		// Initialize defaults from wizard env if present
		if base := sanitizeSingleLine(os.Getenv("wizard_base_root")); base != "" {
			clean := filepath.Clean(base)
			if isAbsHostPath(clean) && !isCriticalHostDir(clean) {
				s.cfg.StandardBaseRoot = clean
				s.cfg.BaseRoots = []string{clean}
			}
		}
		_ = s.Save(s.cfg)
	}
	return s, nil
}

func mergeDefaults(c AppConfig) AppConfig {
	def := DefaultAppConfig()
	c.StandardBaseRoot = sanitizeSingleLine(c.StandardBaseRoot)
	c.DefaultPhysicalNIC = sanitizeSingleLine(c.DefaultPhysicalNIC)
	c.DefaultMirror = sanitizeSingleLine(c.DefaultMirror)
	c.DefaultSecurityMirror = sanitizeSingleLine(c.DefaultSecurityMirror)
	c.DefaultSuite = sanitizeSingleLine(c.DefaultSuite)
	c.DefaultTmpSize = sanitizeSingleLine(c.DefaultTmpSize)

	if c.StandardBaseRoot == "" || c.StandardBaseRoot == "." {
		for _, r := range c.BaseRoots {
			clean := filepath.Clean(sanitizeSingleLine(r))
			if filepath.Base(clean) == "nspawn-std" {
				c.StandardBaseRoot = clean
				break
			}
		}
		if (c.StandardBaseRoot == "" || c.StandardBaseRoot == ".") && len(c.BaseRoots) > 0 {
			clean := filepath.Clean(sanitizeSingleLine(c.BaseRoots[0]))
			if clean != "" && clean != "." {
				c.StandardBaseRoot = clean
			}
		}
		if c.StandardBaseRoot == "" || c.StandardBaseRoot == "." {
			c.StandardBaseRoot = def.StandardBaseRoot
		}
	} else {
		c.StandardBaseRoot = filepath.Clean(c.StandardBaseRoot)
	}
	if c.DefaultMirror == "" {
		c.DefaultMirror = def.DefaultMirror
	}
	if c.DefaultSecurityMirror == "" {
		c.DefaultSecurityMirror = def.DefaultSecurityMirror
	}
	if c.DefaultSuite == "" {
		c.DefaultSuite = def.DefaultSuite
	}
	if c.DefaultTmpSize == "" {
		c.DefaultTmpSize = def.DefaultTmpSize
	}
	return c
}

func (s *Store) Get() AppConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.cfg
	out.BaseRoots = append([]string(nil), s.cfg.BaseRoots...)
	return out
}

func (s *Store) Save(next AppConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, field := range []string{
		next.StandardBaseRoot,
		next.DefaultPhysicalNIC,
		next.DefaultMirror,
		next.DefaultSecurityMirror,
		next.DefaultSuite,
		next.DefaultTmpSize,
	} {
		if hasControlChars(field) {
			return fmt.Errorf("%w: 配置项包含非法控制字符", ErrInvalidConfig)
		}
	}
	for _, r := range next.BaseRoots {
		if hasControlChars(r) {
			return fmt.Errorf("%w: 补充扫描目录包含非法控制字符", ErrInvalidConfig)
		}
	}

	next = mergeDefaults(next)
	if !isAbsHostPath(next.StandardBaseRoot) || isCriticalHostDir(next.StandardBaseRoot) {
		return fmt.Errorf("%w: 标准容器根目录必须是安全的非系统绝对路径: %s", ErrInvalidConfig, next.StandardBaseRoot)
	}
	if next.DefaultPhysicalNIC != "" && !reSafeNICName.MatchString(next.DefaultPhysicalNIC) {
		return fmt.Errorf("%w: 非法的默认物理网卡名称: %s", ErrInvalidConfig, next.DefaultPhysicalNIC)
	}
	if err := validateMirrorURL("默认镜像源", next.DefaultMirror); err != nil {
		return err
	}
	if err := validateMirrorURL("默认安全镜像源", next.DefaultSecurityMirror); err != nil {
		return err
	}
	if next.DefaultSuite != "" && !reSafeSuite.MatchString(next.DefaultSuite) {
		return fmt.Errorf("%w: 非法的默认系统版本代号: %s", ErrInvalidConfig, next.DefaultSuite)
	}
	if next.DefaultTmpSize != "" && !reSafeTmpSize.MatchString(next.DefaultTmpSize) {
		return fmt.Errorf("%w: 非法的默认 /tmp 容量格式: %s", ErrInvalidConfig, next.DefaultTmpSize)
	}

	seen := make(map[string]bool)
	cleanRoots := make([]string, 0, len(next.BaseRoots))
	for _, r := range next.BaseRoots {
		trimmed := sanitizeSingleLine(r)
		if trimmed == "" {
			continue
		}
		c := filepath.Clean(trimmed)
		if c == "." || c == "" || seen[c] {
			continue
		}
		if !isAbsHostPath(c) || isCriticalHostDir(c) {
			return fmt.Errorf("%w: 补充扫描目录必须是安全的非系统绝对路径: %s", ErrInvalidConfig, r)
		}
		seen[c] = true
		cleanRoots = append(cleanRoots, c)
	}
	next.BaseRoots = cleanRoots

	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if lst, lErr := os.Lstat(s.filePath); lErr == nil && lst.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝覆盖符号链接配置文件: %s", s.filePath)
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(s.filePath), ".config.json.tmp-*")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0644); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.filePath); err != nil {
		return err
	}
	cleanupTmp = false
	s.cfg = next
	return nil
}

func (s *Store) AddBaseRoot(root string) error {
	if hasControlChars(root) {
		return nil
	}
	cfg := s.Get()
	c := filepath.Clean(sanitizeSingleLine(root))
	if c == "" || c == "." || !isAbsHostPath(c) || isCriticalHostDir(c) {
		return nil
	}
	for _, existing := range cfg.BaseRoots {
		if existing == c {
			return nil
		}
	}
	cfg.BaseRoots = append(cfg.BaseRoots, c)
	return s.Save(cfg)
}
