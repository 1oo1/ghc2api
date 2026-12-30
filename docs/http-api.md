# HTTP 接口

代码：`internal/copilot/service.go`（路由与转发）、`pool.go`（`Pool.Handler()` 承载业务与管理路由）、`pool_models.go`（Pool 的模型列表）、`inputitemids.go`（`/responses` 输入项 id 规整）、`geminitools.go`/`geminishapes.go`/`geminitypes.go`/`jsontree.go`（Gemini 模型的工具 schema 适配）、`groktools.go`/`grokschema.go`/`grokreply.go`（Responses 自定义工具回复还原和 Grok 工具适配）。

## 鉴权

- `api_key` 必填（见 `config.md`），与监听地址无关；不存在匿名模式。除健康检查和管理接口外的请求需 `Authorization: Bearer <api_key>`，也支持 Anthropic 客户端的 `x-api-key`。库层同样不接受空密钥：构造函数拒绝空 `APIKey`，鉴权中间件收到空密钥时拒绝所有需鉴权的请求（失败即拒绝），见 `pool.md`。
- `/v0/management/*` 改用控制台令牌（管理密钥只能用于换取令牌），`api_key` 不能访问；详见 `management.md`。
- 只有鉴权失败（业务 `api_key`，或管理接口的控制台令牌/session 接口的 `management_key`，返回 401）的请求才不输出"收到客户端请求"与"客户端请求处理完成"，只输出一条 WARN 告警，字段为 `method`、`path`（各自最多 256 字节，按 UTF-8 字符边界截断）与 `remote_addr`（客户端地址）。其他请求都输出这两条日志：鉴权通过的请求、`/healthz`、`/favicon.ico`、控制台页面 `/management`，以及 ServeMux 自身产生的响应（如 `POST /management` 的 405；携带控制台令牌的 `/v0/management//accounts` 的路径清理重定向）。鉴权位于请求日志之外（见 `logging.go` 的 `withRequestID`、`withRequestLog` 与 `pool.go`、`management.go` 中的鉴权中间件）。
- 请求头上限 `MaxHeaderBytes` 为 64 KiB（Go 实际另有约 4 KiB 余量），超出时由 HTTP 服务拒绝。
- 生成响应的写超时：生成接口（流式与非流式）向客户端写响应时，每次写入（含刷新）前把写截止时间续期为现在起 60 秒（`generationWriteTimeout`，包级变量）。客户端长时间不读取、写入超时后请求结束，并释放并发名额，上游请求随之取消。请求结束时不清除截止时间：net/http（HTTP/1.1）在每个请求结束后会自行清除连接的写截止时间，因此 handler 返回后的最后一次 flush 仍受超时保护，之后复用该连接的请求不受影响。服务器没有全局 `WriteTimeout`，不会截断长时间的生成。

## 并发上限

- 生成接口（chat completions、responses、`/v1/messages`）同时处理的请求数上限由 `max_concurrent_requests` 控制，缺省 `32`，`0` 表示不限制。
- 名额已满时立即返回 503，响应体为 `{"error":{"message":"生成请求并发数已达上限，请稍后重试","type":"copilot_proxy_error"}}`，不读取请求体、不选账号、不访问上游。
- 名额在请求结束（含流式响应结束）后释放。模型列表、健康检查与管理接口不占用名额。
- 只在账号池（`Pool`）上生效；名额检查见 `pool.md`。

## 接口

| 本地接口 | 上游接口 | 说明 |
| --- | --- | --- |
| `GET /healthz` | 无 | 进程健康状态，不检查订阅 |
| `GET /v1/models`、`/models` | `/models` | 模型列表，保留端点等元数据；账号池下由逐个尝试的首个成功账号答复（见下） |
| `POST /v1/chat/completions`、`/chat/completions` | `/chat/completions` | OpenAI Chat Completions |
| `POST /v1/responses`、`/responses` | `/responses` | OpenAI Responses |
| `POST /v1/messages` | `/v1/messages` | Anthropic Messages |

Web 控制台与管理接口见 `management.md`。

```sh
curl http://127.0.0.1:8080/v1/chat/completions \
  -H 'Authorization: Bearer <api_key>' -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4.1","messages":[{"role":"user","content":"你好"}],"stream":true}'
```

OpenAI 客户端 base URL：`http://127.0.0.1:8080/v1`；Anthropic 客户端 base URL：`http://127.0.0.1:8080`。

## 协议与转发

