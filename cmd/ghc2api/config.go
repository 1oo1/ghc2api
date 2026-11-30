package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ghc2api/internal/copilot"
	"gopkg.in/yaml.v3"
)

const maxConfigSize = 1 << 20
const (
	defaultLogMaxSizeMB = 10
	defaultLogBackups   = 5
	maxLogMaxSizeMB     = 1 << 20
	maxLogBackups       = 100
	// defaultMaxConcurrentRequests 是 max_concurrent_requests 缺省值；显式 0 表示不限制。
	defaultMaxConcurrentRequests = 32
	// minSecretBytes 是 api_key 与 management_key 去除首尾空白后的最小字节数（非空时）。
	minSecretBytes = 32
	// minQuotaRefreshInterval 是 quota_refresh_interval 的下限，避免过于频繁地请求 GitHub 额度接口。
	minQuotaRefreshInterval = time.Minute
)

type appConfig struct {
	Listen        string `yaml:"listen"`
	DataPath      string `yaml:"data_path"`
	LogsPath      string `yaml:"logs_path"`
	Host          string `yaml:"host"`
	APIKey        string `yaml:"api_key"`        // 必填，去除首尾空白后至少 32 字节，与监听地址无关
	ManagementKey string `yaml:"management_key"` // 为空时禁用 Web 控制台与管理接口
	LogLevel      string `yaml:"log_level"`
	// LogToStderrValue 保留原值以区分缺省（默认同时写标准错误）与显式 false。
	LogToStderrValue    *bool         `yaml:"log_to_stderr"`
	LogFileOnly         bool          `yaml:"-"` // 为 true 时日志只写文件，不写标准错误
	ModelsCacheTTLValue string        `yaml:"models_cache_ttl"`
	ModelsCacheTTL      time.Duration `yaml:"-"`
	// QuotaRefreshIntervalValue 保留原值，解析与校验见 loadConfig。
	QuotaRefreshIntervalValue string        `yaml:"quota_refresh_interval"`
	QuotaRefreshInterval      time.Duration `yaml:"-"`
	// SessionAffinityValue 保留原值以区分缺省（默认开启）与显式关闭。
	SessionAffinityValue    *bool         `yaml:"session_affinity"`
	SessionAffinityTTLValue string        `yaml:"session_affinity_ttl"`
	SessionAffinity         bool          `yaml:"-"`
	SessionAffinityTTL      time.Duration `yaml:"-"`
	LogMaxSizeMBValue       *string       `yaml:"log_max_size_mb"` // 保留原值以便报告字段级校验错误。
	LogMaxBackupsValue      *string       `yaml:"log_max_backups"` // 显式解析以区分缺省值和非法输入。
	LogMaxSizeMB            int64         `yaml:"-"`
	LogMaxBackups           int           `yaml:"-"`
	// SessionAffinityMaxPerAccountValue 保留原值以区分缺省值和非法输入（同 log_max_backups）。
	SessionAffinityMaxPerAccountValue *string `yaml:"session_affinity_max_per_account"`
	SessionAffinityMaxPerAccount      int     `yaml:"-"`
	// AccountCooldownValue 保留原值以区分缺省值（2h）与非法输入；必须是大于 0 的 Go duration。
	AccountCooldownValue *string       `yaml:"account_cooldown"`
	AccountCooldown      time.Duration `yaml:"-"`
	// MaxConcurrentRequestsValue 保留原值以区分缺省值（32）与显式 0（不限制）；非法输入（同 log_max_backups）。
	MaxConcurrentRequestsValue *string `yaml:"max_concurrent_requests"`
	MaxConcurrentRequests      int     `yaml:"-"`

	DingDingRobotValue yaml.Node `yaml:"dingding-robot"`
	DingDingUsersValue yaml.Node `yaml:"dingding-user-ghcs"`
	dingDingRobot      dingDingRobotConfig
	dingDingMobiles    map[string]string // 规范化账号到手机号，解析后只读

	CacheDir            string      `yaml:"-"`
	configMode          os.FileMode `yaml:"-"`
	insecurePermissions bool        `yaml:"-"`
	// Accounts 按凭证文件名排序，每项对应 credentials 目录中的一个 GitHub Copilot 账号。
	Accounts []accountConfig `yaml:"-"`
}

