package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultBaseURL      = "https://ilinkai.weixin.qq.com"
	DefaultPollSeconds  = 2
	DefaultMaxFileBytes = 20 * 1024 * 1024 // 20 MiB
	EnvConfigPath       = "WECHAT_ILINK_CONFIG"
	EnvBotToken         = "WECHAT_ILINK_TOKEN"
)

type Config struct {
	BaseURL      string   `toml:"base_url"`
	BotID        string   `toml:"bot_id"`
	OwnerID      string   `toml:"owner_id"`
	StateDir     string   `toml:"state_dir"`
	TokenFile    string   `toml:"token_file"`
	TokenCommand []string `toml:"token_command"`
	PollSeconds  int      `toml:"poll_seconds"`
	MaxFileBytes int64    `toml:"max_file_bytes"`
	OnMessage    string   `toml:"on_message"`
	HookCooldown int      `toml:"hook_cooldown_seconds"`
	HealthListen string   `toml:"health_listen"`
	BotAgent     string   `toml:"bot_agent"`
}

func DefaultConfigPath() string {
	if v := strings.TrimSpace(os.Getenv(EnvConfigPath)); v != "" {
		return ExpandHome(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "config.toml"
	}
	return filepath.Join(home, ".config", "wechat-ilink", "config.toml")
}

func DefaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".wechat-ilink-state"
	}
	return filepath.Join(home, ".local", "state", "wechat-ilink")
}

func ExpandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	path = ExpandHome(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := &Config{
		BaseURL:      DefaultBaseURL,
		StateDir:     DefaultStateDir(),
		PollSeconds:  DefaultPollSeconds,
		MaxFileBytes: DefaultMaxFileBytes,
		HookCooldown: 2,
		BotAgent:     "WeChatILinkCLI/0.1.0",
	}
	if err := toml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Normalize() {
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = DefaultBaseURL
	}
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if strings.TrimSpace(c.StateDir) == "" {
		c.StateDir = DefaultStateDir()
	}
	c.StateDir = ExpandHome(c.StateDir)
	if strings.TrimSpace(c.TokenFile) == "" {
		c.TokenFile = filepath.Join(c.StateDir, "bot.token")
	} else {
		c.TokenFile = ExpandHome(c.TokenFile)
	}
	if c.PollSeconds < 1 {
		c.PollSeconds = DefaultPollSeconds
	}
	if c.MaxFileBytes <= 0 {
		c.MaxFileBytes = DefaultMaxFileBytes
	}
	if c.HookCooldown < 0 {
		c.HookCooldown = 0
	}
	if strings.TrimSpace(c.BotAgent) == "" {
		c.BotAgent = "WeChatILinkCLI/0.1.0"
	}
}

func (c *Config) Validate() error {
	if !IsTrustedWeixinURL(c.BaseURL) {
		return fmt.Errorf("untrusted base_url %q: must be https on *.weixin.qq.com or *.wechat.com", c.BaseURL)
	}
	if strings.TrimSpace(c.BotID) == "" {
		return errors.New("missing bot_id in config (run `wechat-ilink login` first)")
	}
	if strings.TrimSpace(c.OwnerID) == "" {
		return errors.New("missing owner_id in config (run `wechat-ilink login` first)")
	}
	return nil
}

func (c *Config) ResolveToken(ctx context.Context) (string, error) {
	if tok := strings.TrimSpace(os.Getenv(EnvBotToken)); tok != "" {
		return validateTokenFormat(tok)
	}
	if len(c.TokenCommand) > 0 {
		cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		exe := ExpandHome(c.TokenCommand[0])
		cmd := exec.CommandContext(cmdCtx, exe, c.TokenCommand[1:]...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("token_command failed: %w", err)
		}
		tok := strings.TrimSpace(stdout.String())
		if tok == "" {
			return "", errors.New("token_command returned empty token")
		}
		return validateTokenFormat(tok)
	}
	if c.TokenFile != "" {
		raw, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return "", fmt.Errorf("read token_file %s: %w (set %s, token_command, or run `wechat-ilink login`)", c.TokenFile, err, EnvBotToken)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("token_file %s is empty", c.TokenFile)
		}
		return validateTokenFormat(tok)
	}
	return "", fmt.Errorf("no bot token configured (set %s, token_command, or token_file)", EnvBotToken)
}

func validateTokenFormat(tok string) (string, error) {
	if strings.ContainsAny(tok, "\r\n\x00") {
		return "", errors.New("resolved token contains invalid control characters")
	}
	return tok, nil
}

// IsTrustedWeixinURL enforces strict HTTPS origin validation on Official WeChat domains.
func IsTrustedWeixinURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "weixin.qq.com" ||
		strings.HasSuffix(host, ".weixin.qq.com") ||
		host == "wechat.com" ||
		strings.HasSuffix(host, ".wechat.com")
}

// SaveLogin writes the token to a 0600 file in stateDir and writes/updates config.toml (0600)
// without embedding plaintext secrets in config.toml.
func SaveLogin(cfgPath, stateDir, baseURL, botID, ownerID, botToken string) (tokenPath string, err error) {
	cfgPath = ExpandHome(cfgPath)
	if cfgPath == "" {
		cfgPath = DefaultConfigPath()
	}
	stateDir = ExpandHome(stateDir)
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	if baseURL == "" || !IsTrustedWeixinURL(baseURL) {
		baseURL = DefaultBaseURL
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("create state_dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return "", fmt.Errorf("create config dir: %w", err)
	}

	tokenPath = filepath.Join(stateDir, "bot.token")
	if err := writeFileAtomic(tokenPath, []byte(strings.TrimSpace(botToken)+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write token file: %w", err)
	}

	cfg := &Config{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		BotID:        botID,
		OwnerID:      ownerID,
		StateDir:     stateDir,
		TokenFile:    tokenPath,
		PollSeconds:  DefaultPollSeconds,
		MaxFileBytes: DefaultMaxFileBytes,
		HookCooldown: 2,
		BotAgent:     "WeChatILinkCLI/0.1.0",
	}
	if existing, loadErr := os.ReadFile(cfgPath); loadErr == nil {
		_ = toml.Unmarshal(existing, cfg)
		cfg.BaseURL = strings.TrimRight(baseURL, "/")
		cfg.BotID = botID
		cfg.OwnerID = ownerID
		if cfg.StateDir == "" {
			cfg.StateDir = stateDir
		}
		cfg.TokenFile = tokenPath
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return "", fmt.Errorf("encode config: %w", err)
	}
	if err := writeFileAtomic(cfgPath, buf.Bytes(), 0o600); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	return tokenPath, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(tmp)
		return writeErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
