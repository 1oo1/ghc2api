package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PoolConfig 是账号池的服务级配置，账号无关的设置都放在这里。
type PoolConfig struct {
	APIKey               string        // 客户端访问密钥，必填：去除首尾空白后不能为空
	ManagementKey        string        // 管理密钥；空表示禁用管理接口和控制台（对应路径按普通 404 处理）
	CredentialsDir       string        // 管理接口新增/删除/禁用账号时读写凭证文件的目录
	Host                 string        // 顶层 host 覆盖；非空时新增账号与设备登录都使用它
	CacheDir             string        // 缓存根目录；各账号 Service 在其下按账号哈希分子目录（测试必须指向 t.TempDir()）
	ModelsCacheTTL       time.Duration // 非正值使用默认的模型列表缓存有效期
	QuotaRefreshInterval time.Duration // 非正值使用默认的额度刷新间隔（DefaultQuotaRefreshInterval）
	SessionAffinityTTL   time.Duration // <=0 表示关闭会话亲和（不创建绑定表）
	// SessionAffinityMaxPerAccount 是每个账号的有效会话绑定数上限：新会话与故障切换时优先排除已达上限的账号，
	// 排除后没有候选时忽略上限（见 Pool.choose）。
	// <=0 表示不限制；缺省值 DefaultSessionAffinityMaxPerAccount 由 cmd 层设置。
	SessionAffinityMaxPerAccount int
	// AccountCooldown 是账号进入冷却后暂停参与选择的时长；<=0 使用 DefaultAccountCooldown（2 小时）。
	// NewPool（只接受账号配置）固定使用缺省值。冷却的触发规则见 cooldown.go。
	AccountCooldown time.Duration
	// MaxConcurrentRequests 是同时处理的生成请求数上限（命中生成接口的请求）；<=0 表示不限制。
	// 名额已满时立即返回 503，不读取请求体、不选账号；名额在请求处理结束（含流式响应结束）后释放。
	// 模型列表、健康检查与管理接口不占用名额。缺省值由 cmd 层设置（32）。
	MaxConcurrentRequests int
	LogFile               string       // 当前日志文件的完整路径，控制台据此读取日志（含滚动备份）；空表示未配置
	Client                *http.Client // 访问 GitHub/Copilot 的客户端（测试注入），新增账号与设备登录也使用它
	Logger                *slog.Logger
	// OnCooldown402 在账号因上游 402 新进入冷却后异步调用，参数为小写账号 ID，可为 nil。
	OnCooldown402 func(context.Context, string)
	// ConfigStore 提供控制台读取、校验与保存配置文件的能力（见 management_config.go）；nil 表示不提供配置接口。
	ConfigStore ConfigStore
}

// PoolAccount 是启动时载入的一个账号。
type PoolAccount struct {
	Token    string
	Host     string
	User     string // GitHub 用户名，必填（为空返回错误）
	Disabled bool
	Priority int    // 优先级，取值 MinPriority 到 MaxPriority；数值越大越优先被选择
	Proxy    string // SOCKS5 代理 URL，空表示直连，见 proxy.go
}

// poolAccount 是池内一个账号的运行时状态。id、service、routes、cooldown、cooldownSrc 与 affinity 创建后不再变化；disabled、priority 与 swrrCurrent 由 Pool.mu 保护。
type poolAccount struct {
	id          string        // 账号 ID：GitHub 用户名的小写形式；无用户名时为初始下标
	service     *Service      // 账号的 Copilot 服务
	routes      serviceRoutes // 账号的业务路由，闭包捕获 service
	disabled    bool
	priority    int // 优先级，见 PoolAccount.Priority
	swrrCurrent int // 平滑加权轮询的当前值，见 swrrPickLocked

	// cooldown 是账号固定的冷却时长，非 0 时优先；池内账号为 0，改为跟随池的当前值 cooldownSrc（见 cooldownDuration）。
	cooldown      time.Duration
	cooldownSrc   *liveDuration
	affinity      *affinityTable   // 会话绑定表，冷却时删除指向本账号的绑定；未开启亲和时为 nil
	effects       *cooldownEffects // 进入冷却的异步副作用计数，由池持有（见 Pool.WaitCooldownEffects）
	onCooldown402 func(context.Context, string)
	errs          cooldownTracker // 连续错误计数与冷却原因，见 cooldown.go

	requests atomic.Uint64 // 分发到该账号的请求数（含模型列表与生成）
	failures atomic.Uint64 // 其中响应状态 >= 400 的数量
	lastUsed atomic.Int64  // 最近一次使用的 UnixNano，0 表示从未使用

	quota *quotaCache
}

