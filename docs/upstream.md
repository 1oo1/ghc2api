# 上游 Copilot 交互

代码：`internal/copilot/` 的 `session.go`、`config.go`、`models.go`、`request.go`、`login.go`、`cache.go`、`username.go`。与 magpie 的对照与同步见 `magpie-copilot-sync.md`。

- **Session**：OAuth token 换取短期 Copilot session，在内存和磁盘复用，按 `expires_at` 判断有效期（剩余不足 2 分钟提前刷新）。
- **GitHub OAuth 退避**。`/copilot_internal/v2/token` 和 `/copilot_internal/user` 遇到明确的 GitHub 条款或限流拒绝（403/429）时，共享该账号的内存退避。识别拒绝时忽略 `request payload`、`request body` 等标记后回显的请求内容，避免把其中的限流或条款字样当作拒绝原因。期限优先用 `Retry-After`，其次用剩余额度为 0 时的有效 `X-RateLimit-Reset`，两者缺失或无效时用一小时。期限介于一分钟和 24 小时之间。退避期间的请求复用原始上游拒绝，已有有效 Copilot session 可继续使用。
- **请求身份**：沿用 magpie 的 VS Code Copilot Chat 身份头与 API 版本；按最后一条输入区分用户与工具轮次，并识别图片请求。Copilot API 请求的 `X-GitHub-Api-Version` 只有 `GET /models` 为 `2026-08-01`，其余（生成、条款接受）为 `2026-01-09`（`session.go` 的 `modelsAPIVersion`、`chatAPIVersion`，对应 magpie 767029501；session 交换与额度查询发往 GitHub API，不带此头）。新版本下有长上下文档的模型列出完整窗口与 `billing.token_prices` 的 `default`/`long_context` 两档（如 claude-opus-5.5 的 `max_prompt_tokens` 从 200000 变为 1000000），元数据原样透传。注意长上下文档加价的模型（如 gpt-6-luna、grok-4.7）也会宣称长窗口，超出默认档的请求按 `long_context` 计价；生成请求沿用 magpie 的 `2026-01-09`，该版本下超过默认档的加价请求未经验证（magpie 只验证了同价的 Opus）。
- **模型列表**：缓存在内存和磁盘，默认 2 小时（`models_cache_ttl`）；只展示 chat 模型，并过滤内部和不可用模型：内部 id（`copilot-search`、`exec-agent`、`trajectory` 开头，或以 `-secondary`、`-tertiary`、`-4th`、`-free-auto` 结尾）一律不展示；`model_picker_enabled` 为 false 的模型在没有 `model_picker_category` 或 `vendor` 为 `Experimental` 时不展示（有 category 的非 Experimental 模型展示）；`vendor` 为 `Experimental` 且 picker 启用的模型与其他模型一样按策略规则展示——策略为 `enabled`、没有策略且 picker 启用的展示，策略未启用但带条款的展示并记入待接受（首次使用时尝试接受），其余跳过（对应 magpie #4343）。另记录 `Disabled`：策略明确不是 `enabled` 且没有条款的 chat 模型（不论内部 id、`Experimental`、picker 启用与否，它们不进可见列表），随模型缓存持久化（`models.json` 的 `disabled`，旧缓存没有该字段视为空）。账号每次加载或清空模型列表时同步更新一份模型 id 与套餐限制的快照（可见模型，加上 `/models` 中未被 `Disabled` 标记的隐藏 chat 模型），`(*Service).modelAvailability` 据此回答账号是否有某模型而不阻塞，供账号池选号按模型过滤（见 `pool.md`）；生成前的路径校验不看 `Disabled`，仍可手动指定套餐允许的隐藏模型。另记录 `/models` 中每个 chat 模型（含未展示的隐藏模型）的 `supported_endpoints`（空视为仅 `/chat/completions`），供生成前的路径校验使用（见 `http-api.md`）。
- **模型套餐限制**。Copilot 的 `policy.state=enabled` 仍可能附带 `billing.restricted_to`。账号套餐已知且不在非空名单中时，该模型从对外列表和账号池候选中排除，手动指定时也会在接受条款之前返回 400。套餐未知或模型未给出有效名单时按原有模型规则处理。名单随 `models.json` 保存，套餐来自账号验证与额度查询，更新即对已缓存列表生效。旧模型缓存可从可见条目的 `billing` 恢复名单。首次请求仅有路径记录的隐藏模型时，套餐已知的账号会补取元数据，再决定是否转发。
- **推理能力**。按账号将支持 `reasoning_effort=none` 的 chat 模型（含隐藏模型）记入 `models.json` 的 `reasoning_none`。从旧缓存加载时，可从可见模型的 `capabilities.supports.reasoning_effort` 恢复，隐藏模型待下次刷新后补齐。该记录用于判断请求未指定推理强度时是否保留采样参数，详见 `http-api.md`。上游拒绝采样参数的记录只在内存中保存。
- **缓存**：写入 `<data_path>/cache`，按账号哈希分子目录，权限 `0700`/`0600`。
- **出站客户端**：每个账号一个 HTTP 客户端（`Service.httpClient()`，可原子替换），配置了 SOCKS5 代理时该账号的所有出站请求（session、模型列表、生成、额度）只经代理，不回退直连，见 `proxy.md`。
- 默认出站客户端写完请求体后，最多等待 120 秒接收上游响应头。收到响应头后，流式生成可以继续超过 120 秒。获取 session 和模型列表的请求各有 30 秒的总超时。
- 排查 session 交换、模型刷新和上游请求耗时时可临时开启 `debug`。上游 3xx、4xx、5xx 和网络请求失败在 `info` 下仍可见，详见 [日志级别与字段](config.md#日志)。
- **安全边界**：不转发客户端认证信息、Cookie、逐跳头；拒绝重定向与非 GitHub/Copilot 白名单的 session API 地址。
- **范围**：不含 magpie 的桌面 UI、WSL 和钥匙串凭证发现；只支持 OAuth token 流程。magpie 的 Auto 模型功能已有意删除，`model` 必须是具体模型。