- 模型列表取首个成功账号：前提是各账号的模型相同，因此不做并集；各账号模型不同时，只返回首个成功账号的列表。账号池下 `GET /v1/models`、`/models` 按生成请求同样的规则逐个选账号（分档加 SWRR，排除禁用、冷却、耗尽与已试过的账号，不按模型过滤、无会话键）尝试，首个 2xx 的响应（状态码、头、正文）原样返回，不再访问其他账号；失败的账号换下一个，全部失败时原样返回最后一个失败账号的响应；没有可选账号时 503；某次尝试失败后发现客户端已取消则停止尝试、不写响应。生成请求只会发往列表里有该模型的账号（列表未知的账号不受限；都没有时交给账号返回 400）。细则见 `pool.md` 的「模型列表」与「按模型过滤」。单账号 `Service`（不经 Pool）只返回该账号自己的列表。
- 三种生成协议不自动互转，按模型的 `supported_endpoints` 选接口。模型列表可用时，生成前会校验模型与上游路径，不匹配返回 400：模型不在列表中（含非 chat 模型、`auto` 等）提示 `模型 "x" 不存在或当前账号不可用`，模型存在但不支持该路径提示 `模型 "x" 不支持 API 路径 /xxx`，均不转发生成请求（获取 session 和模型列表仍可能访问上游）；旧模型无该字段按 Chat Completions 处理。模型路径依次取：`/v1/models` 展示的模型的 `supported_endpoints`；`/models` 中未展示的 chat 模型（可手动指定）取其 `supported_endpoints`；其余（未知模型）视为不存在；列表不可用时模型交上游判断。
- 账号套餐与模型的 `billing.restricted_to` 不匹配时，即使模型策略为 `enabled`，列表也会隐藏它。模型列表可用时，手动请求套餐不符的模型会由该账号返回 400（`模型 "x" 不存在或当前账号不可用`），生成和条款接口都不会收到这次请求。套餐未知或名单为空时沿用普通的可见性与路径校验。
- 被拒模型隐藏：生成请求遇到上游 400 且正文是 JSON、其 `error.code` 为 `model_not_supported` 或 `error.message` 含 `requested model is not supported`（不区分大小写；`code`、`message` 不是字符串时忽略该字段）时，该模型会从 `/v1/models` 中隐藏 6 小时（仅保存在内存，重启后清空），400 原样返回客户端；其他位置的同样文本或非 JSON 正文不算。拒绝后发起的请求返回 2xx，且在途期间没有新的拒绝时，立即恢复显示；拒绝前发起的旧请求不会撤销新的拒绝。代码见 `service.go`、`models.go` 的 `refuse`/`unrefuse`/`isRefused`。
- 生成请求体最大 100 MiB。请求取消会传递给上游。下文列出可能触发请求改写、同账号重试或响应修复的情况，其他上游 HTTP 状态和响应保持原样。
- 上游报错有时会附上请求内容。判断模型拒绝、采样参数、长调用 ID、Gemini 图片上限或 Responses 失效项时，忽略错误消息中 `request payload`、`request body` 及其下划线或驼峰写法引出的对象或数组。标记后须有 `:` 或 `=`。失效项检查也跳过 JSON 中单独的 `request_body` 等回显字段。这样，回显中的报错不会触发重试或隐藏模型。这一步不修改返回给客户端的正文。代码见 `errorecho.go`。
- Chat 流兼容。仅 `/chat/completions` 的 2xx SSE 回复，在 `data:` 的 JSON 对象有顶层 `choices` 数组且缺少 `object` 时补上 `"object":"chat.completion.chunk"`。单行 JSON 立即发送，跨行 JSON 等到事件结束后检查。已有的 `object`（含 `null`）、注释、`[DONE]`、超过 1 MiB 的行或跨行片段，以及未完成的尾行原样发送。该流移除上游 `Content-Length`。代码见 `chatchunk.go`。
- 采样参数。Chat 和 Responses 请求 o 系列、GPT-5 及以上推理模型（排除带 `-chat` 的变体）时，开启推理会去掉顶层 `temperature` 和 `top_p`。显式指定 `none` 时保留。省略推理强度时，若模型在 `capabilities.supports.reasoning_effort` 声明了 `none`，则保留，否则去掉。Chat 依次读取 `reasoning_effort`、`reasoning.effort`、`output_config.effort`。Responses 读取 `reasoning.effort`，有 `reasoning` 对象时以输入中最后一项有效的 `configuration_update.reasoning.effort` 为准。
  - 三种协议都识别 400 或 422 的 JSON 错误，支持 `temperature`、`top_p`、`top_k`、`presence_penalty`、`frequency_penalty`。仅在明确拒绝时，才在同一账号和 session 上移除该字段重试。仅允许默认值也视作拒绝。上述推理模型一并去掉温度和 `top_p`。若前三项之一明确报 `is deprecated for this model`，一并去掉前三项。
  - 错误明确指定唯一数值（如 `temperature only 0.7 is allowed`）时，检查参数范围后用该值重试。普通值域错误不会触发新规则。仅在缺省或 `null` 也被拒时才为后续缺省请求补值。已记住的指定值遭拒时撤销该值，必要时恢复客户端原值重试。尝试指定值时如发生网络错误或同一字段再次被拒，向客户端保留首次拒绝。
  - 每个字段最多触发一次采样重试。仅在收到 2xx 且模型已在该账号的模型列表中时记忆规则，重启后清空。移除规则按账号、模型和推理状态（关闭、默认、开启）跨协议复用。Messages 先看 `output_config.effort`，缺失时看 `thinking.type`。指定值规则还区分接口，优先根据 `thinking.type` 或 `enable_thinking` 区分思考状态。代码见 `sampling.go`。
