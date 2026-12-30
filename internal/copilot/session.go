package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

var editorHeaders = map[string]string{
	"Editor-Version": "vscode/1.140.0", "Editor-Plugin-Version": "copilot-chat/0.68.0",
	"Copilot-Integration-Id": "vscode-chat", "User-Agent": "GitHubCopilotChat/0.68.0",
}

// chatAPIVersion 是发往 Copilot API（session 返回的 API 主机）除 GET /models 外所有请求的 X-GitHub-Api-Version，沿用 magpie。
const chatAPIVersion = "2026-01-09"

// modelsAPIVersion 只用于 GET /models：Copilot Chat 0.68（@vscode/copilot-api 0.5.2）对 /models 发送此版本。
// 在 2026-01-09 下，有长上下文档的模型只列出默认档的 max_prompt_tokens（claude-opus-5.5 为 200000）；
// 从 2026-06-01 起列出完整窗口（1000000），并在 billing.token_prices 中给出 default 与 long_context 两档。
// 本项目原样透传模型元数据，客户端由此看到完整窗口（对应 magpie 767029501）。
const modelsAPIVersion = "2026-08-01"

type session struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	Endpoints struct {
		API string `json:"api"`
	} `json:"endpoints"`
	API string
}

type cachedSession struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
	API       string `json:"api"`
}

func (session session) setHeaders(header http.Header) {
	header.Set("Authorization", "Bearer "+session.Token)
	header.Set("X-GitHub-Api-Version", chatAPIVersion)
	for key, value := range editorHeaders {
		header.Set(key, value)
	}
}

func (s *Service) githubRequest(ctx context.Context, path string, editor bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubBase(s.config.Host)+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+s.config.Token)
	req.Header.Set("Accept", "application/json")
	if editor {
		for key, value := range editorHeaders {
			req.Header.Set(key, value)
		}
	}
	return s.doAPI(ctx, req)
}

func (s *Service) getSession(ctx context.Context) (session, error) {
	if err := s.sessionMu.lock(ctx); err != nil {
		return session{}, err
	}
	defer s.sessionMu.unlock()
	if s.session.Token != "" && time.Until(time.Unix(s.session.ExpiresAt, 0)) > 2*time.Minute {
		s.log(ctx, slog.LevelDebug, "复用缓存的 Copilot session", "expires_at", s.session.ExpiresAt)
		return s.session, nil
	}
	if cached, ok := s.loadCachedSession(ctx); ok {
		s.session = cached
		s.addSecret(cached.Token)
		s.log(ctx, slog.LevelDebug, "复用磁盘中的 Copilot session", "expires_at", cached.ExpiresAt)
		return cached, nil
	}
	if err := s.githubBackoff.blocked(ctx); err != nil {
		return session{}, err
	}
	s.log(ctx, slog.LevelDebug, "开始通过 OAuth 获取 Copilot session")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := s.githubRequest(ctx, "/copilot_internal/v2/token", true)
	if err != nil {
		return session{}, errors.New("Copilot 登录请求失败: " + err.Error())
	}
	defer res.Body.Close()
	data, err := readLimited(res.Body, maxMetadataBody)
	if res.StatusCode != http.StatusOK {
		if err == nil {
			if denial := s.githubBackoff.noteDenial(ctx, res, data); denial != nil {
				return session{}, denial
			}
		}
		// 错误状态按上游状态码计数，即使正文读取失败（此时 data 可能不完整，但状态码可靠）。
		return session{}, &upstreamError{res.StatusCode, data, res.Header}
	}
	if err != nil {
		return session{}, err
	}
	var fresh session
	if json.Unmarshal(data, &fresh) != nil {
		return session{}, errors.New("Copilot 返回了无效的 session JSON")
	}
	if fresh.Token == "" || fresh.ExpiresAt <= time.Now().Unix() {
		return session{}, errors.New("Copilot session 缺少 token 或已过期")
	}
	fresh.API, err = validateAPI(fresh.Endpoints.API, s.config.Host)
	if err != nil {
		return session{}, err
	}
	s.session = fresh
	s.addSecret(fresh.Token)
	cache := cachedSession{Token: fresh.Token, ExpiresAt: fresh.ExpiresAt, API: fresh.API}
	if err := s.writeCacheUnlessCooling("session", cache); err != nil {
		s.log(ctx, slog.LevelWarn, "写入磁盘 session 缓存失败", "error", s.redactString(err.Error()))
	}
	s.log(ctx, slog.LevelDebug, "Copilot session 获取成功", "expires_at", fresh.ExpiresAt, "api_host", fresh.API)
	return fresh, nil
}

// forgetSession 清空账号的 session 缓存（内存与磁盘），用于进入冷却时。
// 等待正在进行的 session 获取结束后再检查：仅当 still() 仍为真（账号仍处于本次冷却）时才清空，已解除则跳过（见 settleCooldown）。
func (s *Service) forgetSession(still func() bool) error {
	_ = s.sessionMu.lock(context.Background()) // Background 不会被取消，lock 只会阻塞直到获取结束
	defer s.sessionMu.unlock()
	if !still() {
		return nil
	}
	s.session = session{}
	return s.removeCacheFile("session")
}

func (s *Service) loadCachedSession(ctx context.Context) (session, bool) {
	path := s.cacheFile("session")
	if path == "" {
		return session{}, false
	}
	var cached cachedSession
	if err := readCacheFile(path, &cached); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log(ctx, slog.LevelWarn, "读取磁盘 session 缓存失败", "error", s.redactString(err.Error()))
		}
		return session{}, false
	}
	if cached.Token == "" || time.Until(time.Unix(cached.ExpiresAt, 0)) <= 2*time.Minute {
		return session{}, false
	}
	api, err := validateAPI(cached.API, s.config.Host)
	if err != nil {
		s.log(ctx, slog.LevelWarn, "磁盘 session 缓存包含无效 API 地址", "error", s.redactString(err.Error()))
		return session{}, false
	}
	return session{Token: cached.Token, ExpiresAt: cached.ExpiresAt, API: api}, true
}