// accountConfig 是一个 GitHub Copilot 账号的凭证及其来源文件信息。
type accountConfig struct {
	Token              string
	Host               string // 规范化后的 host
	User               string // 凭证文件名去掉 .json 后的 GitHub 用户名，保留原有大小写
	Disabled           bool   // 凭证文件中的 disabled 字段；为 true 时启动后不参与选择
	Priority           int    // 凭证文件中的 priority 字段；省略时为 0，数值越大越优先被选择
	Proxy              string // 凭证文件中的 proxy 字段（SOCKS5 代理 URL，已去除首尾空白）；空表示直连
	credentialFile     string
	credentialMode     os.FileMode
	insecureCredential bool
}

// loadConfig 只读取 YAML 中的设置，不读取环境变量或命令行覆盖项。
// 配置内容的解析与校验见 parseConfig；这里额外读取文件、记录权限，并加载账号、校验账号池。
func loadConfig(path string) (appConfig, error) {
	file, err := os.Open(path)
	if err != nil {
		return appConfig{}, fmt.Errorf("无法打开配置文件 %q: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return appConfig{}, fmt.Errorf("无法检查配置文件 %q 的权限: %w", path, err)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil {
		return appConfig{}, fmt.Errorf("无法读取配置文件 %q: %w", path, err)
	}
	config, err := parseConfig(path, data)
	if err != nil {
		return appConfig{}, err
	}
	config.configMode = info.Mode().Perm()
	config.insecurePermissions = runtime.GOOS != "windows" && config.configMode&0o077 != 0

	credentialsDir := filepath.Join(config.DataPath, credentialsDirName)
	// 启用管理接口时可以从零个账号开始，因此凭证目录不存在时自动创建，并允许没有凭证文件。
	allowEmpty := config.ManagementKey != ""
	if allowEmpty {
		if err := os.MkdirAll(credentialsDir, 0o700); err != nil {
			return appConfig{}, fmt.Errorf("无法创建 credentials 目录 %q: %w", credentialsDir, err)
		}
	}
	config.Accounts, err = loadAccounts(credentialsDir, config.Host, allowEmpty)
	if err != nil {
		return appConfig{}, err
	}
	// 启动前用与 serve 相同的配置校验账号，确保 loadConfig 通过即可创建账号池。
	// 校验用的池立即丢弃，因此其日志也丢弃：否则绑定文件损坏时的 Warn 会输出到默认 logger，并与 serve 输出的重复。
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := copilot.NewManagedPool(config.poolConfig(discard), config.poolAccounts()); err != nil {
		return appConfig{}, err
	}
	return config, nil
}

// parseConfig 解析并校验配置内容（与启动相同的规则），不访问文件系统、不加载账号。
// path 用于解析相对路径与错误信息。
func parseConfig(path string, data []byte) (appConfig, error) {
	if len(data) > maxConfigSize {
		return appConfig{}, fmt.Errorf("配置文件 %q 超过 1 MiB 限制", path)
	}

	var config appConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return appConfig{}, fmt.Errorf("配置文件 %q 不是有效 YAML: %w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return appConfig{}, errors.New("配置文件只允许包含一个 YAML 文档")
		}
		return appConfig{}, fmt.Errorf("配置文件 %q 包含无效的尾随内容: %w", path, err)
	}
	if err := config.parseDingDing(); err != nil {
		return appConfig{}, err
	}
	config.Listen = strings.TrimSpace(config.Listen)
	if config.Listen == "" {
		config.Listen = "127.0.0.1:8080"
	}
	config.DataPath = strings.TrimSpace(config.DataPath)
	if config.DataPath == "" {
		config.DataPath = "./data"
	}
	config.DataPath = resolveConfigPath(path, config.DataPath)
	config.CacheDir = filepath.Join(config.DataPath, "cache")
	config.LogsPath = strings.TrimSpace(config.LogsPath)
	if config.LogsPath == "" {
		config.LogsPath = "./logs"
	}
	config.LogsPath = resolveConfigPath(path, config.LogsPath)
	config.Host = strings.TrimSpace(config.Host)
	config.APIKey = strings.TrimSpace(config.APIKey)
	config.ManagementKey = strings.TrimSpace(config.ManagementKey)
	// api_key 永远必填，与监听地址无关；配置文件中的 allow_anonymous 键已被 KnownFields 拒绝。
	if config.APIKey == "" {
		return appConfig{}, errors.New("api_key 必填：请设置服务访问密钥，去除首尾空白后至少 32 字节（例如 openssl rand -hex 32 的输出）")
	}
	if err := checkSecretLength("api_key", config.APIKey); err != nil {
		return appConfig{}, err
	}
	if err := checkSecretLength("management_key", config.ManagementKey); err != nil {
		return appConfig{}, err
	}
	if config.ManagementKey != "" && config.ManagementKey == config.APIKey {
		return appConfig{}, errors.New("management_key 必须与 api_key 不同")
	}
	config.LogFileOnly = config.LogToStderrValue != nil && !*config.LogToStderrValue
	config.SessionAffinity = true
	if config.SessionAffinityValue != nil {
		config.SessionAffinity = *config.SessionAffinityValue
	}
	config.SessionAffinityTTL = copilot.DefaultSessionAffinityTTL
	if value := strings.TrimSpace(config.SessionAffinityTTLValue); value != "" {
		ttl, err := time.ParseDuration(value)
		if err != nil || ttl <= 0 {
			return appConfig{}, fmt.Errorf("无效的 session_affinity_ttl %q，必须是大于 0 的 Go duration（例如 2h）", value)
		}
		config.SessionAffinityTTL = ttl
	}
	config.SessionAffinityMaxPerAccount = copilot.DefaultSessionAffinityMaxPerAccount
	if value := config.SessionAffinityMaxPerAccountValue; value != nil {
		limit, err := strconv.Atoi(strings.TrimSpace(*value))
		if err != nil || limit < 0 {
			return appConfig{}, fmt.Errorf("无效的 session_affinity_max_per_account %q，必须是大于等于 0 的整数（0 表示不限制）", *value)
		}
		config.SessionAffinityMaxPerAccount = limit
	}
	config.AccountCooldown = copilot.DefaultAccountCooldown
	if value := config.AccountCooldownValue; value != nil {
		cooldown, err := time.ParseDuration(strings.TrimSpace(*value))
		if err != nil || cooldown <= 0 {
			return appConfig{}, fmt.Errorf("无效的 account_cooldown %q，必须是大于 0 的 Go duration（例如 2h）", *value)
		}
		config.AccountCooldown = cooldown
	}
	config.MaxConcurrentRequests = defaultMaxConcurrentRequests
	if value := config.MaxConcurrentRequestsValue; value != nil {
		limit, err := strconv.Atoi(strings.TrimSpace(*value))
		if err != nil || limit < 0 {
			return appConfig{}, fmt.Errorf("无效的 max_concurrent_requests %q，必须是大于等于 0 的整数（0 表示不限制）", *value)
		}
		config.MaxConcurrentRequests = limit
	}
	config.LogLevel = strings.ToLower(strings.TrimSpace(config.LogLevel))
	if config.LogLevel == "" {
		config.LogLevel = "info"
	}
	if _, err := logLevel(config.LogLevel); err != nil {
		return appConfig{}, err
	}
	if config.LogMaxSizeMBValue == nil {
		config.LogMaxSizeMB = defaultLogMaxSizeMB
	} else {
		value, err := strconv.ParseInt(strings.TrimSpace(*config.LogMaxSizeMBValue), 10, 64)
		if err != nil {
			return appConfig{}, fmt.Errorf("无效的 log_max_size_mb %q", *config.LogMaxSizeMBValue)
		}
		config.LogMaxSizeMB = value
		if config.LogMaxSizeMB < 1 || config.LogMaxSizeMB > maxLogMaxSizeMB {
			return appConfig{}, fmt.Errorf("无效的 log_max_size_mb %d，必须是 1 到 %d 之间的整数",
				config.LogMaxSizeMB, maxLogMaxSizeMB)
		}
	}
	if config.LogMaxBackupsValue == nil {
		config.LogMaxBackups = defaultLogBackups
	} else {
		value, err := strconv.Atoi(strings.TrimSpace(*config.LogMaxBackupsValue))
		if err != nil {
			return appConfig{}, fmt.Errorf("无效的 log_max_backups %q", *config.LogMaxBackupsValue)
		}
		config.LogMaxBackups = value
		if config.LogMaxBackups < 0 || config.LogMaxBackups > maxLogBackups {
			return appConfig{}, fmt.Errorf("无效的 log_max_backups %d，必须是 0 到 %d 之间的整数",
				config.LogMaxBackups, maxLogBackups)
		}
	}
	config.ModelsCacheTTL = copilot.DefaultModelsCacheTTL
	if value := strings.TrimSpace(config.ModelsCacheTTLValue); value != "" {
		ttl, err := time.ParseDuration(value)
		if err != nil || ttl <= 0 {
			return appConfig{}, fmt.Errorf("无效的 models_cache_ttl %q，必须是正的 Go duration（例如 2h）", value)
		}
		config.ModelsCacheTTL = ttl
	}
	config.QuotaRefreshInterval = copilot.DefaultQuotaRefreshInterval
	if value := strings.TrimSpace(config.QuotaRefreshIntervalValue); value != "" {
		interval, err := time.ParseDuration(value)
		if err != nil || interval < minQuotaRefreshInterval {
			return appConfig{}, fmt.Errorf("无效的 quota_refresh_interval %q，必须是不小于 1m 的 Go duration（例如 1h）", value)
		}
		config.QuotaRefreshInterval = interval
	}
	if err := validateListen(config.Listen); err != nil {
		return appConfig{}, err
	}
	return config, nil
}