// newPoolAccount 为 Service 装配账号运行时状态，恢复冷却以及已知套餐对应的有效模型索引。
// 冷却时长（跟随池的当前值）与会话绑定表由池在 Pool.newAccount 中填入。
func newPoolAccount(service *Service, id string) *poolAccount {
	account := &poolAccount{id: id, service: service, quota: &service.quota, routes: service.routes(), cooldown: DefaultAccountCooldown, effects: new(cooldownEffects)}
	account.restoreCooldown(time.Now())
	if service.modelTier.Load() != "" && service.available(time.Now()) {
		service.restoreModels(context.Background())
	}
	// 生成请求拿到上游响应头后据此合并额度快照（见 Service.handleGeneration）；Service 与账号一一对应，创建时装配即可。
	service.onResponseHeaders = account.applyQuotaHeaders
	return account
}

// newAccount 为池创建账号运行时状态，并填入池级的冷却时长与会话绑定表。
func (p *Pool) newAccount(service *Service, id string) *poolAccount {
	account := newPoolAccount(service, id)
	account.cooldown, account.cooldownSrc = 0, &p.accountCooldown
	account.affinity = p.affinity
	account.effects = &p.effects
	account.onCooldown402 = p.config.OnCooldown402
	return account
}

// cooldownDuration 返回账号进入冷却时使用的时长：账号自带的固定值优先，其次是池的当前值（可由 ApplySettings 修改），
// 都没有（或非正）时为 DefaultAccountCooldown。
func (a *poolAccount) cooldownDuration() time.Duration {
	if a.cooldown > 0 {
		return a.cooldown
	}
	if a.cooldownSrc != nil {
		if d := a.cooldownSrc.Load(); d > 0 {
			return d
		}
	}
	return DefaultAccountCooldown
}

// Pool 在多个 GitHub 账号之间分发请求：按优先级与额度档位分出最优档，档内做平滑加权轮询选择可用账号，并负责会话亲和（含每账号绑定数上限）、账号的运行时增删、禁用与调整优先级。
type Pool struct {
	apiKey     liveString // 所有账号共用的服务访问密钥，可由 ApplySettings 修改
	logger     *slog.Logger
	config     PoolConfig     // 服务级配置，新增账号与设备登录时使用
	client     *http.Client   // 新增账号与设备登录访问 GitHub 的直连客户端；带代理时改用 clientFor 构造的客户端
	idle       serviceRoutes  // 不访问上游的路由（健康检查、重定向、404/405），不依赖任何账号
	affinity   *affinityTable // 会话绑定表；关闭时为 nil
	risk       *riskTable     // 风控记录表（见 riskblock.go），随会话亲和开启；关闭时为 nil
	gate       keyGate        // 同一会话键的选账号、取 session、绑定串行化（见 pickSession），零值可用
	management http.Handler   // 管理接口；ManagementKey 为空时为 nil
	// 以下是可由 ApplySettings 在运行中修改的设置（见 settings.go），PoolConfig 中的同名字段只是初始值。
	managementKey        liveString
	modelsCacheTTL       liveDuration
	quotaRefreshInterval liveDuration
	accountCooldown      liveDuration
	affinityMaxPerAcct   atomic.Int64 // 每账号绑定数上限，<=0 不限制
	generations          generationLimiter
	settingsMu           sync.Mutex // 串行化 ApplySettings
	configMu             sync.Mutex // 串行化配置的保存与应用（见 management_config.go）

	requestSeq atomic.Uint64

	effects cooldownEffects // 进入冷却的异步副作用，见 Pool.WaitCooldownEffects

	adminMu  sync.Mutex // 串行化账号的增删、禁用、优先级与凭证文件写入
	mu       sync.Mutex // 保护 accounts 与各账号的 disabled、priority、swrrCurrent（选择会推进轮询状态，因此 choose 也持有它）
	accounts []*poolAccount

	loginMu sync.Mutex
	logins  map[string]*deviceLogin // 设备登录状态，见 management_login.go
}

// NewPool 校验所有账号配置并创建账号池，账号顺序即加入顺序（选择只看优先级、额度与文件名，与顺序无关）。会话亲和与管理接口均关闭。
// 所有账号的服务访问密钥去除首尾空白后必须一致且非空，GitHub 账号（Host 规范化后与 Token）不能重复。
func NewPool(configs []Config) (*Pool, error) {
	if len(configs) == 0 {
		return nil, errors.New("至少需要一个 GitHub Copilot 账号")
	}
	if strings.TrimSpace(configs[0].APIKey) == "" {
		return nil, errors.New("缺少服务访问密钥 APIKey")
	}
	p := &Pool{idle: idleRoutes()}
	for i, config := range configs {
		config.APIKey = strings.TrimSpace(config.APIKey)
		if i == 0 {
			p.apiKey.Store(config.APIKey)
		} else if config.APIKey != p.apiKey.Load() {
			return nil, errors.New("所有账号的服务访问密钥必须一致")
		}
		if err := p.addConfigured(i+1, config, false, 0); err != nil {
			return nil, err
		}
	}
	p.logger = p.accounts[0].service.logger
	return p, nil
}

