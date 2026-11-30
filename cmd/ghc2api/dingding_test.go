package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ghc2api/internal/copilot"
)

const (
	dingRobot      = "dingding-robot"
	dingUsers      = "dingding-user-ghcs"
	dingSecret     = "TEST_SECRET_SYNTHETIC"
	dingToken      = "TEST_ACCESS_TOKEN_SYNTHETIC"
	dingPhone      = "13900000001"
	dingOtherPhone = "13900000002"
	dingWebhook    = "https://robot.invalid/send?access_token=" + dingToken + "&keep=a%2Bb"
	dingRobotYAML  = dingRobot + ": {webhook: '" + dingWebhook + "', secret: " + dingSecret + "}\n"
)

func TestDingDingConfigValidation(t *testing.T) {
	f, path, _ := newCfgFile(t, cfgBase)
	for _, tc := range []struct{ name, yaml, field string }{
		{"全空", dingRobot + ": {webhook: '', secret: ''}", ""},
		{"预配账号", dingRobotYAML + dingUsers + ": {'" + dingPhone + "': [' Alice ', mona-cat_octo]}", ""},
		{"国家区号号码", dingRobotYAML + dingUsers + ": {'+86-" + dingPhone + "': [alice]}", ""},
		{"缺少密钥", dingRobot + ": {webhook: '" + dingWebhook + "'}", "secret"},
		{"缺少地址", dingRobot + ": {secret: " + dingSecret + "}", "webhook"},
		{"非HTTPS", strings.Replace(dingRobotYAML, "https:", "http:", 1), "webhook"},
		{"相对地址", strings.Replace(dingRobotYAML, "https://robot.invalid", "", 1), "webhook"},
		{"机器人节点类型", dingRobot + ": " + dingSecret, dingRobot},
		{"密钥类型", strings.Replace(dingRobotYAML, "secret: "+dingSecret, "secret: ["+dingSecret+"]", 1), dingRobot},
		{"数字密钥", strings.Replace(dingRobotYAML, dingSecret, "321987654", 1), dingRobot},
		{"数字账号", dingUsers + ": {'" + dingPhone + "': [321987654]}", dingUsers},
		{"地址类型", strings.Replace(dingRobotYAML, "'"+dingWebhook+"'", "['"+dingWebhook+"']", 1), dingRobot},
		{"重复密钥字段", strings.Replace(dingRobotYAML, "secret: "+dingSecret, "secret: "+dingSecret+", secret: "+dingSecret, 1), dingRobot},
		{"映射节点类型", dingUsers + ": '" + dingPhone + "'", dingUsers},
		{"账号列表类型", dingUsers + ": {'" + dingPhone + "': '" + dingSecret + "'}", dingUsers},
		{"列表元素类型", dingUsers + ": {'" + dingPhone + "': [[" + dingSecret + "]]}", dingUsers},
		{"非法账号", dingUsers + ": {'" + dingPhone + "': ['alice/bob']}", dingUsers},
		{"重复号码", dingUsers + ": {'" + dingPhone + "': [alice], '" + dingPhone + "': [bob]}", dingUsers},
		{"多个分隔符", dingUsers + ": {'+86-132-11112222': [alice]}", dingUsers},
		{"缺少加号", dingUsers + ": {'86-" + dingPhone + "': [alice]}", dingUsers},
		{"空国家区号", dingUsers + ": {'+-13211112222': [alice]}", dingUsers},
		{"空本地号码", dingUsers + ": {'+86-': [alice]}", dingUsers},
		{"账号归属歧义", dingUsers + ": {'" + dingPhone + "': [alice], '" + dingOtherPhone + "': [' ALICE ']}", dingUsers},
		{"其他字段仍严格校验", dingRobotYAML + "unknown_dingding_test_field: true", "unknown_dingding_test_field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := cfgBase + tc.yaml + "\n"
			_, err := parseConfig(path, []byte(content))
			got := f.Validate(content)
			if tc.field == "" {
				if err != nil || !got.Valid {
					t.Fatalf("配置应有效，解析错误=%v，校验=%+v", err, got)
				}
				return
			}
			if err == nil || got.Valid {
				t.Fatalf("配置应被拒绝，解析错误=%v，校验=%+v", err, got)
			}
			for _, diagnostic := range []string{err.Error(), got.Error} {
				if !strings.Contains(diagnostic, tc.field) {
					t.Errorf("配置错误缺少字段 %q：%q", tc.field, diagnostic)
				}
				for _, sensitive := range []string{dingSecret, dingToken, dingPhone, dingOtherPhone, "321987654"} {
					if strings.Contains(diagnostic, sensitive) {
						t.Error("配置错误泄露了合成敏感值")
					}
				}
			}
		})
	}
}