- 截断图片。三种协议在计算视觉请求头和 Gemini 图片上限前，检查消息、历史和工具结果中的内联图片。按文件内容检查 PNG、JPEG、GIF、WebP 的长度和结束标记，确认截断或 data URL 载荷为空时，原地替换成提示图片无法读取的文本块（Responses 用 `input_text`）。Responses 的 `input_image.image_url` 同时支持字符串和含 `url` 的对象，消息和工具输出共用此检查。完整图片保留原始写法。远程 URL、未知格式、文件头过短或无法识别的 base64 原样发送。代码见 `brokenimage.go`。
- Responses 流只对 `2xx` 且为 `text/event-stream` 的回复补事件、还原工具并统一输出项 ID。处理顺序如下。
  - 有的客户端依赖 `response.output_item.done` 才会执行调用。若上游发出 `response.completed` 且没有错误或未完成标记，服务依据已收到的增量、结束事件与 `response.output` 补上缺失的结束事件。函数调用要求参数是完整的 JSON 对象。自定义工具要求明确收到输入结束事件，或汇总项带有完整输入和 `completed` 状态。失败、中断、歧义或只收到未闭合参数的调用不会据此执行。
  - 消息与工具调用分开判断。某一类在流里完全没出现、只在汇总里列出时，才按顺序补这一类的开始、增量和结束事件。只补有文本的消息和具备名称、`call_id` 及完整参数的调用。同一个 `call_id` 只补一次。原流带 `sequence_number` 时相应顺延。
  - 工具还原后，按 `output_index` 把后续事件的 `item_id`、`item.id` 和终态汇总的 `output[i].id` 统一为 `response.output_item.added` 时的 ID，避免客户端重复展示同一项。类型不符时保留项自身的 ID。
  - 已完整且无需改写的事件、`[DONE]` 及没有空行结束的尾部保持原文。流式回复去掉 `Content-Length`。最多跟踪 4096 个输出项、4096 个未结束内容块。待补项累计数据或最终汇总超过 16 MiB、新增事件超过 32 MiB 时跳过补全。事件缓冲超过 64 MiB 后按原文转发剩余流。见 `responsesend.go`、`itemids.go` 和 `request.go`。
