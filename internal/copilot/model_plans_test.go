package copilot

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaModelTiers(t *testing.T) {
	for raw, want := range map[string]string{
		`{"copilot_plan":"free"}`:           "free",
		`{"copilot_plan":"individual"}`:     "pro",
		`{"copilot_plan":"individual_pro"}`: "pro_plus",
		`{"copilot_plan":"individual_max","access_type_sku":"free_github_star_quota"}`: "max",
		`{"copilot_plan":"business"}`:                                              "business",
		`{"copilot_plan":"enterprise"}`:                                            "enterprise",
		`{"copilot_plan":"individual_edu"}`:                                        "edu",
		`{"copilot_plan":"individual","access_type_sku":"free_educational_quota"}`: "edu",
		`{"copilot_plan":"individual","access_type_sku":"free_limited_copilot"}`:   "free",
		`{"copilot_plan":"future_plan"}`:                                           "",
		`{"copilot_plan":"individual","can_signup_for_limited":true}`:              "",
	} {
		fields, err := decodeQuota([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := fields.entitlement().plan().tier; got != want {
			t.Errorf("%s 对应的模型套餐为 %q，预期 %q", raw, got, want)
		}
	}
}

func TestModelPlanRestrictions(t *testing.T) {
	up := newModelsUpstream(t)
	quotas := newMgmtUpstream(t)
	var policies atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/copilot_internal/user":
			quotas.serve(w, r)
		case strings.HasSuffix(r.URL.Path, "/policy"):
			policies.Add(1)
			testJSON(w, struct{}{})
		default:
			up.serve(w, r)
		}
	})
	config := PoolConfig{APIKey: testAPIKey, Client: client, CacheDir: t.TempDir()}
	accounts := []PoolAccount{priorityAccount("alice", 10), priorityAccount("bob", 0)}
	openPool := func() *Pool {
		p, err := NewManagedPool(config, accounts)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, a := range accounts {
		up.setModels(a.User, modelEntry("base", "Base"),
			`{"id":"premium","capabilities":{"type":"chat"},"model_picker_enabled":true,"policy":{"state":"enabled"},"billing":{"restricted_to":["pro_plus","business"]}}`,
			`{"id":"hidden","capabilities":{"type":"chat"},"billing":{"restricted_to":["pro_plus"]}}`,
			`{"id":"terms","capabilities":{"type":"chat"},"model_picker_enabled":true,"policy":{"state":"unconfigured","terms":"Accept"},"billing":{"restricted_to":["pro_plus"]}}`)
	}
	p := openPool()
	warmModels(t, p)
	// 还没有套餐信息，列表保持可见。
	assertIDs(t, modelsGet(t, p, "/v1/models").ids(), []string{"base", "premium", "terms"})
	refresh := func(user, raw string) {
		t.Helper()
		quotas.setQuotaBody("oauth-"+user, raw)
		if err := p.findAccount(user).refresh(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	refresh("alice", `{"copilot_plan":"individual","access_type_sku":"free_educational_quota"}`)
	refresh("bob", `{"copilot_plan":"individual_pro"}`)
	refresh("alice", `{"copilot_plan":"individual"}`)
	if tier := p.findAccount("alice").service.modelTier.Load(); tier != "edu" {
		t.Fatalf("刷新缺少 SKU 后的模型套餐为 %q，预期 edu", tier)
	}
	assertIDs(t, modelsGet(t, p, "/models").ids(), []string{"base"})
	for _, id := range []string{"premium", "hidden", "terms"} {
		expectAvailability(t, p.findAccount("alice").service, "学生套餐", id, false, true)
		expectAvailability(t, p.findAccount("bob").service, "Pro+", id, true, true)
	}
	if w := modelsChat(p, "premium", ""); w.Code != http.StatusOK {
		t.Fatalf("请求 premium 返回 %d %s", w.Code, w.Body)
	}
	modelsServed(t, up, "bob")
	alice := p.findAccount("alice").service
	for _, id := range []string{"terms", "hidden"} {
		w := testRequest(alice, http.MethodPost, "/v1/chat/completions", endpointTestBody("/v1/chat/completions", id))
		if w.Code != http.StatusBadRequest || policies.Load() != 0 {
			t.Fatalf("套餐不符时请求 %s 返回 %d，接受条款 %d 次", id, w.Code, policies.Load())
		}
	}
	modelsServed(t, up, "bob")
	refresh("alice", `{"copilot_plan":"individual_pro","access_type_sku":"monthly_subscriber_quota"}`)
	assertIDs(t, modelsGet(t, p, "/v1/models").ids(), []string{"base", "premium", "terms"})
	if w := modelsChat(p, "hidden", ""); w.Code != http.StatusOK {
		t.Fatalf("升级套餐后请求 hidden 返回 %d %s", w.Code, w.Body)
	}
	modelsServed(t, up, "bob", "alice")
	refresh("alice", `{"copilot_plan":"future_plan"}`)
	assertIDs(t, modelsGet(t, p, "/models").ids(), []string{"base", "premium", "terms"})
	refresh("alice", `{"copilot_plan":"individual"}`)
	refresh("alice", `{"can_signup_for_limited":true}`)
	assertIDs(t, modelsGet(t, p, "/models").ids(), []string{"base", "premium", "terms"})
	refresh("alice", `{"can_signup_for_limited":false}`)
	refresh("alice", `{"quota_snapshots":{}}`)
	quotas.failQuota("oauth-alice", http.StatusServiceUnavailable, "unavailable")
	if err := p.findAccount("alice").refresh(t.Context(), true); err == nil {
		t.Fatal("预期额度刷新失败")
	}
	assertIDs(t, modelsGet(t, p, "/models").ids(), []string{"base"})
	p = openPool()
	if w := modelsChat(p, "premium", ""); w.Code != http.StatusOK {
		t.Fatalf("重启后首个生成请求返回 %d %s", w.Code, w.Body)
	}
	modelsServed(t, up, "bob", "alice", "bob")
	assertIDs(t, modelsGet(t, p, "/v1/models").ids(), []string{"base"})
	expectAvailability(t, p.findAccount("alice").service, "重启", "hidden", false, true)
	if up.modelsCalls("alice") != 1 || up.modelsCalls("bob") != 1 {
		t.Fatalf("套餐刷新和重启后再次请求了模型列表：alice=%d bob=%d", up.modelsCalls("alice"), up.modelsCalls("bob"))
	}
	// 旧缓存仅保留了可见条目的原始 billing 元数据。
	path, cache := policyModelsCacheFile(t, p.findAccount("alice").service)
	delete(cache, "restricted_to")
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// 旧版 quota.json 只存展示用的订阅名。
	oldQuota := quotaTestParse(t, `{"copilot_plan":"individual"}`)
	if err := p.findAccount("alice").service.writeCache("quota", quotaFile{Quota: &oldQuota}); err != nil {
		t.Fatal(err)
	}
	p = openPool()
	assertIDs(t, modelsGet(t, p, "/v1/models").ids(), []string{"base"})
	expectAvailability(t, p.findAccount("alice").service, "旧缓存", "premium", false, true)
	if up.modelsCalls("alice") != 1 {
		t.Fatalf("读取有效旧缓存访问了上游 %d 次", up.modelsCalls("alice"))
	}
	if w := modelsChat(p, "hidden", ""); w.Code != http.StatusOK {
		t.Fatalf("补取旧隐藏条目后请求返回 %d %s", w.Code, w.Body)
	}
	modelsServed(t, up, "bob", "alice", "bob", "bob")
	if up.modelsCalls("alice") != 2 {
		t.Fatalf("首次指定旧版隐藏模型后的列表请求数为 %d，预期 2", up.modelsCalls("alice"))
	}
	standalone := testService(t, p.findAccount("alice").service.config)
	if w := testRequest(standalone, http.MethodPost, "/v1/chat/completions", endpointTestBody("/v1/chat/completions", "premium")); w.Code != http.StatusBadRequest {
		t.Fatalf("从相同缓存启动单账号服务后，受限模型返回 %d", w.Code)
	}
}

// 旧缓存只有展示名，individual 可能是免费或教育账号。付费套餐明确更新后应立即切换窗口。
func TestLegacyQuotaPlanPartialRefresh(t *testing.T) {
	const snapshots = `"quota_snapshots":{"chat":{"unlimited":false,"percent_remaining":80},"premium_interactions":{"unlimited":false,"percent_remaining":0}}`
	for _, tc := range []struct{ name, window string }{{"Copilot Free", "chat"}, {"Copilot Student", "premium_requests"}} {
		t.Run(tc.name, func(t *testing.T) {
			up := newMgmtUpstream(t)
			f := newPersistFixture(t, up, "alice")
			s := f.start(t).findAccount("alice").service
			if err := s.writeCache("quota", quotaFile{Quota: &Quota{Subscription: &QuotaSubscription{Plan: tc.name}}}); err != nil {
				t.Fatal(err)
			}
			a := f.start(t).findAccount("alice")
			refresh := func(plan string) *Quota {
				t.Helper()
				up.setQuotaBody("oauth-alice", `{"copilot_plan":"`+plan+`",`+snapshots+`}`)
				if err := a.refresh(t.Context(), true); err != nil {
					t.Fatal(err)
				}
				q, _ := a.quota.snapshot()
				return q
			}
			q := refresh("individual")
			if q.Subscription.Plan != tc.name {
				t.Fatalf("部分刷新后套餐为 %s，预期 %s", q.Subscription.Plan, tc.name)
			}
			bucket := quotaTestBucket(t, *q, tc.window)
			if tc.window == "chat" {
				if bucket.RemainingFraction != 0.8 || !a.usable(time.Now()) {
					t.Fatalf("免费账号聊天窗口剩余 %v，账号可用 %v", bucket.RemainingFraction, a.usable(time.Now()))
				}
				headers := http.Header{}
				headers.Set(quotaHeaderChat, "rem=70")
				headers.Set(quotaHeaderPremiumModels, "rem=0")
				a.applyQuotaHeaders(headers)
				q, _ = a.quota.snapshot()
				if got := quotaTestBucket(t, *q, "chat").RemainingFraction; got != 0.7 {
					t.Fatalf("免费账号响应头合并后剩余 %v，预期 0.7", got)
				}
			}
			if q = refresh("individual_pro"); q.Subscription.Plan != "Copilot Pro+" {
				t.Fatalf("明确升级后的套餐为 %s", q.Subscription.Plan)
			}
		})
	}
}

func TestConcurrentQuotaPlanRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, tier string
		upstream, wantStatus      int
	}{
		{"downgrade", `{"copilot_plan":"individual_pro"}`, `{"copilot_plan":"individual"}`, "pro", 200, 200},
		{"partial_sku", `{"copilot_plan":"individual","access_type_sku":"free_educational_quota"}`, `{"copilot_plan":"individual"}`, "edu", 200, 200},
		{"failed_without_quota", "unavailable", "unavailable", "", 503, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				client := syncClient(func(w http.ResponseWriter, r *http.Request) {
					body := tc.second
					if calls.Add(1) == 1 {
						close(started)
						<-release
						body = tc.first
					}
					w.WriteHeader(tc.upstream)
					io.WriteString(w, body)
				})
				config := PoolConfig{Client: client, APIKey: testAPIKey, ManagementKey: mgmtKey, CacheDir: t.TempDir(), CredentialsDir: t.TempDir()}
				p, err := NewManagedPool(config, []PoolAccount{priorityAccount("alice", 0)})
				if err != nil {
					t.Fatal(err)
				}
				codes := make(chan int, 2)
				refresh := func() {
					codes <- mgmtCall(p, "POST", "/v0/management/quota/refresh", `{"id":"alice"}`, mgmtKey).Code
				}
				go refresh()
				<-started
				go refresh()
				synctest.Wait()
				close(release)
				for range 2 {
					if code := <-codes; code != tc.wantStatus {
						t.Errorf("并发强制刷新返回 %d，预期 %d", code, tc.wantStatus)
					}
				}
				if got := calls.Load(); got != 2 {
					t.Errorf("上游额度请求数为 %d，预期 2", got)
				}
				if got := testService(t, p.findAccount("alice").service.config).modelTier.Load(); got != tc.tier {
					t.Errorf("重启后套餐为 %q，预期 %q", got, tc.tier)
				}
			})
		})
	}
}