func TestDingDingRestartRequired(t *testing.T) {
	mapping := dingUsers + ": {'" + dingPhone + "': [alice, bob], '" + dingOtherPhone + "': [carol]}\n"
	f, path, _ := newCfgFile(t, cfgBase+dingRobotYAML+mapping)
	for _, tc := range []struct {
		name, yaml string
		want       []string
	}{
		{"等价映射", dingRobotYAML + dingUsers + ": {'" + dingOtherPhone + "': [CAROL], '" + dingPhone + "': [' Bob ', ALICE]}\n", nil},
		{"更换负责人", dingRobotYAML + strings.Replace(mapping, "[carol]", "[dan]", 1), []string{dingUsers}},
		{"更换密钥", strings.Replace(dingRobotYAML, dingSecret, "TEST_NEW_SECRET", 1) + mapping, []string{dingRobot}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := cfgBase + tc.yaml
			got := f.Validate(content)
			if !got.Valid || !slices.Equal(got.RestartRequired, tc.want) {
				t.Errorf("配置校验 = %+v，期望重启字段 %v", got, tc.want)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := f.Load()
			if err != nil || !slices.Equal(snapshot.RestartRequired, tc.want) {
				t.Errorf("磁盘配置重启字段 = %v，错误 = %v，期望 %v", snapshot.RestartRequired, err, tc.want)
			}
		})
	}
}

type dingTransport func(*http.Request) (*http.Response, error)

func (f dingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const dingQuota = `{"copilot_plan":"individual","quota_reset_date":"2099-01-01","quota_snapshots":{"premium_interactions":{"percent_remaining":70,"overage_permitted":true,"overage_count":25,"overage_entitlement":100}}}`

func dingPool(t *testing.T, yaml, user string, logger *slog.Logger, robot dingTransport, endpoint string, failure dingTransport) (*copilot.Pool, copilot.PoolConfig, []copilot.PoolAccount) {
	t.Helper()
	cfg, err := parseConfig(filepath.Join(t.TempDir(), "config.yaml"), []byte(cfgBase+yaml))
	if err != nil {
		t.Fatal(err)
	}
	config := cfg.poolConfigWithRobotTransport(logger, robot)
	const token = "test-ding-oauth"
	github := &roundTripGitHub{token: token}
	config.Client = &http.Client{Transport: dingTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == endpoint && failure != nil {
			return failure(r)
		}
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			body := `{"token":"test-session","expires_at":` + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) + `}`
			return shutdownResponse(r, http.StatusOK, body), nil
		case "/copilot_internal/user":
			return shutdownResponse(r, http.StatusOK, dingQuota), nil
		case "/models":
			return shutdownResponse(r, http.StatusOK, `{"data":[{"id":"gpt-4o","capabilities":{"type":"chat"}}]}`), nil
		case "/chat/completions":
			return shutdownResponse(r, http.StatusPaymentRequired, `{"message":"upstream 402"}`), nil
		default:
			return github.RoundTrip(r)
		}
	})}
	var accounts []copilot.PoolAccount
	if user != "" {
		accounts = []copilot.PoolAccount{{Token: token, User: user}}
	}
	pool := dingStartPool(t, config, accounts)
	if user == "" {
		roundTripAwaitQuotaFile(t, config.CacheDir)
		w := dingRequest(pool, http.MethodPost, "/v0/management/accounts",
			roundTripAuth(t, pool), `{"credential":{"oauth_token":"`+token+`"}}`)
		if w.Code != http.StatusOK {
			t.Fatalf("导入账号 HTTP %d：%s", w.Code, w.Body)
		}
	}
	auth := roundTripAuth(t, pool)
	if user == "" {
		user = roundTripLogin
	}
	w := dingRequest(pool, http.MethodPost, "/v0/management/quota/refresh", auth, `{"id":"`+user+`"}`)
	var view struct {
		Quota copilot.Quota
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil ||
		!slices.ContainsFunc(view.Quota.Groups, func(group copilot.QuotaGroup) bool {
			return slices.ContainsFunc(group.Buckets, func(bucket copilot.QuotaBucket) bool {
				return bucket.Window == "additional_budget" && bucket.RemainingFraction == 0.75
			})
		}) {
		t.Fatalf("准备仍有 75%% 额外预算的账号失败，HTTP %d：%s", w.Code, w.Body)
	}
	return pool, config, accounts
}