- 无工具时去掉 `tool_choice`：Copilot 的 `/responses` 对设置了 `tool_choice` 却没有声明工具的请求直接返回 400（如 Codex 压缩上下文的请求会去掉 `tools` 但保留 `tool_choice`）。因此转发到上游 `/responses` 的请求，顶层 `tools` 缺失、为 `null` 或空数组时去掉顶层 `tool_choice`；改写时重新编码 JSON（键顺序可能变化，数字与 `<`、`>`、`&` 保持原文）。`tools` 为非空数组或其他类型、请求体不是合法 JSON 对象时原样转发；Chat Completions 与 `/v1/messages` 不做此处理。代码见 `request.go` 的 `withoutLoneToolChoice`。
- 去掉 output token replay 的 `encrypted_content`：Codex 在 provider 名为 `OpenAI` 时开启 output token replay，请求顶层 `include` 会带 `output.encrypted_content`，`input` 中 message、function_call 等项会带 `encrypted_content`，Copilot 的 `/responses` 对此返回 400（`Invalid value: 'output.encrypted_content'`）；Codex 对非 OpenAI provider 本就会去掉这两样（只保留 reasoning 与 compaction 类项的 `encrypted_content`）。因此转发到上游 `/responses` 的请求：顶层 `include` 为字符串数组时，删除其中所有与 `output.encrypted_content` 精确相等的值（其余值保序，删空则去掉 `include` 键）；顶层 `input` 为数组时，删除对象项的顶层 `encrypted_content`，但 `type` 为 `reasoning`、`compaction`、`compaction_summary`、`context_compaction` 的项保留（缺 `type` 或 `type` 不是字符串的项照常删除）。改写时只重编码改动过的 `input` 项与顶层对象（键顺序可能变化，数字与 `<`、`>`、`&` 保持原文，未改动的项保留原文）。`include` 不是字符串数组时不改 `include`，`input` 不是数组时不改 `input`；两处都无改动或请求体不是合法 JSON 对象时整体原样转发；Chat Completions 与 `/v1/messages` 不做此处理。代码见 `outputreplay.go`。
- 规整输入项 id：Copilot 给输出项发的 id 可长达 450 字符（Base64，含 `+`、`/`，没有类型前缀），Codex 下一轮原样回传时，Copilot 会以空消息的 400 `{"error":{"message":"","code":"invalid_request_body"}}` 或 `string too long ... maximum length 64` 拒绝整个请求；别家厂商的 id 也可能含冒号等字符。因此转发到上游 `/responses` 的请求（在去掉 output replay 内容之后），只看顶层 `input` 数组中 `id` 为非空字符串的对象项：`id` 不超过 64 字节且只含 `[A-Za-z0-9_-]` 的不动；`type` 为 `reasoning` 且 `id` 含其他字符的整项删除（别家的 reasoning，其 `encrypted_content` 本服务也读不了）；否则 `id` 超过 64 字节时，`type` 缺失或属于 message、function_call、function_call_output、custom_tool_call(_output)、tool_search_call/output、computer_call_output、shell_call(_output)、apply_patch_call(_output)、mcp_approval_response、additional_tools、compaction 之类可省略 id 的删去 `id`，其余类型改为「类型前缀 + sha256 十六进制」截断到 64 字节（前缀：reasoning `rs_`、web_search_call `ws_`、file_search_call `fs_`、computer_call `cu_`、image_generation_call `ig_`、code_interpreter_call `ci_`、mcp_call `mcp_`、mcp_list_tools `mcpl_`、mcp_approval_request `mcpr_`；未知类型沿用 `id` 自带的前缀——第一个 `_` 在 1 到 4 字节内时——否则无前缀），同一 id 每次得到同一结果、不同 id 不会撞到同一结果；其余（不超过 64 字节但含其他字符）把每个其他字符换成 `_`。上述 `id` 规则与下方 `call_id` 配对兼容分别生效。改写时只重编码改动过的 `input` 项与顶层对象（键顺序可能变化，数字与 `<`、`>`、`&` 保持原文，未改动的项保留原文）；无改动、请求体不是合法 JSON 对象或 `input` 不是数组时原样转发；Chat Completions 与 `/v1/messages` 不做此处理。代码见 `inputitemids.go`。
- Responses 历史项兼容。Copilot 拒绝超过 64 字节的 `call_id` 以及 Codex 以 `type: "other"` 表示的未知历史项。转发前，从顶层 `input` 数组移除这些 `other` 项，并把直接对象项内超过 64 字节的字符串 `call_id` 改成原值的 SHA-256 小写十六进制摘要。相同的调用和输出 ID 始终得到相同摘要。其余历史项按原顺序保留。短调用 ID 和回复中的调用 ID 原样透传。这些规则也适用于失效项清理重试的请求。
- Chat 和 Messages 初次发送时保留长工具调用 ID。仅当 400 或 422 的错误明确指出 `input[n].id` 或 `input[n].call_id` 的 64 字节或字符集限制时，才对超过 64 字节的调用 ID 使用与 Responses 一致的摘要重试一次。Chat 成对处理 `tool_calls[].id` 与 `tool_call_id`，Messages 成对处理 `tool_use.id` 与 `tool_result.tool_use_id`。仅对当前账号列表内的模型，在请求成功后按账号、模型和协议记忆该限制。回复 ID 不变。见 `callids.go`。
- Gemini 模型的工具 schema 适配。Copilot 的 Gemini（背后是 Vertex）对部分工具 schema 返回 400 `invalid request body`。仅对 `/chat/completions` 且模型为 Gemini 的请求做以下四步处理。模型 ID 取最后一个 `/` 之后的部分，忽略大小写，以 `gemini` 开头或包含 `.gemini-` 均匹配。四步按顺序只更新 `tools` 数组，其余字节、数字原文及未转义的 `<`、`>`、`&` 保持不变。
  - Fit（`geminitools.go`）：在整个工具对象内任意深度（含 `default`、`examples` 里的数据，旧行为，与上游一致）删去 `required` 列出了其同级 `properties` 里没有的字符串条目（删空则去掉 `required` 键，非字符串条目保留）；同名工具（`function.name` 非空）只保留第一个。
  - Shapes（`geminishapes.go`）：只处理 `tools[*]` 的 `function.parameters`、`parameters`、`input_schema`（须是对象；`default`、`examples`、`enum`、`const` 里的数据不当作 schema）。把 Copilot 会拒绝的六种形状改写成最接近的 schema：无 `properties` 的对象补 `properties:{}`；分支同类型的 `anyOf`（`null` 除外）合并成一个 schema。父节点和分支的 `properties` 取并集，同名的字符串枚举也取并集。保留父节点已有的 `required`，按名称排序追加各分支共同要求的字段，跳过已有名称。可空的仍写成与 `null` 的 `anyOf`；有分支判断不出类型的 `anyOf` 整个去掉、保留 `description`（判断不出：分支没有字符串 `type`，也没有能推断类型的关键字 `properties`、`items`、全字符串 `enum`、字符串 `const`，包括布尔 schema 和目标里仍有 `$ref` 的 `$ref` 分支；分支的 `type` 写成数组但带有这些关键字时，推出的类型会覆盖它，可空性丢失；按分支顺序判断，先遇到类型不一致的联合保持原样；去掉联合后该节点之后由 Types 补类型，通常是 `string`）；数组上的 `enum` 挪到字符串 `items`，否则丢掉；根上的联合改成 `object`，`properties` 取各分支并集、不要求任何字段；`prefixItems`（或写成列表的 `items`）改成共用的一个 `items`，各位置不同则为它们的 `anyOf`。另有配套规则：互斥的对象联合（如 Codex 的 `create_thread.target`）同样折叠成一个对象，不改名为 `oneOf`，因为 Copilot 的 Gemini 对 `oneOf` 返回 200 却丢掉分支，模型会发出字符串；联合分支是本地 `$ref`（`#/$defs/…`、`#/definitions/…`）时先解析出它指向的 schema（拷贝；目标里还有 `$ref` 的不展开）再判断，每处 schema 最多写入 256 份 `$ref` 内联拷贝（`derefBudget`，用于限制放大倍数；丢弃拷贝的联合不扣），用尽后按解析不了的 `$ref` 处理；写在可空单分支联合旁的同级 `type` 去掉（联合旁的 `type` 会被拒绝），没有 `items` 的数组补 `items:{}`。客户端写的非根 `oneOf` 与可空联合保持原样。有改动时 `tools` 数组按键字母序重新编码。折叠分支时按 JSON 值去重。所有工具共享工作量上限，估算额度为 64 MiB 加 `tools` 字节数的 32 倍。序列化后丢弃的引用也计入，超限时保留进入 Shapes 前的输入。
  - 必填引用环（`geminirefs.go`）。按每个工具 schema 解析本地 `$ref`。保留经过可选属性、可空属性或允许空数组的递归。遇到必须无限展开的环，优先将环中的一个必填属性改为可选，其次去掉 `minItems`，再考虑去掉对应的 `additionalProperties` 或 `patternProperties` 条目，最后才删除引用。其他引用所指向的子树会保留。查找超出工作量上限时放弃该 schema 的环修复。
  - Types（`geminitypes.go`）：处理的 schema 位置同 Shapes。先去掉 Vertex 的 Schema 容纳不了的布尔 schema（`true` 当 `{}`，`false` 连同它所在的属性、分支、关键字去掉；布尔 schema 都由这一步处理）与 `x-` 关键字（名为 `x-…` 的属性是名字，保留）；去掉值为 `false` 的属性时同级 `required` 里的该名字也去掉，删空则去掉 `required` 键（偏离上游：Fit 已先运行，否则会留下它要避免的 400 条件）。把数组形式的 `type` 收敛为单个类型，优先采用列表中与关键字相符的类型，其次取首个非 `null` 类型。含 `null` 时补 `nullable:true`，保留已指定的 `nullable`。只有 `null` 的列表保持原样。再给缺 `type` 的节点就地在左花括号后补 `type`（其余字节含排版不动）：按取值（`enum`、`const`、`default`）、关键字（`properties` 为 `object`，`items` 为 `array`，`pattern` 为 `string` 等）或分支（`anyOf`、`oneOf`、`allOf`、本地 `$ref`）说出的类型，`null` 不算；分支类型不止一种或说不清的保持原样，什么都没说的是 `string`，根是 `object`，`not`、`if` 之下不补。补成 `object` 的裸节点（自己没有 `properties`，旁边也没有 `$ref`、`allOf`、`anyOf`、`oneOf`）一并补 `properties:{}`（偏离上游：Copilot 对没有 `properties` 的 `object` 返回 400，Shapes 在 Types 之前运行，处理不到这里新补的 `object`）。非根的 `anyOf`/`oneOf` 联合节点本身不补 `type`（联合旁的 `type` 会被拒绝），其分支照常补；根即使是联合也补。同一个工具内按引用目标和递归深度复用推断结果。每个节点最多新展开 256 次引用，超限时跳过该节点。补类型的工作量另按与 Shapes 相同的公式计算，用尽时保留已完成的类型列表归一化。
  代码见 `geminitools.go`、`geminishapes.go`、`geminirefs.go`、`geminitypes.go`。`jsontree.go` 提供带位置的 JSON 节点树。