// poolConfig 生成账号池的服务级配置；账号相关的设置由 poolAccounts 提供。
// 关闭会话亲和时 SessionAffinityTTL 为 0；每账号绑定上限与生成请求并发上限原样传入，0 表示不限制。
func (c appConfig) poolConfig(logger *slog.Logger) copilot.PoolConfig {
	return c.poolConfigWithRobotTransport(logger, nil)
}

func (c appConfig) poolConfigWithRobotTransport(logger *slog.Logger, robotTransport http.RoundTripper) copilot.PoolConfig {
	affinityTTL := c.SessionAffinityTTL
	if !c.SessionAffinity {
		affinityTTL = 0
	}
	return copilot.PoolConfig{
		APIKey: c.APIKey, ManagementKey: c.ManagementKey,
		CredentialsDir: filepath.Join(c.DataPath, credentialsDirName), CacheDir: c.CacheDir,
		Host: c.Host, ModelsCacheTTL: c.ModelsCacheTTL, QuotaRefreshInterval: c.QuotaRefreshInterval,
		SessionAffinityTTL: affinityTTL, SessionAffinityMaxPerAccount: c.SessionAffinityMaxPerAccount,
		AccountCooldown:       c.AccountCooldown,
		MaxConcurrentRequests: c.MaxConcurrentRequests, Logger: logger,
		OnCooldown402: c.dingDingNotifier(logger, robotTransport),
		LogFile:       filepath.Join(c.LogsPath, logFileName),
	}
}