// NewManagedPool 按服务级配置创建可在运行时管理账号的池。
// 允许 0 个账号，但仅当 ManagementKey 非空时（否则返回错误“至少需要一个 GitHub Copilot 账号”）。
// 每个账号的用户名必填且须通过 ValidGitHubUserName；账号重复（Host+Token 相同）或用户名忽略大小写重复时返回错误。
// APIKey 去除首尾空白后为空，或 ManagementKey 与 APIKey 去除首尾空白后相同时返回错误。
func NewManagedPool(config PoolConfig, accounts []PoolAccount) (*Pool, error) {
	config.APIKey = strings.TrimSpace(config.APIKey)
	config.ManagementKey = strings.TrimSpace(config.ManagementKey)
	if config.APIKey == "" {
		return nil, errors.New("缺少服务访问密钥 APIKey")
	}
	host, err := NormalizeHost(config.Host)
	if err != nil {
		return nil, err
	}
	config.Host = host
	if config.ManagementKey == "" && len(accounts) == 0 {
		return nil, errors.New("至少需要一个 GitHub Copilot 账号")
	}
	if config.ManagementKey != "" && strings.TrimSpace(config.CredentialsDir) == "" {
		return nil, errors.New("启用管理接口时必须指定凭证目录")
	}
	if config.ManagementKey != "" && config.ManagementKey == config.APIKey {
		return nil, errors.New("管理密钥不能与服务访问密钥相同")
	}
	p := newPool(config)
	for i, account := range accounts {
		user := strings.TrimSpace(account.User)
		if !ValidGitHubUserName(user) {
			return nil, fmt.Errorf("第 %d 个 GitHub 账号的用户名无效", i+1)
		}
		err := p.addConfigured(i+1, Config{
			Token: account.Token, Host: account.Host, User: user, APIKey: p.apiKey.Load(),
			CacheDir: config.CacheDir, ModelsCacheTTL: config.ModelsCacheTTL,
			QuotaRefreshInterval: config.QuotaRefreshInterval, Client: config.Client, Logger: p.logger,
			Proxy: account.Proxy,
		}, account.Disabled, account.Priority)
		if err != nil {
			return nil, err
		}
	}
	return p, nil
}

// addConfigured 在构造阶段为配置创建账号并追加到池末尾。账号 ID 为用户名的小写形式；没有用户名时为下标。
// index 是账号在输入中的序号（从 1 开始），只用于错误信息；错误信息不包含 token。
// disabled 与 priority 是账号的初始状态。
func (p *Pool) addConfigured(index int, config Config, disabled bool, priority int) error {
	service, err := New(config)
	if err != nil {
		return fmt.Errorf("第 %d 个 GitHub 账号配置无效: %w", index, err)
	}
	id := strconv.Itoa(index - 1)
	if user := strings.TrimSpace(config.User); user != "" {
		id = strings.ToLower(user)
	}
	if p.conflicts(service, id) {
		return fmt.Errorf("第 %d 个 GitHub 账号与之前的账号重复", index)
	}
	account := p.newAccount(service, id)
	account.disabled = disabled
	account.priority = priority
	p.accounts = append(p.accounts, account)
	return nil
}

// newPool 按服务级配置创建空池，并按配置启用会话亲和、生成请求并发上限与管理接口。
// 开启会话亲和时同时启用风控记录；CacheDir 非空时启动即加载绑定文件与风控记录文件（见 loadSessionAffinity、loadRiskBlocks）。
func newPool(config PoolConfig) *Pool {
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &Pool{logger: logger, config: config, client: safeClient(config.Client), idle: idleRoutes()}
	p.apiKey.Store(config.APIKey)
	p.managementKey.Store(config.ManagementKey)
	p.modelsCacheTTL.Store(positiveOr(config.ModelsCacheTTL, DefaultModelsCacheTTL))
	p.quotaRefreshInterval.Store(positiveOr(config.QuotaRefreshInterval, DefaultQuotaRefreshInterval))
	p.accountCooldown.Store(positiveOr(config.AccountCooldown, DefaultAccountCooldown))
	p.affinityMaxPerAcct.Store(int64(config.SessionAffinityMaxPerAccount))
	p.generations.setLimit(config.MaxConcurrentRequests)
	if config.SessionAffinityTTL > 0 {
		p.affinity = newAffinityTable(config.SessionAffinityTTL)
		p.loadSessionAffinity()
		p.risk = newRiskTable()
		p.loadRiskBlocks()
	}
	if config.ManagementKey != "" {
		p.logins = make(map[string]*deviceLogin)
		p.management = p.newManagementHandler()
	}
	return p
}

// idleRoutes 登记不访问上游的路由。这些路由（healthz、重定向、404/405）不依赖任何账号，
// 因此只用一份不绑定 Service 的路由表处理；路由表本身不会访问 Service。
func idleRoutes() serviceRoutes {
	return (*Service)(nil).routes()
}

// conflicts 报告新账号是否与池中已有账号的 Host+Token 或 ID 相同。调用方须保证账号列表不被并发修改。
func (p *Pool) conflicts(service *Service, id string) bool {
	identity := service.config.Host + "\x00" + service.config.Token
	for _, a := range p.accounts {
		if a.id == id || a.service.config.Host+"\x00"+a.service.config.Token == identity {
			return true
		}
	}
	return false
}