- Gemini Chat 自由对象与任意值工具参数。服务先在原始 `tools[].function.parameters` 中沿 `properties` 和数组 `items` 识别自由对象、空 schema（`{}`）及只有说明性注解的 schema，在发送前将这些嵌套参数声明为带 JSON 文本提示的字符串。自由对象路径只还原 JSON 对象。任意值路径还原所有合法 JSON 值，包括数组、数字、布尔、`null` 和带引号的字符串。JSON 与 SSE 都按工具名和参数路径还原，回放时仅在工具仍声明同一路径时将值编码回字符串。工具根、联合、引用、元组以及带 `default` 等约束的节点不做该转换。
  - JSON 回复最多读取 16 MiB 进行还原，改写后更新 `Content-Length`。SSE 按 choice、调用索引组装对应参数，完整 JSON 到齐即可还原，按原事件顺序发送，无需等到 `finish_reason`。同一 choice 内，若带名称的新调用使用不同 ID 却复用了旧索引，分配未使用的索引，后续参数片段沿用新索引。单调用参数最多缓冲 256 KiB，待定窗口最多 1 MiB 或 3 秒，最多跟踪 1024 个未完成的匹配调用和 4096 个调用位置。超过限制、等待到期或上游截断、过滤时，停止还原待处理的参数，Chat 流仍按上文规则补齐缺少的 `object`。请求取消时尽力写出已读数据并关闭上游。错误响应和未知工具的参数照常透传。
