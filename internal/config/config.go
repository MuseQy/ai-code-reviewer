// Package config 把环境变量集中转换成强类型配置；业务层不直接读取环境变量。
package config

import (
	"fmt"     // 为配置错误补充变量名。
	"os"      // 读取当前进程继承的环境变量。
	"strconv" // 将字符串转换成整数。
	"strings" // 去除配置值首尾空白。
	"time"    // 解析 45s、1m 等时长。

	"ai-code-reviewer/internal/database" // 数据库自身的配置结构。
)

// Config 只保存配置数据；HTTP 客户端、仓库等实际对象在 main 中创建。
type Config struct {
	DatabaseURL   string        // 可能含密码，不打印完整 Config。
	DBMaxOpen     int           // 数据库最多打开连接数。
	DBMaxIdle     int           // 数据库最多空闲连接数。
	DBMaxLifetime time.Duration // 每根连接的最长复用时间。
	DBTimeout     time.Duration // 单次数据库操作及收尾落库预算。

	HTTPAddr        string        // 管理接口监听地址，默认 127.0.0.1:8091。
	ReviewMode      string        // demo / demo-failure / openai-compatible；调用失败不会自动降级。
	LLMTimeout      time.Duration // 单次出站 HTTP 调用的时间上限。
	LLMBaseURL      string        // API 根地址；适配器会追加 /chat/completions。
	LLMAPIKey       string        // 只放在 Authorization 请求头，不写进日志和结果。
	LLMModel        string        // 真实模式显式填写，不假设你有某个模型的权限。
	MaxOutputTokens int           // 发送给供应商的输出上限，不是实际消耗。
	TokenLimitField string        // max_completion_tokens 或 max_tokens，适配供应商差异。
	ResponseFormat  string        // json_object 或 prompt；后者不发送 response_format 字段。
	LLMTemperature  *float64      // 采样温度（默认 0，代码审查提升确定性；填 unset 时省略字段）。
	LLMMaxRetries   int           // 针对 429/502/503/504 的局部重试次数（默认 2，范围 0..5）。
}

// Load 只在启动时调用；修改环境变量之后需要重启，程序不会自动读取 .env 文件。
func Load() (Config, error) {
	cfg := Config{
		HTTPAddr:        envOr("HTTP_ADDR", "127.0.0.1:8091"),
		ReviewMode:      envOr("REVIEW_MODE", "demo"),
		LLMBaseURL:      envOr("LLM_BASE_URL", "https://api.openai.com/v1"),
		LLMAPIKey:       strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		LLMModel:        strings.TrimSpace(os.Getenv("LLM_MODEL")),
		TokenLimitField: envOr("LLM_TOKEN_LIMIT_FIELD", "max_completion_tokens"),
		ResponseFormat:  envOr("LLM_RESPONSE_FORMAT", "json_object"),
	} // 这些都是非秘密的默认值；密钥和模型名没有默认值。
	if cfg.ReviewMode != "demo" && cfg.ReviewMode != "demo-failure" && cfg.ReviewMode != "openai-compatible" {
		return Config{}, fmt.Errorf("REVIEW_MODE 必须为 demo、demo-failure 或 openai-compatible")
	}
	var err error // 下面逐项赋值；任何一项错误都阻止启动。
	cfg.LLMTimeout, err = durationEnv("LLM_TIMEOUT", "45s")
	if err != nil {
		return Config{}, err
	}
	cfg.MaxOutputTokens, err = strconv.Atoi(envOr("LLM_MAX_OUTPUT_TOKENS", "2048"))
	if err != nil || cfg.MaxOutputTokens < 1 {
		return Config{}, fmt.Errorf("LLM_MAX_OUTPUT_TOKENS 必须为正整数")
	}
	cfg.LLMMaxRetries, err = strconv.Atoi(envOr("LLM_MAX_RETRIES", "2"))
	if err != nil || cfg.LLMMaxRetries < 0 || cfg.LLMMaxRetries > 5 {
		return Config{}, fmt.Errorf("LLM_MAX_RETRIES 必须为 0..5 的整数")
	}
	cfg.LLMTemperature, err = temperatureEnv("LLM_TEMPERATURE", "0")
	if err != nil {
		return Config{}, err
	}
	db, err := LoadDatabase() // 迁移命令也复用此函数，不要求配置 LLM。
	if err != nil {
		return Config{}, err
	}
	cfg.DatabaseURL, cfg.DBMaxOpen, cfg.DBMaxIdle = db.URL, db.MaxOpen, db.MaxIdle
	cfg.DBMaxLifetime, cfg.DBTimeout = db.MaxLifetime, db.Timeout
	return cfg, nil // URL、Key、模型及协议选项在创建真实适配器时检查。
}

// envOr 将“未设置”和“只有空白”都视为缺省；适合本 Demo 的配置语义。
func envOr(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name)) // 读取的是当前进程环境，而非配置文件。
	if value == "" {
		return fallback
	}
	return value
}

// durationEnv 设置合理上界，避免零超时、负时长或溢出导致服务配置失效。
func durationEnv(name, fallback string) (time.Duration, error) {
	value, err := time.ParseDuration(envOr(name, fallback)) // 例如 "45s" 转为 time.Duration。
	if err != nil || value <= 0 || value > 10*time.Minute {
		return 0, fmt.Errorf("%s 必须为大于 0 且不超过 10m 的时长，例如 45s", name)
	}
	return value, nil
}

// temperatureEnv 解析可选采样温度；支持 "unset" 显式省略该字段（适配推理模型）。
func temperatureEnv(name, fallback string) (*float64, error) {
	raw := strings.ToLower(envOr(name, fallback))
	if raw == "unset" || raw == "none" {
		return nil, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 || v > 2 {
		return nil, fmt.Errorf("%s 必须为 0..2 的浮点数或 unset", name)
	}
	return &v, nil
}

// LoadDatabase 只读取数据库配置，执行迁移无需依赖模型配置是否完整。
func LoadDatabase() (database.Options, error) {
	options := database.Options{URL: envOr("DATABASE_URL", "postgres://review:review_dev_password@127.0.0.1:5438/ai_code_reviewer?sslmode=disable")}
	var err error
	options.MaxOpen, err = strconv.Atoi(envOr("DB_MAX_OPEN_CONNS", "10"))
	if err != nil || options.MaxOpen < 1 || options.MaxOpen > 100 {
		return database.Options{}, fmt.Errorf("DB_MAX_OPEN_CONNS 必须为 1..100")
	}
	options.MaxIdle, err = strconv.Atoi(envOr("DB_MAX_IDLE_CONNS", "5"))
	if err != nil || options.MaxIdle < 0 || options.MaxIdle > options.MaxOpen {
		return database.Options{}, fmt.Errorf("DB_MAX_IDLE_CONNS 必须为 0..DB_MAX_OPEN_CONNS")
	}
	options.Timeout, err = durationEnv("DB_TIMEOUT", "5s")
	if err != nil {
		return database.Options{}, err
	}
	options.MaxLifetime, err = durationEnv("DB_CONN_MAX_LIFETIME", "5m")
	if err != nil {
		return database.Options{}, err
	}
	return options, nil // 默认 URL 只用于本机 Compose 演示；远程连接需设置 TLS 配置。
}