func TestModelPlanDowngradeDuringSessionSelection(t *testing.T) {
	up := newModelsUpstream(t)
	quotas := newMgmtUpstream(t)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/copilot_internal/") {
			quotas.serve(w, r)
			return
		}
		up.serve(w, r)
	})
	p := newPriorityPool(t, client, priorityAccount("alice", 10), priorityAccount("bob", 0))
	for _, a := range p.accountsSnapshot() {
		up.setModels(a.id, `{"id":"premium","capabilities":{"type":"chat"},"model_picker_enabled":true,"billing":{"restricted_to":["pro_plus"]}}`)
		quotas.setQuotaBody(a.service.config.Token, `{"copilot_plan":"individual_pro"}`)
		if err := a.refresh(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	warmModels(t, p)
	alice := p.findAccount("alice")
	if err := alice.service.forgetSession(func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	hold := quotas.holdSessions("oauth-alice")
	done := make(chan int, 1)
	go func() { done <- modelsChat(p, "premium", "").Code }()
	reviewAwait(t, hold.started, "Alice 开始交换 session")
	quotas.setQuotaBody("oauth-alice", `{"copilot_plan":"individual"}`)
	if err := alice.refresh(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	hold.free()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("Alice 在等待 session 时降级，生成请求返回 %d", code)
	}
	modelsServed(t, up, "bob")
}

func TestVerifiedStudentImportRejectsRestrictedTerms(t *testing.T) {
	up := newModelsUpstream(t)
	up.setModels("alice", `{"id":"terms","capabilities":{"type":"chat"},"model_picker_enabled":true,"policy":{"state":"unconfigured","terms":"Accept"},"billing":{"restricted_to":["pro_plus"]}}`)
	var reads, policies atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			io.WriteString(w, `{"login":"alice"}`)
		case "/copilot_internal/user":
			if reads.Add(1) == 1 {
				io.WriteString(w, `{"copilot_plan":"individual","access_type_sku":"free_educational_quota"}`)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/models/terms/policy":
			policies.Add(1)
			testJSON(w, struct{}{})
		default:
			up.serve(w, r)
		}
	})
	p, err := NewManagedPool(PoolConfig{APIKey: testAPIKey, ManagementKey: mgmtKey, CacheDir: t.TempDir(), CredentialsDir: t.TempDir(), Client: client}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := mgmtCall(p, "POST", "/v0/management/accounts", `{"credential":{"oauth_token":"oauth-alice","user":"alice"}}`, mgmtKey); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body)
	}
	quotaAwaitIdle(t, p)
	if w := modelsChat(p, "terms", ""); w.Code != http.StatusBadRequest || policies.Load() != 0 {
		t.Fatalf("导入后请求受限模型返回 %d，条款请求数 %d", w.Code, policies.Load())
	}
	modelsServed(t, up)
}