// Handler 返回与单账号 Service 相同的 HTTP 接口：统一鉴权，业务请求按账号选择规则交给某个账号处理。
// 启用管理接口时，/management 与 /v0/management/ 下的路径改用管理密钥鉴权，不受 api_key 影响。
// 请求日志位于各自的鉴权之内（见 withRequestLog），未通过鉴权的请求不输出请求日志。
func (p *Pool) Handler() http.Handler {
	business := requireAPIKey(p.apiKey.Load, p.log, withRequestLog(p.log, http.HandlerFunc(p.dispatch)))
	var handler http.Handler = business
	if p.management != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isManagementPath(r.URL.Path) {
				p.management.ServeHTTP(w, r)
				return
			}
			business.ServeHTTP(w, r)
		})
	}
	return withRequestID(p.logger, &p.requestSeq, handler)
}

// dispatch 按路由登记的上游访问方式分发请求：不访问上游的请求直接处理且不参与账号选择；
// 模型列表按账号逐个尝试、首个成功即返回（见 serveModels）；生成请求（登记了 upstream 的路由）先占用一个并发名额，名额已满时返回 503，
// 然后进入 forward。
func (p *Pool) dispatch(w http.ResponseWriter, r *http.Request) {
	entry := p.routeOf(r)
	switch entry.need {
	case needNone:
		p.idle.mux.ServeHTTP(w, r)
	case needModels:
		p.serveModels(w, r)
	default:
		if entry.upstream != "" {
			if !p.generations.acquire() {
				p.log(r.Context(), slog.LevelWarn, "生成请求并发数已达上限", "limit", p.generations.limitNow())
				writeError(w, http.StatusServiceUnavailable, "生成请求并发数已达上限，请稍后重试")
				return
			}
			defer p.generations.release()
		}
		key, model, ok := p.peekGeneration(r, entry.upstream)
		if !ok {
			p.log(r.Context(), slog.LevelWarn, "无法计算会话键")
			writeError(w, http.StatusInternalServerError, "无法计算模型缓存 key")
			return
		}
		p.forward(w, r, key, model)
	}
}

// routeOf 返回请求命中的业务路由；未命中（404、405）或路径不一致（如重定向 //models）时返回 needNone。
// 路径必须与登记的路径一致：重定向也会返回原路由的 pattern，但不应被当作该路由处理。
func (p *Pool) routeOf(r *http.Request) routeEntry {
	_, pattern := p.idle.mux.Handler(r)
	entry, ok := p.idle.entries[pattern]
	if !ok || r.URL.Path != entry.path {
		return routeEntry{need: needNone}
	}
	return entry
}

