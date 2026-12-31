package models

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// type Config struct {
// 	ID    int
// 	Key   string
// 	Value string
// }

// Config 配置结构体
type Config struct {
	JwtSecret               string `yaml:"jwt_secret"`  // JWT密钥
	ExpireDays              int    `yaml:"expire_days"` // 过期天数
	Port                    int    `yaml:"port"`        // 端口号
	UpstreamProxyURL        string `yaml:"upstream_proxy_url"`
	PendingUpstreamProxyURL string `yaml:"pending_upstream_proxy_url"`
}

var upstreamProxyConfigMu sync.Mutex
var configFileMu sync.RWMutex

func SetUpstreamProxyURL(raw string) error {
	upstreamProxyConfigMu.Lock()
	defer upstreamProxyConfigMu.Unlock()
	cfg := ReadConfig()
	cfg.UpstreamProxyURL = strings.TrimSpace(raw)
	cfg.PendingUpstreamProxyURL = ""
	return writeConfig(cfg)
}

func SetPendingUpstreamProxyURL(raw string) error {
	upstreamProxyConfigMu.Lock()
	defer upstreamProxyConfigMu.Unlock()
	cfg := ReadConfig()
	cfg.PendingUpstreamProxyURL = strings.TrimSpace(raw)
	return writeConfig(cfg)
}

func ActivatePendingUpstreamProxyURL(raw string) (bool, error) {
	upstreamProxyConfigMu.Lock()
	defer upstreamProxyConfigMu.Unlock()
	cfg := ReadConfig()
	if cfg.PendingUpstreamProxyURL != strings.TrimSpace(raw) {
		return false, nil
	}
	cfg.UpstreamProxyURL = strings.TrimSpace(raw)
	cfg.PendingUpstreamProxyURL = ""
	return true, writeConfig(cfg)
}

func writeConfig(cfg Config) error {
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("serialize config: %w", err)
	}
	data = []byte(comment + string(data))
	return writeConfigFile(data)
}

var comment string = `# jwt_secret: JWT密钥
# expire_days: token 过期天数
# port: 启动端口
`

// 初始化配置
func ConfigInit() error {
	if err := os.MkdirAll("./db", 0700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := restrictConfigDirectory("./db"); err != nil {
		return fmt.Errorf("secure config directory: %w", err)
	}
	cfg := Config{ExpireDays: 14, Port: 8000}
	if data, err := readConfigFileAt("./db/config.yaml"); err == nil {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("parse config file: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read config file: %w", err)
	}
	if cfg.JwtSecret == "" {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return fmt.Errorf("generate JWT secret: %w", err)
		}
		cfg.JwtSecret = hex.EncodeToString(secret)
	}
	if cfg.ExpireDays <= 0 {
		cfg.ExpireDays = 14
	}
	if cfg.Port <= 0 {
		cfg.Port = 8000
	}
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("serialize config: %w", err)
	}
	data = []byte(comment + string(data))
	return writeConfigFile(data)
}

// 读取配置
func ReadConfig() Config {
	file, err := readConfigFileAt("./db/config.yaml")
	if err != nil {
		log.Println(err)
	}
	cfg := Config{ExpireDays: 14, Port: 8000}
	yaml.Unmarshal(file, &cfg)
	if cfg.ExpireDays <= 0 {
		cfg.ExpireDays = 14
	}
	if cfg.Port <= 0 {
		cfg.Port = 8000
	}
	return cfg
}

// 设置配置
func SetConfig(newCfg Config) error {
	oldCfg := ReadConfig() // 读取旧的配置文件
	// 覆盖新的字段
	if newCfg.JwtSecret != "" {
		oldCfg.JwtSecret = newCfg.JwtSecret
	}
	if newCfg.ExpireDays != 0 {
		oldCfg.ExpireDays = newCfg.ExpireDays
	}
	if newCfg.Port != 0 {
		oldCfg.Port = newCfg.Port
	}
	// 写入文件
	data, err := yaml.Marshal(&oldCfg)
	if err != nil {
		return fmt.Errorf("serialize config: %w", err)
	}
	data = []byte(comment + string(data)) // 添加注释
	return writeConfigFile(data)
}

func writeConfigFile(data []byte) error {
	return writeConfigFileAt("./db/config.yaml", data, restrictConfigFile)
}

func writeConfigFileAt(path string, data []byte, restrictFile func(string) error) error {
	configFileMu.Lock()
	defer configFileMu.Unlock()
	return writeConfigFileAtUnlocked(path, data, restrictFile)
}

func readConfigFileAt(path string) ([]byte, error) {
	configFileMu.RLock()
	defer configFileMu.RUnlock()
	return os.ReadFile(path)
}

func writeConfigFileAtUnlocked(path string, data []byte, restrictFile func(string) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config file: %w", err)
	}
	tempPath := file.Name()
	closed := false
	replaced := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		if !replaced {
			_ = os.Remove(tempPath)
		}
	}()
	if err := restrictFile(tempPath); err != nil {
		return fmt.Errorf("restrict config file permissions: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write config file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync config file: %w", err)
	}
	closeErr := file.Close()
	closed = true
	if closeErr != nil {
		return fmt.Errorf("close config file: %w", closeErr)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}
	replaced = true
	return nil
}