- Gemini 图片上限。仅 Gemini 的 `/chat/completions` 在上游明确返回当前模型和上限的 400 时学习图片上限（`too many images: maximum allowed for model ... is ...`）。超限时先替换同一原始图片部件的历史副本为文本。仍超限时，按图片组最后出现的位置，从早到晚裁剪整组。保留最后一条 `user` 消息和其他请求字节。上限按账号和模型保存在内存，后续首发按已知上限处理。限额以内或单条最新 `user` 消息已超过上限时原样发送。遇到新上限时，从已适配、尚未裁剪的请求重新分组。拟合能满足上限且与首发不同才在同一账号和 session 上重试一次。代码见 `imagecap.go`。
- Responses 的自定义工具回复。客户端在本轮 `tools` 中声明 `type: "custom"`，上游却返回 `function_call` 时，将匹配的调用还原为 `custom_tool_call`。所有 Responses 模型都适用。非 Grok 模型的工具声明和历史照常发送，只匹配本轮声明的名称和 namespace 摊平名（`ns__name`，排除空 namespace 与 `functions`）。遇到重名歧义、已有 namespace 的函数调用、原生自定义调用或普通函数，保留上游调用。
  - 仅处理成功的 JSON 和 SSE 回复。把 `arguments` 换成 `input`，优先取字符串字段 `input`，也接受单独的 JSON 字符串或仅含一个字符串参数的对象（如 `{"code":"…"}`），其余形状保留参数原文。项 id 的 `fc_` 前缀改为 `ctc_`，保留 `call_id`。
  - SSE 在补齐缺失事件后先还原工具，再统一项 id。按 `output_index` 关联调用，事件缺少索引时用原始项 id 匹配。调用结束或索引被复用时清除对应记录。`response.function_call_arguments.delta` 和 `.done` 转为 `response.custom_tool_call_input.delta` 和 `.done`，同步更新 `event:` 行。增量只解码 `input` 字符串或独立字符串，未解码出文本的增量省略。其他单字符串参数等到完整参数事件或完整调用项时再提取。
  - `response.*` 事件的 `response.output[]` 与非流式 JSON 回复（顶层 `object` 为 `response`）的 `output[]` 同样还原。非流式 JSON 超过 16 MiB 时原样透传，改写后更新 `Content-Length` 并分块写出，每块 32 KiB。调用表只在当次请求内使用。代码见 `groktools.go`、`grokreply.go` 和 `itemids.go`。
