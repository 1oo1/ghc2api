package copilot

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const syncGitHubDenial = `{"message":"Resource not accessible by integration. For more on scraping GitHub, review our Terms of Service."}`

func TestGitHubDenialIgnoresRequestEcho(t *testing.T) {
	if explicitGitHubDenial(nil, []byte(`{"message":"Denied; request_body: {\"text\":\"API rate limit exceeded\"}"}`)) {
		t.Fatal("请求回显中的限流措辞不应触发账号退避")
	}
}

func syncGitHubReply(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "90")
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, body)
}

func TestUpstreamSyncGitHubTokenBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var trades, quotas atomic.Int32
		pool, err := NewManagedPool(PoolConfig{APIKey: testAPIKey, CacheDir: t.TempDir(), SessionAffinityTTL: time.Hour, Client: syncClient(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/v2/token":
				if trades.Add(1) == 1 {
					syncGitHubReply(w, syncGitHubDenial)
				} else {
					testSession(w, "", time.Now().Add(time.Hour))
				}
			case "/copilot_internal/user":
				quotas.Add(1)
				_, _ = io.WriteString(w, quotaTestIndividualBody)
			case "/models":
				_, _ = io.WriteString(w, testModels)
			case "/chat/completions":
				_, _ = io.WriteString(w, "{}")
			default:
				t.Errorf("意外的上游端点: %s", r.URL.Path)
				w.WriteHeader(500)
			}
		})}, []PoolAccount{{User: "sync-account", Token: "sync-oauth"}})
		if err != nil {
			t.Fatal(err)
		}
		account := pool.accounts[0]
		call := func(method, path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(`{"model":"gpt-4.1","messages":[]}`))
			r.Header.Set("X-Session-Id", "sync-session")
			w := httptest.NewRecorder()
			withTestAPIKey(pool.Handler()).ServeHTTP(w, r)
			return w
		}
		checkDenial := func(w *httptest.ResponseRecorder) {
			t.Helper()
			if w.Code != 403 || w.Body.String() != syncGitHubDenial || w.Result().Header.Get("Retry-After") != "90" {
				t.Errorf("期望原始 GitHub 拒绝及响应头，得到 %d %s %v", w.Code, w.Body, w.Result().Header)
			}
		}
		checkDenial(call("POST", "/v1/chat/completions"))
		synctest.Wait()
		if quotas.Load() != 0 {
			t.Errorf("拒绝后的自动额度请求数 = %d，期望 0", quotas.Load())
		}
		time.Sleep(89 * time.Second)
		checkDenial(call("POST", "/v1/chat/completions"))
		for range 3 {
			checkDenial(call("GET", "/v1/models"))
		}
		if err := account.refresh(context.Background(), true); err != nil {
			t.Errorf("强刷额度命中退避应按额度限流处理: %v", err)
		}
		view := pool.accountView(account)
		if trades.Load() != 1 || quotas.Load() != 0 || view.CooldownUntil != nil ||
			view.Stats.Requests != 5 || view.Stats.Errors != 5 || view.Quota != nil || view.QuotaError != errQuotaRateLimited.Error() {
			t.Errorf("退避中应保留 5 次实际失败统计且不触发冷却或上游额度检查，token=%d quota=%d view=%+v", trades.Load(), quotas.Load(), view)
		}
		if _, err := os.Stat(account.service.cacheFile("quota")); !os.IsNotExist(err) {
			t.Errorf("退避期间不应创建 quota.json，stat=%v", err)
		}
		time.Sleep(2 * time.Second)
		w := call("POST", "/v1/chat/completions")
		if w.Code != 200 || trades.Load() != 2 {
			t.Errorf("Retry-After 应优先于 Reset，且命中不续期，得到 %d %s，交换 %d 次", w.Code, w.Body, trades.Load())
		}
	})
}

func TestUpstreamSyncGitHubQuotaBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var trades, quotas int
		pool, err := NewPool([]Config{{APIKey: testAPIKey, Token: "sync-oauth", CacheDir: t.TempDir(),
			QuotaRefreshInterval: 2 * time.Minute, Client: syncClient(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/copilot_internal/user":
					quotas++
					if quotas == 2 {
						syncGitHubReply(w, syncGitHubDenial)
					} else {
						_, _ = io.WriteString(w, quotaTestIndividualBody)
					}
				case "/copilot_internal/v2/token":
					trades++
					testSession(w, "", time.Now().Add(time.Hour))
				case "/models":
					_, _ = io.WriteString(w, testModels)
				default:
					t.Errorf("意外的上游端点: %s", r.URL.Path)
					w.WriteHeader(500)
				}
			})}})
		if err != nil {
			t.Fatal(err)
		}
		account := pool.accounts[0]
		refresh := func(force bool) {
			t.Helper()
			if err := account.refresh(context.Background(), force); err != nil {
				t.Fatalf("额度刷新失败: %v", err)
			}
		}
		refresh(false)
		file := account.service.cacheFile("quota")
		before, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		original := pool.accountView(account).Quota
		time.Sleep(2 * time.Minute)
		refresh(false)
		w := testRequest(account.service, "GET", "/models", "")
		if w.Code != 403 || w.Body.String() != syncGitHubDenial || trades != 0 {
			t.Errorf("额度端点应拦住 token 交换并返回原错误，得到 %d %s，交换 %d 次", w.Code, w.Body, trades)
		}
		time.Sleep(89 * time.Second)
		refresh(true)
		view := pool.accountView(account)
		after, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(before, after) || quotas != 2 || view.Quota == nil || !view.Quota.Stale ||
			original == nil || !view.Quota.ObservedAt.Equal(original.ObservedAt) {
			t.Errorf("退避中应保留旧快照并在内存标记 stale，quota 请求 %d 次，视图 %+v，文件错误 %v", quotas, view.Quota, err)
		}
		time.Sleep(2 * time.Second)
		refresh(false)
		view = pool.accountView(account)
		if quotas != 3 || view.Quota == nil || view.Quota.Stale {
			t.Errorf("退避到期后已到正常刷新时间，应立即恢复轮询，quota 请求 %d 次，视图 %+v", quotas, view.Quota)
		}
	})
}

func TestUpstreamSyncGitHubOrdinaryForbidden(t *testing.T) {
	var trades, quotas int
	service := testService(t, Config{APIKey: testAPIKey, Token: "sync-oauth", Client: syncClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			trades++
			syncGitHubReply(w, `{"message":"Resource not accessible by integration","documentation_url":"https://docs.github.com/api/rate-limit"}`)
		case "/copilot_internal/user":
			quotas++
			_, _ = io.WriteString(w, quotaTestIndividualBody)
		default:
			t.Errorf("意外的上游端点: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	})})
	for range 2 {
		if w := testRequest(service, "GET", "/models", ""); w.Code != 403 {
			t.Errorf("普通拒绝应返回 403，得到 %d %s", w.Code, w.Body)
		}
	}
	_, err := service.fetchQuota(context.Background())
	if trades != 2 || quotas != 1 || err != nil {
		t.Errorf("无明确拒绝的 403 不应共享退避，token=%d quota=%d err=%v", trades, quotas, err)
	}
}

func TestUpstreamSyncGitHubPoolFallback(t *testing.T) {
	const lastDenial = `{"message":"You have exceeded a secondary rate limit."}`
	firstTrades, lastTrades := 0, 0
	lastHealthy := true
	pool, err := NewManagedPool(PoolConfig{APIKey: testAPIKey, CacheDir: t.TempDir(), Client: syncClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			switch r.Header.Get("Authorization") {
			case "token sync-first":
				firstTrades++
				syncGitHubReply(w, syncGitHubDenial)
			case "token sync-last":
				lastTrades++
				if lastHealthy {
					// 有效期不足复用门槛，下一次请求需要重新交换。
					testSession(w, "", time.Now().Add(time.Minute))
					return
				}
				syncGitHubReply(w, lastDenial)
			default:
				t.Error("意外的账号鉴权")
				w.WriteHeader(500)
			}
		case "/copilot_internal/user":
			_, _ = io.WriteString(w, quotaTestIndividualBody)
		case "/models":
			_, _ = io.WriteString(w, testModels)
		default:
			t.Errorf("意外的上游端点: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	})}, []PoolAccount{
		{User: "first", Token: "sync-first", Priority: 1},
		{User: "last", Token: "sync-last"},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		withTestAPIKey(pool.Handler()).ServeHTTP(w, httptest.NewRequest("GET", "/v1/models", nil))
		return w
	}
	if w := call(); w.Code != 200 || firstTrades != 1 || lastTrades == 0 {
		t.Errorf("优先账号拒绝时应回退到备用账号，得到 %d %s，交换 %d/%d 次", w.Code, w.Body, firstTrades, lastTrades)
	}
	lastHealthy = false
	for range 2 {
		w := call()
		if w.Code != 403 || w.Body.String() != lastDenial || w.Result().Header.Get("Retry-After") != "90" {
			t.Errorf("全部失败应返回最后账号的原始错误，得到 %d %s", w.Code, w.Body)
		}
	}
	if firstTrades != 1 {
		t.Errorf("回退时应继续共享首个账号自己的退避，交换 %d 次", firstTrades)
	}
}