// poolAccounts 把已加载的账号转换为账号池的输入，保持凭证文件名的顺序。
func (c appConfig) poolAccounts() []copilot.PoolAccount {
	accounts := make([]copilot.PoolAccount, 0, len(c.Accounts))
	for _, account := range c.Accounts {
		accounts = append(accounts, copilot.PoolAccount{
			Token: account.Token, Host: account.Host, User: account.User, Disabled: account.Disabled,
			Priority: account.Priority, Proxy: account.Proxy,
		})
	}
	return accounts
}

// checkSecretLength 校验非空的密钥字段（api_key 必填由 loadConfig 单独检查；management_key 为空表示禁用管理接口）：
// 去除首尾空白后为空时不做长度检查；非空时字节数必须不少于 minSecretBytes。
// 按字节计算（而非字符），因此多字节字符不会因字符数较少而被误判。
func checkSecretLength(field, value string) error {
	if value != "" && len(value) < minSecretBytes {
		return fmt.Errorf("%s 过短：去除首尾空白后至少需要 %d 字节，请使用随机字符串", field, minSecretBytes)
	}
	return nil
}

func resolveConfigPath(configFile, value string) string {
	path := filepath.Clean(value)
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(filepath.Dir(configFile), path)
}

// validateListen 校验监听地址的格式与端口。api_key 的必填与长度由 loadConfig 检查，与监听地址无关。
func validateListen(address string) error {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("无效的 listen 地址 %q: %w", address, err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 0 || portNumber > 65535 {
		return fmt.Errorf("listen 端口必须是 0 到 65535 之间的数字: %q", port)
	}
	return nil
}

func logLevel(value string) (slog.Level, error) {
	switch value {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("无效的 log_level %q，必须是 debug、info、warn 或 error", value)
	}
}

// newLogger 创建 JSON 日志器，最低级别由 level 决定；level 可在运行中修改（见 configFile.Save）。
func newLogger(level *slog.LevelVar, output io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level}))
}
