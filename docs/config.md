# 配置、启动与日志

配置与启动见 `cmd/ghc2api/config.go`、`configfile.go`、`main.go`、`logfile.go`，请求日志见 `internal/copilot/logging.go`，字段说明见根目录 `config.example.yaml`。

## 启动

需要 Go 1.26.10+ 与有效的 GitHub Copilot OAuth 订阅。

```sh
cp config.example.yaml config.yaml && chmod 600 config.yaml
mkdir -p data/credentials   # 凭证放这里，见 credentials.md
make build
./bin/ghc2api               # 默认读取当前目录 config.yaml
./bin/ghc2api -c /path/to/config.yaml   # 启动服务时唯一的命令行参数
./bin/ghc2api healthcheck [-c /path/to/config.yaml]   # 健康检查，见下
```

- `healthcheck` 子命令（用于容器 `HEALTHCHECK`，见 `development.md`）：用与启动相同的方式加载配置与凭证（`-c` 规则同启动参数），请求其中 `listen` 的本机 `GET /healthz`（未指定的主机换成 `127.0.0.1`；不使用代理、不跟随重定向），请求超时 3 秒；200 退出码为 0，其他情况退出码为 1 并在 stderr 输出错误，不初始化日志文件。因此它判定的是"磁盘上的配置与凭证能被启动流程加载，且该地址上的服务健康"：运行中改坏配置或凭证目录、改了 `listen` 但未重启，都会报不健康。

- `config.yaml` 是唯一配置来源，不支持 flag 或环境变量覆盖。
- `data_path`（默认 `./data`）、`logs_path`（默认 `./logs`）的相对路径以配置文件所在目录为基准。
- 配置中已移除的 `credentials` 字段会被拒绝（报"不是有效 YAML"）。
- 只接受 GitHub OAuth token，不支持 Copilot CLI token。

## 监听与鉴权

- 默认只监听 `127.0.0.1:8080`；公网部署还需反向代理与 TLS。
- `api_key` 是本服务的客户端访问密钥（全局，不分账号），不是 GitHub token，**必填**：去除首尾空白后为空时启动失败，与监听地址无关（本机与非本机地址都一样）。错误信息包含 `api_key`。
- 不存在匿名模式。配置文件中的 `allow_anonymous` 键已被移除，出现即因未知字段而启动失败（报"不是有效 YAML"，错误信息包含 `allow_anonymous`）。
- `api_key` 与 `management_key` 去除首尾空白后非空时，字节长度必须至少 32（按字节而非字符计算），否则启动失败，错误信息包含字段名。
- `listen` 只校验格式与端口（`host:port`，端口 0 到 65535；省略或留空时为 `127.0.0.1:8080`）。`127.0.0.1`、`::1`、`localhost` 等本机地址没有特殊待遇，鉴权规则与其他地址相同。
- `http.Server` 的请求头上限为 64 KiB（`MaxHeaderBytes`，Go 实际另有约 4 KiB 余量），超出时由 Go 的 HTTP 服务直接拒绝。
- 生成接口向客户端写响应时，每次写入（含刷新）前续期 60 秒的写超时（`generationWriteTimeout`，见 `http-api.md`）；服务器没有全局 `WriteTimeout`，因此不会截断长时间的生成。

## 管理与会话亲和相关配置

```yaml
api_key: ""                   # 必填，去首尾空白后至少 32 字节；不接受 allow_anonymous 键
management_key: ""            # 空则禁用控制台与管理接口；必须与 api_key 不同，非空时至少 32 字节
session_affinity: true        # 默认 true
session_affinity_ttl: "2h"    # Go duration，必须 > 0，默认 2h
session_affinity_max_per_account: 5   # 整数，>= 0，默认 5；0 表示不限制
account_cooldown: "2h"        # Go duration，必须 > 0，默认 2h：账号进入冷却后不参与选择的时长
max_concurrent_requests: 32   # 整数，>= 0，默认 32；0 表示不限制
quota_refresh_interval: "1h"  # Go duration，必须 >= 1m，默认 1h
```