func dingStartPool(t *testing.T, cfg copilot.PoolConfig, accounts []copilot.PoolAccount) *copilot.Pool {
	t.Helper()
	p, err := copilot.NewManagedPool(cfg, accounts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !p.WaitCooldownEffectsTimeout(5 * time.Second) {
			t.Error("冷却副作用未结束")
		}
	})
	return p
}

func dingWait(t *testing.T, p *copilot.Pool) {
	t.Helper()
	if !p.WaitCooldownEffectsTimeout(5 * time.Second) {
		t.Fatal("等待冷却副作用超时")
	}
}

func dingRequest(pool *copilot.Pool, method, path, auth, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", auth)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	pool.Handler().ServeHTTP(w, r)
	return w
}

func dingChat(pool *copilot.Pool) *httptest.ResponseRecorder {
	return dingChatContext(context.Background(), pool)
}

func dingChatContext(ctx context.Context, pool *copilot.Pool) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+validAPIKey)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	pool.Handler().ServeHTTP(w, req)
	return w
}

func dingCheckMessage(t *testing.T, r *http.Request, body []byte, user, phone string, started time.Time) {
	t.Helper()
	q := r.URL.Query()
	stamp := q.Get("timestamp")
	ms, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || ms < started.UnixMilli() || ms > time.Now().UnixMilli() {
		t.Errorf("签名 timestamp 不是本次发送的毫秒时间")
	}
	mac := hmac.New(sha256.New, []byte(dingSecret))
	_, _ = io.WriteString(mac, stamp+"\n"+dingSecret)
	if q.Get("sign") != base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
		t.Error("请求签名不匹配")
	}
	if r.Method != http.MethodPost || r.URL.Scheme != "https" || r.URL.Host != "robot.invalid" ||
		r.URL.Path != "/send" || q.Get("access_token") != dingToken || q.Get("keep") != "a+b" ||
		!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		t.Error("机器人请求的方法、地址、原查询或内容类型不符合契约")
	}
	var message struct {
		Type string                   `json:"msgtype"`
		Text struct{ Content string } `json:"text"`
		At   struct {
			Mobiles []string `json:"atMobiles"`
			All     *bool    `json:"isAtAll"`
		} `json:"at"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		t.Fatal(err)
	}
	wantText := "账号 " + user + " 收到上游 402 并进入冷却。@" + phone + " 请点一下确认支付 https://github.com/settings/billing/ai_usage"
	if message.Type != "text" || message.Text.Content != wantText {
		t.Error("402 通知正文或支付确认链接不符合预期")
	}
	if !slices.Equal(message.At.Mobiles, []string{phone}) || message.At.All == nil || *message.At.All {
		t.Error("402 通知应仅 @ 对应手机号")
	}
}

const dingMapping = dingUsers + ": {'" + dingPhone + "': [' ALICE ', " + roundTripLogin + "], '" + dingOtherPhone + "': [bob]}\n"

func TestDingDingAccountRouting(t *testing.T) {
	const configured = dingRobotYAML + dingMapping
	const chat, session, models = "/chat/completions", "/copilot_internal/v2/token", "/models"
	for _, tc := range []struct {
		name, user, yaml, endpoint, phone string
		status                            int
	}{
		{"旧配置启动账号", "alice", "", chat, "", http.StatusPaymentRequired},
		{"旧配置导入账号", "", "", chat, "", http.StatusPaymentRequired},
		{"启动账号生成失败", "alice", configured, chat, dingPhone, http.StatusPaymentRequired},
		{"国家区号号码通知", "alice", strings.Replace(configured, dingPhone, "+86-"+dingPhone, 1), chat, "+86-" + dingPhone, http.StatusPaymentRequired},
		{"管理导入同一负责人", "", configured, chat, dingPhone, http.StatusPaymentRequired},
		{"会话交换失败", "bob", configured, session, dingOtherPhone, http.StatusPaymentRequired},
		{"模型列表失败", "bob", configured, models, dingOtherPhone, http.StatusPaymentRequired},
		{"非402冷却", "bob", configured, models, "", http.StatusUnauthorized},
		{"无映射账号", "unmapped", configured, chat, "", http.StatusPaymentRequired},
		{"禁用机器人", "alice", dingRobot + ": {webhook: '', secret: ''}\n" + dingMapping, chat, "", http.StatusPaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type delivery struct {
				request *http.Request
				body    []byte
				err     error
			}
			sent := make(chan delivery, 1)
			var attempts, failures atomic.Int32
			robot := dingTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				attempts.Add(1)
				body, err := io.ReadAll(r.Body)
				select {
				case sent <- delivery{r, body, err}:
				default:
				}
				return shutdownResponse(r, http.StatusOK, `{"errcode":0}`), nil
			})
			const upstreamBody = `{"message":"synthetic upstream failure"}`
			p, _, _ := dingPool(t, tc.yaml, tc.user, slog.New(slog.NewTextHandler(io.Discard, nil)),
				robot, tc.endpoint, func(r *http.Request) (*http.Response, error) {
					failures.Add(1)
					return shutdownResponse(r, tc.status, upstreamBody), nil
				})
			dingWait(t, p)
			if attempts.Load() != 0 || failures.Load() != 0 {
				t.Fatal("准备账号期间发生了投递或命中了故障端点")
			}
			before := time.Now()
			var w *httptest.ResponseRecorder
			if tc.endpoint == chat {
				w = dingChat(p)
			} else {
				w = dingRequest(p, http.MethodGet, "/v1/models", "Bearer "+validAPIKey, "")
			}
			if w.Code != tc.status || w.Body.String() != upstreamBody || failures.Load() != 1 {
				t.Fatalf("上游 %s 应失败一次并透传 HTTP %d，实际命中 %d 次，HTTP %d：%s",
					tc.endpoint, tc.status, failures.Load(), w.Code, w.Body)
			}
			dingWait(t, p)
			if tc.status == http.StatusUnauthorized {
				// 冷却中的唯一账号无法再处理模型请求。
				w = dingRequest(p, http.MethodGet, "/v1/models", "Bearer "+validAPIKey, "")
				if w.Code != http.StatusServiceUnavailable || failures.Load() != 1 {
					t.Fatalf("401 后账号应进入冷却，HTTP %d，上游失败次数 %d", w.Code, failures.Load())
				}
				dingWait(t, p)
			}
			if tc.phone == "" {
				if n := attempts.Load(); n != 0 {
					t.Errorf("不应发送通知，实际尝试 %d 次", n)
				}
				return
			}
			if n := attempts.Load(); n != 1 {
				t.Fatalf("应发送一次通知，实际尝试 %d 次", n)
			}
			got := <-sent
			if got.err != nil {
				t.Fatal(got.err)
			}
			user := tc.user
			if user == "" {
				user = roundTripLogin
			}
			dingCheckMessage(t, got.request, got.body, user, tc.phone, before)
		})
	}
}

func TestDingDingCooldownDeliveryDoesNotBlock(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var attempts atomic.Int32
	robot := dingTransport(func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return shutdownResponse(r, http.StatusOK, `{"errcode":0}`), nil
	})
	// 两个请求均先选中该账号，再放行各自的上游 402。
	upstream := make(chan struct{}, 2)
	reply := make(chan struct{})
	releaseReplies := sync.OnceFunc(func() { close(reply) })
	var calls atomic.Int32
	p, cfg, accounts := dingPool(t, dingRobotYAML+dingMapping, "alice", slog.New(slog.NewTextHandler(io.Discard, nil)),
		robot, "/chat/completions", func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) <= 2 {
				upstream <- struct{}{}
				<-reply
			}
			return shutdownResponse(r, http.StatusPaymentRequired, `{"message":"upstream 402"}`), nil
		})
	client := make(chan *httptest.ResponseRecorder, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var requests sync.WaitGroup
	t.Cleanup(func() {
		releaseReplies()
		unblock()
		requests.Wait()
	})
	for range 2 {
		requests.Go(func() { client <- dingChatContext(ctx, p) })
	}
	for range 2 {
		select {
		case <-upstream:
		case <-time.After(2 * time.Second):
			t.Fatal("两个请求未同时到达上游")
		}
	}
	releaseReplies()
	for range 2 {
		select {
		case w := <-client:
			if w.Code != http.StatusPaymentRequired {
				t.Fatalf("客户端 HTTP %d：%s", w.Code, w.Body)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("客户端等待了机器人的慢投递")
		}
	}
	// 客户端生命周期结束后开始等待，覆盖发送 goroutine 启动之前的登记窗口。
	cancel()
	if p.WaitCooldownEffectsTimeout(100 * time.Millisecond) {
		t.Fatal("关闭等待遗漏了已登记的慢投递")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("没有开始投递")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		files, err := filepath.Glob(filepath.Join(cfg.CacheDir, "*", "cooldown.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("慢投递阻塞了本地冷却持久化")
		}
		time.Sleep(5 * time.Millisecond)
	}
	unblock()
	dingWait(t, p)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("同轮两个上游 402 应只投递一次，共 %d 次", got)
	}
	restored := dingStartPool(t, cfg, accounts)
	if w := dingChat(restored); w.Code == http.StatusPaymentRequired || calls.Load() != 2 {
		t.Fatalf("恢复旧冷却后不应再次访问上游，HTTP %d，上游请求数 %d", w.Code, calls.Load())
	}
	dingWait(t, restored)
	if got := attempts.Load(); got != 1 {
		t.Fatalf("同轮冷却或恢复旧冷却触发了额外投递，共 %d 次", got)
	}
	w := dingRequest(restored, http.MethodPatch, "/v0/management/accounts",
		roundTripAuth(t, restored), `{"id":"alice","clear_cooldown":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("解除冷却 HTTP %d：%s", w.Code, w.Body)
	}
	if w := dingChat(restored); w.Code != http.StatusPaymentRequired {
		t.Fatalf("新一轮请求 HTTP %d：%s", w.Code, w.Body)
	}
	dingWait(t, restored)
	if got := attempts.Load(); got != 2 {
		t.Errorf("两轮冷却应各尝试一次，共 %d 次", got)
	}
}