// peekGeneration 读取生成请求体一次，取出选号需要的会话键与模型。非生成接口（upstream 为空）不读取请求体，返回空键与空模型。
// 请求体最多读取 maxRequestBody 字节，读出的部分与剩余内容拼接后原样放回 r.Body，下游仍能读到完整请求体；
// 读取失败或超过上限时返回空键与空模型（不计算会话键、不过滤账号），下游会照常返回错误（如 413）。
// 模型取顶层 model（键名大小写不敏感，与 Service 一致）：请求体不是 JSON 对象、model 缺失、为 null、不是字符串或为空白时视为无模型。
// 会话键只在开启亲和时计算：请求体读取成功但没有任何会话信号时 ok 为 false，调用方应拒绝该请求。
func (p *Pool) peekGeneration(r *http.Request, upstream string) (key, model string, ok bool) {
	if upstream == "" || r.Body == nil {
		return "", "", true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	if err != nil || len(body) > maxRequestBody {
		return "", "", true
	}
	model = requestModel(body)
	if p.affinity == nil {
		return "", model, true
	}
	key = sessionKey(r, body, upstream)
	return key, model, key != ""
}

// requestModel 返回请求体顶层的 model；不是非空字符串（含请求体非法）时返回空串。解析规则与 Service.handleGeneration 一致。
func requestModel(body []byte) string {
	var request struct {
		Model *string `json:"model"`
	}
	if json.Unmarshal(body, &request) != nil || request.Model == nil || strings.TrimSpace(*request.Model) == "" {
		return ""
	}
	return *request.Model
}

// forward 处理生成请求。先由 pickSession 按会话键与模型选出账号、取得 session 并绑定会话键，再把请求交给该账号处理。
// 全部失败时按最后一个账号的 handleError 规则返回错误；没有任何可选账号时返回 503。
// 取 session 期间客户端已取消时不冷却账号；等待会话门时客户端已取消则不写响应。
// 请求体校验（生成接口）在预取 session 之后才执行，因此全部账号的 session 都失败时，
// 无效请求体会收到 session 错误而不是 400，这是有意的取舍。
//
// 会话键命中风控记录（见 riskblock.go）时，在会话门与选账号之前直接返回 500（消息附原始状态码），不访问上游。
func (p *Pool) forward(w http.ResponseWriter, r *http.Request, key, model string) {
	if p.riskBlocked(r.Context(), w, key) {
		return
	}
	pick, err := p.pickSession(r, key, model)
	if err != nil {
		// 等待同会话门时客户端已取消：不选账号、不冷却、不计数，也不写响应。
		return
	}
	if pick.account != nil {
		p.serve(w, r.WithContext(pick.ctx), pick.account, key)
		return
	}
	if pick.last == nil {
		writeNoAccount(w)
		return
	}
	// 所有可尝试账号的 session 都失败：每次失败已在 pickSession 中计入，这里只更新最后尝试账号的统计并写出错误，不再计数。
	last := pick.last
	last.record(r.Context(), w, func(w http.ResponseWriter) { last.service.handleError(pick.ctx, w, pick.err) }, false)
}

// sessionPick 是 pickSession 的结果。
type sessionPick struct {
	account *poolAccount    // 取得 session 并已绑定的账号；nil 表示所有尝试的账号都失败，或没有可选账号
	ctx     context.Context // account 的请求上下文（带账号日志字段）；未尝试任何账号时为 nil
	last    *poolAccount    // 最后尝试的账号；nil 表示没有任何可选账号
	err     error           // last 的 session 错误
}

// pickSession 为请求选出账号、取得 session 并绑定会话键，供 forward 使用。
// 开启亲和且键非空时，选择、取 session、绑定都在同一会话键的门（keyGate）之内执行：同键的后到请求排队，
// 先到者完成绑定后，后到者按已有绑定选择同一账号，从而不会因竞争各选各的账号。
// 门通过 defer 在返回前释放，因此只覆盖选择、取 session 与绑定，不会持有到响应结束。
// 等待门时 ctx 被取消则返回错误，此时没有选择任何账号。
// 账号 session 获取失败时按错误规则计入（见 countSessionFailure），并在同一请求内改用其他尚未尝试的账号，每个账号最多尝试一次；
// 每次选择都按 model 过滤账号（见 chooseFor）。
func (p *Pool) pickSession(r *http.Request, key, model string) (sessionPick, error) {
	if p.affinity != nil && key != "" {
		release, err := p.gate.acquire(r.Context(), key)
		if err != nil {
			return sessionPick{}, err
		}
		defer release()
	}

	var pick sessionPick
	tried := map[*poolAccount]bool{}
	for {
		account, fallback := p.chooseFor(key, model, tried)
		if account == nil {
			return pick, nil
		}
		ctx := p.accountContext(r.Context(), account)
		current, err := account.service.getSession(ctx)
		if err != nil {
			tried[account] = true
			pick = sessionPick{last: account, ctx: ctx, err: err}
			if ctx.Err() != nil {
				return pick, nil
			}
			p.noteSessionFailure(ctx, key, account, err)
			continue
		}
		ctx, allowed := account.service.checkModelPlan(ctx, current, model)
		if ctx.Err() != nil {
			return sessionPick{}, ctx.Err()
		}
		if !allowed && !fallback {
			continue // 取 session 或补取模型元数据期间，此账号的资格发生了变化。
		}
		// 取得 session 之后账号可能已因另一个请求的错误进入冷却：冷却账号不得被绑定。
		// 本次请求仍由它处理（它在冷却前已被选中，属于在途请求），之后的请求不会再选中它。
		if account.service.available(time.Now()) {
			p.bind(ctx, key, account)
		}
		return sessionPick{account: account, ctx: ctx}, nil
	}
}

// noteSessionFailure 处理账号 session 获取失败（客户端未取消时）：输出告警，按错误规则计入（见 countSessionFailure），
// 使账号进入冷却的 401/403 记录会话键 key 的风控（key 为空时不记录），非限流错误时异步刷新额度。
func (p *Pool) noteSessionFailure(ctx context.Context, key string, account *poolAccount, err error) {
	account.service.log(ctx, slog.LevelWarn, "账号会话获取失败", "error", err)
	if isGitHubDenial(err) {
		return
	}
	status, cooled := account.countSessionFailure(ctx, err)
	p.recordRisk(ctx, key, status, cooled)
	if !isUpstreamRateLimit(err) {
		account.refreshAfterError()
	}
}

// serve 把请求交给已选定的账号处理，并记录该账号的统计；响应的 401/403 使账号进入冷却时记录会话键 key 的风控。
func (p *Pool) serve(w http.ResponseWriter, r *http.Request, account *poolAccount, key string) {
	status, cooled := account.record(r.Context(), w, func(w http.ResponseWriter) { account.routes.mux.ServeHTTP(w, r) }, true)
	p.recordRisk(r.Context(), key, status, cooled)
}

// record 记录账号处理了一次请求：请求数加 1，最近使用时间更新，然后按结果更新统计与连续错误计数：
//   - 客户端已取消（reqCtx 为 context.Canceled）：不计数、不清零、不刷新额度，账号也不会因此冷却；
//   - 上游的非错误状态（3xx，或标记为 failureIgnored）：既不计数也不清零；
//   - GitHub OAuth 明确拒绝（failureGitHubDenial）：失败数 +1，连续错误计数保持原值，额度不刷新；
//   - 网络错误（写出的 502 或上游成功响应的正文中断，标记为 failureNetwork）：失败数 +1，原因为 network 计入连续错误，异步刷新额度；
//   - 成功（< 300）：清零连续错误计数；
//   - 其他 >= 400：失败数 +1，按状态码计入连续错误（见 ruleOf）；非 429 时异步刷新额度，429 是限流，不刷新。
//
// countErrors 为 false 时只更新统计：会话获取失败已在 pickSession 中计入，同一请求不得再计一次。
// 返回写给客户端的状态码与本次是否使账号进入冷却。
func (a *poolAccount) record(reqCtx context.Context, w http.ResponseWriter, handle func(http.ResponseWriter), countErrors bool) (status int, cooled bool) {
	a.requests.Add(1)
	a.lastUsed.Store(time.Now().UnixNano())
	writer := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
	handle(writer)
	if errors.Is(reqCtx.Err(), context.Canceled) {
		return writer.status, false
	}
	switch {
	case writer.failure == failureIgnored, writer.status >= http.StatusMultipleChoices && writer.status < http.StatusBadRequest:
		// 上游的重定向等非错误状态：既不计数也不清零。
	case writer.failure == failureGitHubDenial:
		a.failures.Add(1)
	case writer.failure == failureNetwork:
		a.failures.Add(1)
		if countErrors {
			cooled = a.countFailure(reqCtx, ruleCounted, cooldownReasonNetwork)
		}
		a.refreshAfterError()
	case writer.status < http.StatusMultipleChoices:
		a.resetStreak()
	default:
		a.failures.Add(1)
		if countErrors {
			cooled = a.countFailure(reqCtx, ruleOf(writer.status), strconv.Itoa(writer.status))
		}
		if writer.status != http.StatusTooManyRequests {
			a.refreshAfterError()
		}
	}
	return writer.status, cooled
}

// bind 把会话键绑定（或续期）到实际处理请求的账号。键为空或未开启亲和时不做任何事。
// 绑定前先查询原绑定，并按结果输出亲和日志：没有有效原绑定为 Info「新建绑定」，原绑定即该账号为 Debug「命中」，
// 原绑定是其他账号为 Info「切换账号」。日志只含会话键前 12 个字符与账号 ID，不含完整会话键。
// 调用方（pickSession）须持有该会话键的门，使同键的 lookup 与 bind 不交错。
func (p *Pool) bind(ctx context.Context, key string, account *poolAccount) {
	if key == "" || p.affinity == nil {
		return
	}
	now := time.Now()
	previous, bound := p.affinity.lookup(key, now)
	p.affinity.bind(key, account.id, now)
	prefix := key[:12]
	switch {
	case !bound:
		p.log(ctx, slog.LevelInfo, "会话亲和：新建绑定", "session", prefix, "bound_account", account.id)
	case previous == account.id:
		p.log(ctx, slog.LevelDebug, "会话亲和：命中", "session", prefix, "bound_account", account.id)
	default:
		p.log(ctx, slog.LevelInfo, "会话亲和：切换账号", "session", prefix, "from", previous, "to", account.id)
	}
}

// writeNoAccount 在没有任何可选账号（0 个、全部禁用或全部耗尽）时返回 503。
func writeNoAccount(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "没有可用的 GitHub Copilot 账号")
}