- Grok 模型的工具适配：Copilot 前面的 Grok（如 grok-4.7，走 `/responses`）对自定义工具（`type: custom`，如 Codex 的 apply_patch、code mode 的 exec）、namespace 工具（如 `mcp__codex_app`）和参数根节点是 `anyOf`/`oneOf`/`allOf` 的 function 只回裸的 400/422（`422 Unprocessable Entity`），Codex 每个带工具的轮次都失败。因此仅对 `/responses` 且模型是 Grok（`model` 取最后一个 `/` 之后的部分，转小写后以 `grok` 开头；其他模型不做这一步请求改写）的请求，转发前改写，做法同 magpie：
  - 顶层 `tools` 里的 `custom` 当 `function` 发。原描述追加固定说明，`format` 为 grammar 时再附语法定义。`parameters` 为只含字符串 `input` 的对象。`namespace` 在原位置展开其内部的 `function` 与 `custom`，其他嵌套类型丢弃。其他顶层工具（如 web_search）不动。
  - 名字摊平为 `ns__name`。namespace 为空或 `functions` 时保持原名。超过 64 字节时取前 55 字节、下划线与 SHA-256 前 4 字节的十六进制。超过 1024 字节的 namespace 仅取首尾各 512 字节及原长度参与摘要。namespace 和工具名合计超过 256 字节时保留回复的摊平名，避免在每个输出里反复展开。
  - `function.parameters` 的根联合合并为 object。`allOf` 合并各分支，`anyOf` 和 `oneOf` 合并对象属性，只保留分支共同的必填字段。处理嵌套联合时保留原定义，同一层的重复引用先去重。单个工具最多展开 256 次联合分支引用，栈上的循环引用跳过。合并工作量估算上限为 64 KiB 加参数 schema 编码长度的 64 倍。超限后不再推断分支公共必填项，合并不完整的新增属性用空 schema 表示。
  - `tool_choice`：`custom` 或 `function` 对象改为 `function`，有 `namespace` 时名字摊平并删去 `namespace`；`allowed_tools` 对其 `tools` 每项同样处理；字符串形式不动。
  - 顶层 `input`：`custom_tool_call` 变 `function_call`（`arguments` 为 `{"input": 原 input}`，删去 `input`、`namespace`、`id`），`custom_tool_call_output` 变 `function_call_output`（删去 `id`），带 `namespace` 的 `function_call` 名字摊平并删去 `namespace`。
  - 改写时只重编码改动过的项与顶层对象（键顺序可能变化，数字与 `<`、`>`、`&` 保持原文，未改动的项保留原文）；没有可改的内容、请求体不是合法 JSON 对象时原样转发。改写后（namespace 摊平后 `tools` 可能为空，如里面只有 function 与 custom 之外的工具）再按上面「无工具时去掉 `tool_choice`」的规则清理一次，Copilot 对有 `tool_choice` 却没有 `tools` 的请求回 400。失效输出项清理重试的请求体基于改写后的请求体。
  - Grok 还会登记本次请求改写过的历史调用，即使本轮没有重新声明对应工具。自定义调用沿用上文的还原规则。namespace 内的普通函数还原原名和 `namespace`，缺少 `encrypted_function_args` 时补空数组，避免 Codex 把明文参数当作密文。
  - 不同步：tool search（`tool_search_call`）与 `additional_tools` 中的工具、magpie「自定义工具被拒后再学习」的机制（本项目只对 Copilot 的 Grok 固定改写）。
  代码见 `groktools.go`（请求改写）、`grokschema.go`（`objectRoot`）、`grokreply.go`（回复还原，`customInput`、`customStream`）。