func TestDingDingRejectedDeliveriesAreRedacted(t *testing.T) {
	const responseMarker = "SYNTHETIC_UNSAFE_RESPONSE"
	const malformedBody = `{"errcode":"SYNTHETIC_UNSAFE_MALFORMED`
	const errorMarker = "SYNTHETIC_UNSAFE_NETWORK_ERROR"
	// 大响应以空白开头、以成功 JSON 结尾，用来区分有界读取与读完整个响应后判定。
	const largeResponseSize = 2 << 20
	for _, kind := range []string{"redirect", "non-2xx", "business", "missing-errcode", "malformed", "network", "oversize"} {
		t.Run(kind, func(t *testing.T) {
			var attempts atomic.Int32
			var sign atomic.Pointer[string]
			var readBytes, remaining atomic.Int64
			robot := dingTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				attempts.Add(1)
				signature := r.URL.Query().Get("sign")
				sign.Store(&signature)
				if deadline, ok := r.Context().Deadline(); ok {
					remaining.Store(int64(time.Until(deadline)))
				}
				switch kind {
				case "redirect":
					resp := shutdownResponse(r, http.StatusTemporaryRedirect, `{"errcode":0}`)
					resp.Header.Set("Location", "https://redirect.invalid/other")
					return resp, nil
				case "non-2xx":
					return shutdownResponse(r, http.StatusBadGateway, `{"errcode":0}`), nil
				case "business":
					return shutdownResponse(r, http.StatusOK, `{"errcode":123,"errmsg":"`+responseMarker+dingPhone+dingSecret+`"}`), nil
				case "missing-errcode":
					return shutdownResponse(r, http.StatusOK, `{"errmsg":"`+responseMarker+`"}`), nil
				case "malformed":
					return shutdownResponse(r, http.StatusOK, malformedBody), nil
				case "network":
					return nil, errors.New(errorMarker + " " + r.URL.String() + " " + dingSecret + " " + dingPhone)
				default:
					resp := shutdownResponse(r, http.StatusOK, "")
					body := strings.NewReader(strings.Repeat(" ", largeResponseSize) + `{"errcode":0}`)
					resp.Body = io.NopCloser(dingReadCounter{body, &readBytes})
					return resp, nil
				}
			})
			var logs dingLog
			p, _, _ := dingPool(t, dingRobotYAML+dingMapping, "alice", slog.New(slog.NewJSONHandler(&logs, nil)), robot, "", nil)
			if w := dingChat(p); w.Code != http.StatusPaymentRequired {
				t.Fatalf("投递失败影响了客户端响应，HTTP %d", w.Code)
			}
			dingWait(t, p)
			if got := attempts.Load(); got != 1 {
				t.Fatalf("投递应只尝试一次，实际 %d 次", got)
			}
			// net/http 将 Client.Timeout 转为请求 deadline，覆盖传输及响应体读取。
			if got := time.Duration(remaining.Load()); got <= 0 || got > 5*time.Second {
				t.Errorf("机器人请求的总超时剩余时间为 %v，期望在 (0, 5s] 内", got)
			}
			if kind == "oversize" && readBytes.Load() >= largeResponseSize {
				t.Errorf("响应读取达到 %d 字节，应该提前停止", readBytes.Load())
			}
			output := logs.String()
			var reported bool
			for _, line := range strings.Split(output, "\n") {
				var record struct {
					Level string `json:"level"`
					Msg   string `json:"msg"`
				}
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					continue
				}
				msg := strings.ToLower(record.Msg)
				if (record.Level == "WARN" || record.Level == "ERROR") &&
					(strings.Contains(msg, "dingding") || strings.Contains(msg, "钉钉")) &&
					(strings.Contains(msg, "失败") || strings.Contains(msg, "fail")) {
					reported = true
				}
			}
			if !reported {
				t.Error("没有记录钉钉投递失败")
			}
			for _, value := range []string{"robot.invalid", dingSecret, dingToken, dingPhone, responseMarker, errorMarker, "SYNTHETIC_UNSAFE_MALFORMED",
				"unexpected eof", "unexpected end of json input", *sign.Load()} {
				if value != "" && strings.Contains(strings.ToLower(output), strings.ToLower(value)) {
					t.Error("投递失败日志泄露了合成敏感值")
				}
			}
		})
	}
}

type dingReadCounter struct {
	reader    io.Reader
	readBytes *atomic.Int64
}

func (r dingReadCounter) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.readBytes.Add(int64(n))
	return n, err
}

type dingLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *dingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *dingLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}