// accountContext 返回绑定了账号信息的请求上下文，之后经由 Service 输出的日志都会带 account 与 user 字段。
func (p *Pool) accountContext(ctx context.Context, account *poolAccount) context.Context {
	logger := contextLogger(ctx, p.logger).With("account", p.indexOf(account))
	if user := account.service.config.User; user != "" {
		logger = logger.With("user", user)
	}
	return bindRequestLogger(ctx, logger)
}

// log 输出 Pool 自身的请求级日志。路径等客户端可控字段用所有账号的密钥脱敏。
func (p *Pool) log(ctx context.Context, level slog.Level, message string, args ...any) {
	safe := append([]any(nil), args...)
	for i := 1; i < len(safe); i += 2 {
		safe[i] = p.redactLogValue(safe[i])
	}
	contextLogger(ctx, p.logger).Log(ctx, level, message, safe...)
}

// redactLogValue 依次用每个账号的 secret 脱敏同一个值，结果等价于取所有账号 secret 的并集。
func (p *Pool) redactLogValue(value any) any {
	for _, service := range p.services() {
		value = service.redactLogValue(value)
	}
	return value
}

// services 返回当前所有账号的 Service 快照，供不需要持有锁的操作使用。
func (p *Pool) services() []*Service {
	p.mu.Lock()
	defer p.mu.Unlock()
	services := make([]*Service, 0, len(p.accounts))
	for _, a := range p.accounts {
		services = append(services, a.service)
	}
	return services
}