- 失效输出项清理重试：Copilot `/responses` 的输出项 id（及 reasoning 的 `encrypted_content`）绑定在产生它的上游连接上，回放时若请求落到另一个账号或连接已变，上游返回 401 `input item does not belong to this connection`，或 400 `encrypted content ... could not be verified`（不区分大小写）。因此对上游 `/responses` 的此类响应，丢弃 `input` 中 `type` 为 `reasoning`、`item_reference` 的对象项，并删除其余对象项的顶层 `id`，在同一账号、session 与模型上重发一次（重发的请求体基于已去掉孤立 `tool_choice`、output replay 内容、规整过输入项 id 和 call_id、清理 `other` 并经 Grok 工具适配改写的请求体，重试成功的回复同样还原）。每个请求最多重试一次；无可清理内容或重试后仍失败时，返回上游响应：状态 401 改为 500（正文与头部不变，因服务前端对过多的 401 会封禁客户端 IP），400 保持不变；且不计账号错误、不冷却、不写风控记录（见 `pool.md`）。输出 Warn「上游拒绝了与连接绑定的输入项」，重试仍失败时再输出「清理输入项后上游仍拒绝」，均不含请求正文。Chat Completions 与 `/v1/messages` 不处理。代码见 `staleitems.go`。
- 不转发客户端认证信息、Cookie 和逐跳头；拒绝重定向及不在 GitHub/Copilot 白名单内的 session API 地址。
- 转发上游生成回复或上游错误时，过滤逐跳头、`Set-Cookie`、`Clear-Site-Data`、`Service-Worker-Allowed`、`Refresh`、上游页面策略与 `Access-Control-*`。设置 `Content-Security-Policy: sandbox` 和 `X-Content-Type-Options: nosniff`，避免浏览器把上游返回的 HTML 当作本站页面执行。
- 生成请求体必须是包含非空字符串 `model` 的 JSON 对象。直接使用单账号 `Service` 时先校验请求体，再获取 session；实际部署使用的 `Pool` 会先读取一次请求体取 `model` 与会话键（`model` 用于按模型过滤账号，无效时不过滤）、选账号并获取 session，再交给 `Service` 校验。因此无效请求仍可能访问上游，所有账号 session 获取失败时返回最后一次 session 错误，并按既有规则处理冷却和风控，而不是返回 400。
- `model` 键按 `encoding/json` 的规则不区分大小写匹配（如 `Model` 也被接受）。除本节列出的兼容处理外，服务原样转发请求体。
- 开启会话亲和时，生成请求无法得到会话键（没有显式会话 ID，也没有 user 消息，含请求体不是合法 JSON 对象的情况）返回 500，响应体为 `{"error":{"message":"无法计算模型缓存 key","type":"copilot_proxy_error"}}`，不选账号、不访问上游。规则见 `session-affinity.md`。

## 上游请求头与消息解析

消息解析只在请求体上做字节级扫描，不把整个请求体解析成通用对象；`X-Initiator`、`Copilot-Vision-Request`、与会话亲和键共用这套规则（代码见 `request.go`、`jsonscan.go`）。

- `X-Initiator`：取 `messages` 数组的最后一个对象项；`messages` 没有任何元素时，取 Responses 的 `input` 数组（即使为空）。该项的 `role` 为 `user`，且 `content` 不是"只含 `tool_result` 的内容块数组"时为 `user`，否则为 `agent`。两者都不是数组时，`input` 为字符串得 `user`，其余得 `agent`。
- `Copilot-Vision-Request: true`：请求体是合法 JSON，且任意深度的对象中键 `type` 的字符串取值为 `image`、`image_url` 或 `input_image` 时发送。键与取值按解码后的内容比较（`\u` 转义同样生效），取值大小写敏感；非法 JSON 不发送。
- 已接受的语义变化（与按通用 JSON 解析的旧实现不同）：
  1. 数组中的非对象元素（数字、字符串、`null` 等）被跳过，例如 `messages:[{"role":"user"},1]` 的 `X-Initiator` 为 `user`；
  2. 字段类型错误的消息或内容块整项按无效处理并跳过，例如 `"role": true` 的消息、`"text": 5` 的内容块，不影响同一数组中的其他项；这会影响 `X-Initiator` 与会话亲和键。例如 `messages:[{"role":"user","content":"a"},{"role":true}]` 的 `X-Initiator` 为 `user`；
  3. 重复的 `type` 键只要任一次出现的取值为图片类型即判为图片。通用解析只保留最后一个值，这里从严判断，避免用重复键绕过图片检测。