- `management_key` 去除首尾空白；非空且与 `api_key` 相同、或长度不足 32 字节时启动失败。
- 设置了 `management_key` 时，凭证目录不存在会自动创建（0700），允许 0 个账号启动。
- `session_affinity: false` 时传给 Pool 的 `SessionAffinityTTL` 为 0；TTL 非法（含 `0s`、负值）启动失败。
- `session_affinity_max_per_account` 是每个账号的有效会话绑定数上限（见 `session-affinity.md`），缺省为 `5`，`0` 表示不限制。负数、非整数（如 `abc`、`1.5`）与显式空值（`""`）启动失败，错误信息包含字段名 `session_affinity_max_per_account`。关闭 `session_affinity` 时该项不生效，但仍会校验。传给 Pool 的 `PoolConfig.SessionAffinityMaxPerAccount` 与之相同。
- `account_cooldown` 是账号进入冷却后暂停参与选择的时长（规则见 `pool.md`「限流、错误计数与冷却」）。例外：收到上游 402 时冷却到主额度重置时刻，仅在取不到重置时间时使用 `account_cooldown`。缺省为 `2h`；无法解析、非正（如 `0s`、`-1m`）或显式空值（`""`）启动失败，错误信息包含字段名 `account_cooldown`。写成 YAML null（`account_cooldown:` 或 `account_cooldown: ~`，即只写键名、不写值）视为未设置，取 `2h`，与其他可选键一致。`appConfig.AccountCooldown`（`yaml:"-"`）为解析后的值，`poolConfig` 把它填入 `PoolConfig.AccountCooldown`。
- `max_concurrent_requests` 是同时处理的生成请求数上限（见 `pool.md` 的「生成请求并发上限」与 `http-api.md`）。缺省为 `32`，显式 `0` 表示不限制；负数与非整数启动失败，错误信息包含字段名 `max_concurrent_requests`。写成空值（`max_concurrent_requests:` 即 YAML null）时按未设置处理，取 `32`。传给 Pool 的 `PoolConfig.MaxConcurrentRequests` 与之相同。
- `quota_refresh_interval` 是额度的节流窗口，也是后台定时刷新的判断依据（见 `quota-stats.md`）。无法解析、非正或小于 `1m` 的值启动失败，错误信息包含字段名 `quota_refresh_interval`；省略时为 `1h`。它与是否设置 `management_key` 无关。
- `appConfig.poolConfig(logger)` 生成 `copilot.PoolConfig`（`CredentialsDir=DataPath/credentials`、`CacheDir=DataPath/cache`、`QuotaRefreshInterval` 等），`poolAccounts()` 把凭证转换为 `[]copilot.PoolAccount`（保持文件名顺序）；`loadConfig` 与 `serve` 都经 `NewManagedPool` 建池。
- `serve` 在 HTTP 服务开始监听后启动 `pool.RunQuotaRefresh`，随退出信号（或 serve 返回）取消；它不参与 HTTP 关闭等待，也不影响会话亲和的保存顺序。
- 关闭时保存会话亲和表前，`saveSessionAffinity` 最多等待 5 秒进入冷却的异步副作用（`Pool.WaitCooldownEffectsTimeout`，清缓存、删绑定、写 `cooldown.json`、尝试发送钉钉通知）。超时记 Warn「会话亲和：等待冷却副作用超时，继续保存」并照常保存，因此关闭耗时至多增加 5 秒。

## 钉钉 402 冷却通知

```yaml
dingding-robot:
  webhook: "https://oapi.dingtalk.com/robot/send?access_token=REPLACE_ME"
  secret: "REPLACE_ME"
dingding-user-ghcs:
  "+86-13211112222": [alice, bob]
```