// choose 选择处理本次请求的账号，不按模型过滤，等价于 chooseFor(key, "", tried)。
func (p *Pool) choose(key string, tried map[*poolAccount]bool) *poolAccount {
	account, _ := p.chooseFor(key, "", tried)
	return account
}

// chooseFor 在 chooseLocked 的基础上按请求的模型过滤账号：model 非空时，模型列表已知（known）却不含该模型（!listed）的账号
// 在本次选择中视为排除（见 Service.modelAvailability），与已尝试（tried）的账号一样不参与分档、绑定上限、SWRR、creditsElsewhere，
// 也不使用指向它的亲和绑定。排除后选不出账号时去掉模型排除再选一次，即没有该过滤时的行为：交给账号处理，由上游返回 400。
// 回退选择时 fallback 为 true，可直接交给该账号返回模型校验结果。被排除的账号仍可参与回退。
// 列表未知的账号不被排除；model 为空（模型列表、无效请求体）时不过滤。
func (p *Pool) chooseFor(key, model string, tried map[*poolAccount]bool) (account *poolAccount, fallback bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if model != "" {
		if skip := p.skipLackingModelLocked(model, tried); skip != nil {
			if account := p.chooseLocked(key, now, skip); account != nil {
				return account, false
			}
			return p.chooseLocked(key, now, tried), true
		}
	}
	return p.chooseLocked(key, now, tried), false
}

// skipLackingModelLocked 返回在 tried 之外再加上列表已知却没有 model 的账号的排除集合；没有账号被排除时返回 nil。调用方须持有 p.mu。
func (p *Pool) skipLackingModelLocked(model string, tried map[*poolAccount]bool) map[*poolAccount]bool {
	var skip map[*poolAccount]bool
	for _, a := range p.accounts {
		if listed, known := a.service.modelAvailability(model); known && !listed {
			if skip == nil {
				skip = make(map[*poolAccount]bool, len(tried)+1)
				maps.Copy(skip, tried)
			}
			skip[a] = true
		}
	}
	return skip
}

// chooseLocked 在 skip 之外的账号中选择处理本次请求的账号。键非空且开启亲和时：会话已绑定且该账号仍可用（未禁用、未冷却、未耗尽、不在 skip 中），
// 且它有 Credits 或最优档也没有 Credits，则直接使用它，且不推进轮询；
// 否则为无可用绑定的会话（新会话或故障切换）选择：先取最优档，在档内排除有效绑定数已达上限的账号后轮询；最优档全满则忽略上限，不降档。
// 键为空或未开启亲和时按 pickLocked 选择。没有候选（包括全部冷却）时返回 nil。调用方须持有 p.mu。
func (p *Pool) chooseLocked(key string, now time.Time, skip map[*poolAccount]bool) *poolAccount {
	if key == "" || p.affinity == nil {
		return p.pickLocked(now, skip)
	}
	group := p.topGroupLocked(now, skip)
	if id, ok := p.affinity.lookup(key, now); ok {
		if account := p.findLocked(id); account != nil && !skip[account] && account.usable(now) &&
			!creditsElsewhere(account, group, now) {
			return account
		}
	}
	// 上限只在最优档内生效：先取最优档，再排除其中已满的账号；最优档全满时忽略上限，仍对整个最优档轮询，绝不因上限降档。
	return swrrPickLocked(p.withinCapLocked(group, now))
}

// usable 报告账号在 now 时是否可参与选择：未禁用、未冷却、未耗尽。调用方须持有 p.mu（读取 disabled）。
func (a *poolAccount) usable(now time.Time) bool {
	return !a.disabled && a.service.available(now) && !a.exhausted(now)
}

// creditsElsewhere 报告绑定账号是否应让位给有 Credits 的账号：它自身无 Credits，而最优档 group 有 Credits。
// 最优档无 Credits（例如更高优先级的账号也无 Credits）时保留绑定，因为重新选择也只会选到无 Credits 的账号。调用方须持有 p.mu。
func creditsElsewhere(bound *poolAccount, group []candidate, now time.Time) bool {
	return len(group) > 0 && group[0].key.weight.hasCredits && !keyOf(bound, now).weight.hasCredits
}

// selectKey 是账号参与选择时的排序信息：priority 与 weight.hasCredits 决定档位（见 tierBefore）；
// weight.fraction 决定档内 SWRR 的权重；file 是 SWRR 当前值并列时的先后。冷却中的账号不参与选择，因此不需要冷却状态。
type selectKey struct {
	priority int         // 优先级，数值大者在前
	weight   quotaWeight // 额度权重，见 weigh
	file     string      // 凭证文件名（用户名 + ".json"，无用户名时用 ID），字节序升序
}

// keyOf 计算账号的排序信息。调用方须持有 p.mu（读取 priority）。额度权重只读取缓存，不访问上游。
func keyOf(a *poolAccount, now time.Time) selectKey {
	name := a.service.config.User
	if name == "" {
		name = a.id
	}
	quota, _ := a.quota.snapshot()
	return selectKey{
		priority: a.priority,
		weight:   weigh(quota),
		file:     name + ".json",
	}
}

