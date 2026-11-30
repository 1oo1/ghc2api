package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ghc2api/internal/copilot"
	"gopkg.in/yaml.v3"
)

type dingDingRobotConfig struct {
	webhook string
	secret  string
}

func (c *appConfig) parseDingDing() error {
	robot, err := parseDingDingRobot(c.DingDingRobotValue)
	if err != nil {
		return err
	}
	mobiles, err := parseDingDingMobiles(c.DingDingUsersValue)
	if err != nil {
		return err
	}
	c.dingDingRobot, c.dingDingMobiles = robot, mobiles
	c.DingDingRobotValue, c.DingDingUsersValue = yaml.Node{}, yaml.Node{}
	return nil
}

func parseDingDingRobot(node yaml.Node) (dingDingRobotConfig, error) {
	var robot dingDingRobotConfig
	if node.Kind == 0 || node.ShortTag() == "!!null" {
		return robot, nil
	}
	if node.Kind != yaml.MappingNode || node.ShortTag() != "!!map" {
		return robot, errors.New("dingding-robot 必须是映射")
	}
	seen := make(map[string]bool, 2)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" ||
			value.Kind != yaml.ScalarNode || value.ShortTag() != "!!str" || seen[key.Value] {
			return robot, errors.New("dingding-robot 的键和值必须是字符串，且键不能重复")
		}
		seen[key.Value] = true
		switch key.Value {
		case "webhook":
			robot.webhook = strings.TrimSpace(value.Value)
		case "secret":
			robot.secret = strings.TrimSpace(value.Value)
		default:
			return robot, errors.New("dingding-robot 只允许 webhook 和 secret")
		}
	}
	if robot.webhook == "" && robot.secret == "" {
		return robot, nil
	}
	if robot.secret == "" {
		return robot, errors.New("dingding-robot.secret 必须与 webhook 同时设置")
	}
	webhook, err := url.Parse(robot.webhook)
	invalidWebhook := errors.New("dingding-robot.webhook 必须是带有效 access_token 的完整 HTTPS 地址，且不能含用户凭据或片段")
	if err != nil || webhook.Scheme != "https" || webhook.Hostname() == "" || webhook.User != nil ||
		strings.Contains(robot.webhook, "#") || strings.ContainsFunc(robot.webhook, unicode.IsSpace) {
		return robot, invalidWebhook
	}
	if port := webhook.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return robot, invalidWebhook
		}
	}
	query, err := url.ParseQuery(webhook.RawQuery)
	tokens := query["access_token"]
	if err != nil || len(tokens) != 1 || strings.TrimSpace(tokens[0]) == "" {
		return robot, invalidWebhook
	}
	// 参数顺序不影响配置比较。签名与时间戳由发送时生成。
	query.Del("sign")
	query.Del("timestamp")
	webhook.RawQuery = query.Encode()
	robot.webhook = webhook.String()
	return robot, nil
}

func parseDingDingMobiles(node yaml.Node) (map[string]string, error) {
	if node.Kind == 0 || node.ShortTag() == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.MappingNode || node.ShortTag() != "!!map" {
		return nil, errors.New("dingding-user-ghcs 必须是手机号到账号列表的映射")
	}
	mobiles := make(map[string]string)
	seen := make(map[string]bool)
	for i := 0; i < len(node.Content); i += 2 {
		key, users := node.Content[i], node.Content[i+1]
		mobile := strings.TrimSpace(key.Value)
		digits := strings.TrimPrefix(mobile, "+")
		countryCode, localNumber, hasSeparator := strings.Cut(digits, "-")
		// 手机号按标量原文读取，保留前导 +、0 和国家区号分隔符。
		if key.Kind != yaml.ScalarNode || countryCode == "" || strings.Trim(countryCode, "0123456789") != "" ||
			(hasSeparator && (!strings.HasPrefix(mobile, "+") || localNumber == "" || strings.Trim(localNumber, "0123456789") != "" ||
				strings.Contains(localNumber, "-"))) || seen[mobile] {
			return nil, errors.New("dingding-user-ghcs 的手机号必须是不重复的数字字符串，可使用 +86-手机号 格式")
		}
		seen[mobile] = true
		if users.Kind != yaml.SequenceNode || users.ShortTag() != "!!seq" {
			return nil, errors.New("dingding-user-ghcs 的值必须是账号列表")
		}
		for _, node := range users.Content {
			user := strings.TrimSpace(node.Value)
			if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" || !copilot.ValidGitHubUserName(user) {
				return nil, errors.New("dingding-user-ghcs 包含无效的 GitHub 用户名")
			}
			id := strings.ToLower(user)
			if previous, exists := mobiles[id]; exists && previous != mobile {
				return nil, errors.New("dingding-user-ghcs 中同一账号只能映射到一个手机号")
			}
			mobiles[id] = mobile
		}
	}
	return mobiles, nil
}

func (c appConfig) dingDingNotifier(logger *slog.Logger, transport http.RoundTripper) func(context.Context, string) {
	robot, mobiles := c.dingDingRobot, c.dingDingMobiles
	if robot.webhook == "" || len(mobiles) == 0 {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return func(ctx context.Context, account string) {
		mobile := mobiles[account]
		if mobile == "" {
			return
		}
		if err := robot.send(ctx, client, account, mobile); err != nil {
			logger.WarnContext(ctx, "钉钉 402 通知失败", "id", account, "error", err.Error())
		}
	}
}

func (robot dingDingRobotConfig) send(ctx context.Context, client *http.Client, account, mobile string) error {
	var message struct {
		Type string `json:"msgtype"`
		Text struct {
			Content string `json:"content"`
		} `json:"text"`
		At struct {
			Mobiles []string `json:"atMobiles"`
			All     bool     `json:"isAtAll"`
		} `json:"at"`
	}
	message.Type = "text"
	message.Text.Content = fmt.Sprintf("账号 %s 收到上游 402 并进入冷却。@%s 请点一下确认支付 https://github.com/settings/billing/ai_usage", account, mobile)
	message.At.Mobiles = []string{mobile}
	body, _ := json.Marshal(message) // 消息只包含字符串、布尔值和字符串切片。

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, robot.webhook, bytes.NewReader(body))
	if err != nil {
		return errors.New("无法构造请求")
	}
	timestamp := strconv.FormatInt(time.Now().UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(robot.secret))
	_, _ = io.WriteString(mac, timestamp+"\n"+robot.secret)
	query := req.URL.Query()
	query.Set("timestamp", timestamp)
	query.Set("sign", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return errors.New("网络请求失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP 状态码 %d", resp.StatusCode)
	}
	const maxResponse = 4 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return errors.New("读取响应失败")
	}
	if len(data) > maxResponse {
		return errors.New("响应过大")
	}
	var result struct {
		ErrCode *int `json:"errcode"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return errors.New("响应 JSON 无效")
	}
	if result.ErrCode == nil {
		return errors.New("响应缺少 errcode")
	}
	if *result.ErrCode != 0 {
		return fmt.Errorf("钉钉 errcode %d", *result.ErrCode)
	}
	return nil
}