- 默认关闭。启用时填写钉钉自定义机器人完整 HTTPS webhook（含 `access_token`）和加签密钥。两项均为空时关闭。机器人配置可从钉钉群内的自定义机器人设置中取得。[钉钉自定义机器人接入](https://open.dingtalk.com/document/robots/custom-robot-access) · [加签设置](https://open.dingtalk.com/document/robots/customize-robot-security-settings)
- 手机号可以是纯数字，也可以使用前导 `+`，并支持 `+86-手机号` 形式的国家区号分隔符；配置中可用引号保留其文本形式。同一手机号可负责多个 GitHub 账号，每个账号只能映射一个手机号。账号匹配忽略大小写及首尾空白。纯数字等容易被 YAML 解析成其他类型的用户名请加引号。启动前可预配待导入的账号。
- 账号因实际收到上游 402 而新进入冷却时，后台最多尝试投递一次，并只 @ 对应手机号。未映射的账号跳过，同一轮冷却去重。通知会提示负责人确认支付，并附上 [GitHub AI 用量账单页面](https://github.com/settings/billing/ai_usage)。
- 修改 `dingding-robot` 或 `dingding-user-ghcs` 后需重启。配置项和账号列表的排列顺序不影响差异判断。

## 控制台编辑与热更新

代码：`cmd/ghc2api/configfile.go`（`configFile`，实现 `copilot.ConfigStore`）、`config.go` 的 `parseConfig`。接口见 `management.md`「配置读取与保存」，前端见 `web-console.md`。

`parseConfig(path, data)` 是从 `loadConfig` 抽出的纯解析与校验（YAML 解码、字段校验到 `validateListen`，不访问文件系统、不加载账号）；`loadConfig` = 读文件 + `parseConfig` + 记录权限 + 加载账号与校验账号池，行为不变。控制台校验与保存都用 `parseConfig`，因此规则与启动完全一致。

- 仅在 `management_key` 非空时启用（`serve` 才会创建 `configFile`）。
- 字段分类（输出顺序固定）：
  - 热更新（保存后立即生效）：`api_key`、`management_key`、`log_level`、`models_cache_ttl`、`quota_refresh_interval`、`session_affinity_max_per_account`、`account_cooldown`、`max_concurrent_requests`。
  - 需重启：`listen`、`data_path`、`logs_path`、`host`、`log_to_stderr`、`log_max_size_mb`、`log_max_backups`、`session_affinity`、`session_affinity_ttl`、`dingding-robot`、`dingding-user-ghcs`。这些字段照常写入文件，但接口与控制台标出「需重启生效」。
- 比较的是 `parseConfig` 规范化后的值：`session_affinity_ttl: 120m` 与 `2h` 相同，`data_path` 比较解析后的路径，密钥比较去除首尾空白后的值；只改注释时 `changed` 与 `restart_required` 都为空。`changed`（热更新字段）相对「当前已生效值」（保存成功后随之更新）；`restart_required`（需重启字段）相对「进程启动时的值」（永不更新）。
- `revision` 是文件字节的 SHA-256 小写十六进制。保存时先比较 `revision` 与当前磁盘文件，不一致返回 409（文件已被外部修改，需重新加载）；再校验内容，无效返回 400；通过后才写文件。
- 不能通过控制台把 `management_key` 清空：校验与保存都视为无效配置（`不能通过控制台清空 management_key（会导致控制台与管理接口不可用）`），否则控制台与管理接口会不可用。需要禁用管理接口时直接编辑文件并重启。
- 写文件是原地写入（`O_WRONLY|O_TRUNC`，写完 `Sync`），不创建临时文件、不 `rename`。原因：Docker 单文件 bind mount 不能被 `rename` 替换（会报 `device or resource busy`，或使容器内外文件脱钩），符号链接也要保持；原地写入同时保留文件属主与权限。代价是写入不是原子的，写入过程中崩溃可能留下不完整的文件；写入失败（如磁盘已满）时 `Save` 会尽力把开头读到的原内容写回（经同一写入入口 `writeConfigContent`，恢复也失败时错误中一并带出恢复错误），已生效的值与日志级别只在写入成功后更新。文件内容原样保存，保留注释、引号与顺序。
- 配置文件不可写（如 `:ro` 挂载，或没有写权限）时 `GET` 返回 `writable:false`，控制台只读展示。Docker 部署要在控制台编辑，需去掉 `docker-compose` 中配置文件挂载的 `:ro`，且文件属主须为容器用户（见 `docker-compose.example.yml`）。
- `changed` 含 `management_key` 时，旧密钥签发的控制台令牌立即失效，控制台需用新密钥重新登录。
- `validate` 不加载账号，因此修改 `data_path` 时不检查新凭证目录是否存在或其中的凭证是否有效；它只在重启时生效。
- `healthcheck` 子命令读取的是磁盘上的配置，而运行中的服务可能仍在用启动时的 `listen`：控制台改了 `listen`（或 `data_path` 等需重启字段）但尚未重启时，健康检查可能请求到错误的地址而报不健康，重启后恢复。
- 日志级别由 `*slog.LevelVar` 控制，`log_level` 保存后立即对新日志生效。

## 日志

- JSON 格式写入 `<logs_path>/ghc2api.log` 并默认同步输出到标准错误；`log_to_stderr: false` 时只写文件，终端不再打印（启动失败等致命错误仍输出到标准错误；容器中关闭后 `docker logs` 看不到服务日志，需从 `logs_path` 读取）；级别 `debug`/`info`/`warn`/`error`。
- 每条日志都带字段 `run_id`：进程启动时用 `crypto/rand` 生成的 16 位小写十六进制字符串（`newRunID`），同一进程内的所有记录相同，每次启动不同。`request_id` 每次启动都从 1 重新计数，控制台据此区分不同次运行的同号请求。
- 控制台可读取这些日志（含滚动备份），见 `web-console.md`「日志页」与 `management.md`「日志读取」。
- `log_to_stderr: false` 时没有兜底：日志文件写入失败（如磁盘满），或单条记录超过 `log_max_size_mb`（`debug` 级别记录完整上游正文时可能发生）时，该记录会被丢弃，且不会输出到标准错误；默认的同时输出模式下标准错误仍有这些记录。
- 单文件上限默认 10 MiB，保留 5 个备份；用 `log_max_size_mb`、`log_max_backups` 调整（备份数 `0` 表示不保留）。
- 同一 `logs_path` 只应由一个进程使用。
- `info` 在请求结束时记录一条「客户端请求处理完成」摘要，含 `method`、`path`、`remote_addr`、`status`、`duration_ms`。账号池附带最后一次尝试的账号下标 `account` 和用户名 `user`（如有）。服务启停、配置与账号变更、会话新建绑定或切换账号、接受模型条款等事件仍单独记录。
- 生成处理器校验请求体通过后，摘要附带 `model`。在进入处理器前返回的请求（例如无可用账号）没有此字段。模型名超过 256 字节时，日志中的 `model` 字段使用 `[OMITTED]`，不影响转发、客户端响应或 `debug` 正文。
- 对 `/healthz`、`/v0/management/accounts`、`/v0/management/login/status` 的 GET 和 HEAD 请求，只有 HTTP 2xx 的完成摘要降到 `debug`。这些路径上的写操作和非 2xx 响应仍保留摘要。
- `debug` 额外记录「收到客户端请求」及脱敏后的请求头、生成步骤、session 获取、模型列表刷新与查询、上游调用详情和完整请求与响应正文。认证头、凭证字段、已知 token 会脱敏，正文仍可能含提示词等业务数据。排障后应恢复 `info`。
- 上游 HTTP 3xx、4xx 记 WARN，5xx 和网络请求失败记 ERROR。本地鉴权失败（返回 401）只记一条 WARN，含 `method`、`path`（各自最多 256 字节，按 UTF-8 字符边界截断）与 `remote_addr`，即使开启 `debug` 也不记录请求头或完成摘要。

## 文件权限

- 缓存目录 `0700`、缓存文件 `0600`；日志目录仅新建时 `0700`，日志文件 `0600`。
- Windows 使用目录继承的默认 ACL，程序不修改 DACL。