// tierBefore 报告 k 的档位是否严格优于 o：优先级高者在前，再次有 Credits 者在前。
// 档位相同时返回 false，档内的先后由 SWRR 决定。
func (k selectKey) tierBefore(o selectKey) bool {
	if k.priority != o.priority {
		return k.priority > o.priority
	}
	return k.weight.hasCredits && !o.weight.hasCredits
}

// candidate 是一次选择中参与比较的账号及其排序信息。
type candidate struct {
	account *poolAccount
	key     selectKey
}

// topGroupLocked 返回最优档的全部候选，调用方须持有 p.mu。候选为未禁用、未冷却、未被 skip 排除且未耗尽（见 poolAccount.exhausted）的账号；
// 按 tierBefore 找出最优档，返回与之同档的全部候选，顺序为账号在池中的顺序。没有候选时返回 nil。只读取状态，不推进轮询。
func (p *Pool) topGroupLocked(now time.Time, skip map[*poolAccount]bool) []candidate {
	var group []candidate
	for _, a := range p.accounts {
		if skip[a] || !a.usable(now) {
			continue
		}
		c := candidate{account: a, key: keyOf(a, now)}
		if len(group) > 0 && group[0].key.tierBefore(c.key) {
			continue // 比最优档差
		}
		if len(group) == 0 || c.key.tierBefore(group[0].key) {
			group = group[:0] // 出现更优的档，之前的候选全部作废
		}
		group = append(group, c)
	}
	return group
}

// swrrPickLocked 在同档的 group 内做一次平滑加权轮询（算法同 nginx），返回被选中的账号；group 为空时返回 nil。调用方须持有 p.mu。
// 每个成员的 swrrCurrent 加上自身权重（见 quotaWeight.swrrWeight），取 swrrCurrent 最大者，并列时取文件名字节序最小者；
// 被选中者的 swrrCurrent 再减去组内总权重。只修改组内成员的 swrrCurrent，状态只在内存中，不会因此重置。
func swrrPickLocked(group []candidate) *poolAccount {
	if len(group) == 0 {
		return nil
	}
	total := 0
	var best *candidate
	for i := range group {
		c := &group[i]
		weight := c.key.weight.swrrWeight()
		c.account.swrrCurrent += weight
		total += weight
		if best == nil || c.account.swrrCurrent > best.account.swrrCurrent ||
			(c.account.swrrCurrent == best.account.swrrCurrent && c.key.file < best.key.file) {
			best = c
		}
	}
	best.account.swrrCurrent -= total
	return best.account
}

// pickLocked 选出本次应使用的账号，调用方须持有 p.mu：先由 topGroupLocked 取最优档，再由 swrrPickLocked 在档内轮询。
// 冷却中与已禁用、已耗尽的账号不参与选择。没有候选时返回 nil。
func (p *Pool) pickLocked(now time.Time, tried map[*poolAccount]bool) *poolAccount {
	return swrrPickLocked(p.topGroupLocked(now, tried))
}

// withinCapLocked 从最优档 group 中排除有效绑定数已达 SessionAffinityMaxPerAccount 的账号并返回剩余部分；
// 剩余为空（全满）时返回原 group，即忽略上限。上限 <=0 或未开启亲和时不过滤。有效绑定数来自 affinityTable.activeCounts。
// 过滤必须在 swrrPickLocked 之前完成（SWRR 会修改参与组的 swrrCurrent）。调用方须持有 p.mu（锁顺序为先 p.mu 后 affinity.mu）。
func (p *Pool) withinCapLocked(group []candidate, now time.Time) []candidate {
	limit := int(p.affinityMaxPerAcct.Load())
	if limit <= 0 || p.affinity == nil || len(group) == 0 {
		return group
	}
	counts := p.affinity.activeCounts(now)
	var free []candidate
	for _, c := range group {
		if counts[c.account.id] < limit {
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		return group
	}
	return free
}

// findLocked 按 ID 查找账号，调用方须持有 p.mu。
func (p *Pool) findLocked(id string) *poolAccount {
	for _, a := range p.accounts {
		if a.id == id {
			return a
		}
	}
	return nil
}

// findAccount 按 ID 查找账号（忽略大小写）；不存在时返回 nil。
func (p *Pool) findAccount(id string) *poolAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.findLocked(strings.ToLower(id))
}

// indexOf 返回账号在当前列表中的下标；账号已被删除时返回 -1。
func (p *Pool) indexOf(target *poolAccount) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a == target {
			return i
		}
	}
	return -1
}

// accountsSnapshot 返回账号列表的副本，供并发刷新等不持有锁的操作使用。
func (p *Pool) accountsSnapshot() []*poolAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.accounts)
}

// removeAccount 从池中移除账号；正在处理的请求仍持有该账号指针，不受影响。
func (p *Pool) removeAccount(target *poolAccount) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts = slices.DeleteFunc(p.accounts, func(a *poolAccount) bool { return a == target })
}
