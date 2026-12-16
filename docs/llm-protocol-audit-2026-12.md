# LLM 协议适配审计：Anthropic / OpenAI / DeepSeek（2026-12-15）

范围：`drivers/llm/anthropic.go`（Anthropic Messages API，同时用于 DeepSeek `/anthropic` 兼容端点）、`drivers/llm/openai_official.go`（OpenAI Chat Completions，同时用于 DeepSeek 与 opencode 等 OpenAI 兼容端点）、`drivers/llm/config.go` 内置默认 provider。

依据：各家官方文档（链接见每条）。证据等级：
- **一手**：Anthropic 部分全部经官方文档工具直接读取；D1、O1 的核心句以及 Anthropic `stop_reason` 取值表已逐字复核。
- **转述**：OpenAI / DeepSeek 的其余条目由子代理抓取文档后转述得出，未逐字复核。
- **需实测**：标「需实测」的条目请先探针验证再改代码。

**优先级口径**：rnix 是通用项目，三家协议都必须完整支持，**不以某个部署当前是否用到来降级**。优先级只按问题的严重程度排：P0 是调用直接失败，或者配置值已失效；P1 是行为错误、信息静默丢失；P2/P3 是弃用项和次优项。（附注：审计时本机配置未使用 anthropic driver，也没有直连 OpenAI，这只说明问题为何没在本机暴露，不影响优先级。）

## 0. 结论速览（按优先级）

| # | 优先级 | 协议 | 问题 | 影响 |
|---|---|---|---|---|
| D1 | **P0（已修复）** | DeepSeek | 内置默认 + 全局配置 + 项目 `ds` 的模型 `deepseek-v4-flash` 已于 2026-09-10 退役，目前仅「临时」路由到 V4.1 Flash，无截止日期 | 路由一撤即全量 404；所有用默认配置的用户受影响 |
| A1 | **P0** | Anthropic | 设了 effort 却不设 `thinking:{type:"adaptive"}`；Opus 4.6/4.7/4.8、Sonnet 4.6 默认**不思考** | effort 在这些模型上控制不了思考深度 |
| A2 | **P0** | Anthropic | `budget_tokens` 回退路径在 Claude 4.7+ 返回 400；DeepSeek `/anthropic` 则直接忽略它 | 回退路径对新模型是故障、对 DeepSeek 是空操作 |
| A3 | **P1** | Anthropic | Claude 5.x「思考块前缀校验」与 rnix 改写历史/动态 system prompt 冲突 | Fable 5.2 必 400；Opus/Sonnet/Haiku 5.5 可能 400 或静默喂入失效推理 |
| O1 | **P0** | OpenAI | GPT-5.4+ 在 Chat Completions 上「工具调用 + effort≠none」不受支持；GPT-6 Astra / 6.1 Sol 在 Chat Completions 上不支持 function calling | 直连 OpenAI 新模型的 agent loop 不可用（仅当用户真的直连 OpenAI 时） |
| X1 | **P1** | 全部 | Anthropic / OpenAI 驱动都不填 `StopReason`（只有 claude-cli 填） | 截断（`max_tokens`/`length`）、`refusal`、DeepSeek `insufficient_system_resource` 全部不可见 |
| X2 | **P1** | 全部 | SDK 严重落后：`anthropic-sdk-go` v1.36.0 → v1.84.0；`openai-go/v3` v3.29.0 → v3.111.0（v4.9.0 为新大版本）；`go.mod` 把二者误标为 `// indirect` | v1.36 **已有** adaptive / `display` 类型（A1 不依赖升级），但**没有** `block_binding`（A3 方案 a 依赖升级或 raw JSON） |
| X4 | P3 | Anthropic | 400 分支只要消息含 `context` 或 `token` 就判为 `ErrContextLength` | `max_tokens`/`budget_tokens` 参数错误会被判为不可重试并映射为 `ErrResourceExhausted`（`kernel/reason.go`）；A3 的前缀校验 400 识别必须排在这个匹配之前 |
| A4 | P2 | Anthropic | 默认 `max_tokens` 4096，而思考 token 计入其中 | 常开思考的模型易 `stop_reason:max_tokens` 截断 |
| D2 | P2 | DeepSeek | 思考模式下 `tool_choice` 为 required/具名/`any`/`tool` → 400；`redacted_thinking` 不支持 | 当前未发 `tool_choice`、DeepSeek 不产出 redacted，**暂无触发**，作为约束记录 |
| D3 | P2 | DeepSeek | base URL 文档只写 `https://api.deepseek.com`，未提 `/v1`（内置默认用 `/v1`） | 需实测；建议对齐文档 |
| D4 | P3 | DeepSeek | 回传的额外字段 `reasoning`（为 OpenRouter/GLM 准备）DeepSeek 文档未提及 | 目前生产可用，但属未文档化行为，需实测确认不会 422 |
| O2 | P2 | OpenAI | 发送已弃用的 `max_tokens`（o 系列不兼容），应为 `max_completion_tokens` | 直连 OpenAI 推理模型可能被拒；**但 DeepSeek 文档只认 `max_tokens`，不能一刀切替换** |
| O3 | P3 | OpenAI | 未读 `completion_tokens_details.reasoning_tokens`、未设 `prompt_cache_key`、429 靠 body 文本分类 | 观测偏差 / 旧模型缓存命中率偏低 / 分类脆弱 |
| X3 | P3（✅ 已修复，见文末联调） | OpenAI 驱动 + VFS | content 为空时把 reasoning 拷进 content：非流式在 `convertCompletion`，流式在 `vfsfile.go`（`finalContent == ""` 分支），两路一致 | 回传时 reasoning 同时出现在 `content` 和 `reasoning_content` 中，在 DeepSeek 上浪费上下文。需实测确认实际发生频率（带工具调用时 content 常为空） |

---

## 1. Anthropic（Messages API）

### A1 effort 未配 adaptive thinking — P0

现状：`buildParams` 只设 `params.OutputConfig.Effort`，不设 `params.Thinking`（`drivers/llm/anthropic.go` 的 `switch effort := d.resolveEffort(req)` 分支）。

官方：按模型默认值，Opus 4.6 / 4.7 / 4.8、Sonnet 4.6 思考默认 **Off**；Opus 5、Sonnet 5、Sonnet 5.5、Haiku 5.5 默认 On；Opus 5.5 / Fable 5.x 常开。effort 只在 adaptive 模式下才是思考深度的主控（[Troubleshooting thinking](https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting)、[Effort](https://platform.claude.com/docs/en/build-with-claude/effort)）。

建议：effort 非空时同时发 `thinking:{type:"adaptive"}`。当前 SDK v1.36 已提供该类型和 `display`，不需要先升级 SDK。注意以下两点：
- Claude 4.5 及更早只支持 extended thinking，发 `adaptive` 会 400。可按「effort 透传」哲学让 API 自己报错，或者为 provider 加一个显式开关（如 `thinking_mode: adaptive|enabled|omit`），但不要按模型名做白名单。
- DeepSeek `/anthropic` 把 `adaptive` 当作 `enabled` 处理（DeepSeek [anthropic_api](https://api-docs.deepseek.com/guides/anthropic_api)），对它无害。
- 部分模型 `display` 默认为 `"omitted"`，即思考块 `thinking` 字段为空、只有 `signature`。rnix 若要在 dashboard 显示推理，需要显式发 `display:"summarized"`。空块仍须原样回传（现有实现已无条件回传，正确）。

### A2 `budget_tokens` 回退路径 — P0

官方：`thinking.type:"enabled"` + `budget_tokens` 已废弃；**Claude 4.7 及以后直接 400**（`"thinking.type.enabled" is not supported for this model`）；4.6 仍可用但已废弃；4.5 系列只支持它（[Extended thinking](https://platform.claude.com/docs/en/build-with-claude/extended-thinking)）。

DeepSeek：`/anthropic` 端点**忽略** `budget_tokens`；思考靠 `thinking.type` 和 `output_config.effort`（low/high/max）。

这意味着：`WithAnthropicThinkingBudget` 的注释说它「被认为 DeepSeek V4 必需」，与官方文档相矛盾。DeepSeek 真正需要的是 `thinking:{type:"enabled"}`（而它默认就开思考）以及回传 thinking 块，后者已实现。

建议：把 `thinking_budget` 降级为「仅 Claude 4.5 系列的遗留开关」，在注释和 `docs/reasoning-effort.md` 中写清楚；同时更新那段 UNVERIFIED 注释，写明官方文档已给出答案。

### A3 思考块前缀校验 vs rnix 的历史改写 — P1

官方：Fable 5.2 / Mythos 5.x / Opus 5.5 / Sonnet 5.5 / Haiku 5.5 的 `signature` 绑定了产出时的前缀（`system` + `tools` + 之前所有消息）。只要前缀变化，回传的思考块就失效：Fable 5.2 返回 400（`bound to a different conversation`），5.5 系列「可能 400，也可能不报错、把失效推理喂给模型」（[Prefix checks](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks)）。

rnix 中会改变前缀的写入点：
1. **system prompt 非冷冻 section**：`backpressure`（分档变化）、`loaded_skills`（`cached=false`，specialize 时变化）。`kernel/sections.go`
2. **Story 69.4 就地擦除**：冷区 tool result 正文被替换为 `DefaultPrunePlaceholder`，即「更早消息被修改」。
3. **compact**：总结旧轮次并保留最近轮次，其中的 thinking 原样保留，属于官方点名的失败场景。
4. **tools 列表变化**：specialize 改变 `AllowedDevices`、MCP 延迟挂载。

官方给的出路：
- (a) 发 beta 头 `thinking-binding-controls-2026-08-01` 并设 `thinking.block_binding.prefix_mismatch_behavior:"drop_block"`（官方建议只在出错后对该会话启用，不要全局打开）；
- (b) 改写历史后剥离被改写点之后的 thinking 块；
- (c) 改为追加式：动态信息放进 `messages` 尾部的 mid-conversation `system` 消息。

需要注意 `convertMessagesToAnthropic` 目前对 `role:"system"` 消息是 `continue` 直接丢弃，(c) 需要连同这一点一起改。

建议的最小落地顺序：
1. 在 `classifyError` 中识别 400 `bound to a different conversation`，对该进程改用 (b) 剥离 thinking 后重试；
2. 在 69.4 擦除和 compact 写回时，同步清除被改写点之后的 `ReasoningBlocks`；
3. 中期评估把 backpressure 移出 system prompt。它在 69.1 时已因缓存问题被调查过，这里属于同一类「前缀内放动态内容」的问题，只是代价从缓存未命中升级成 400。

只用 DeepSeek `/anthropic` 时不受影响：DeepSeek 不做签名校验。

### A4 默认 `max_tokens` 4096 — P2

官方：思考 token 计入 `max_tokens`。xhigh/max 档建议从 64k 起步，Sonnet 5.5 做 agentic coding 时建议 128k 并使用流式。DeepSeek 思考模式的默认输出为 64K，max 档为 128K。4096 很容易在思考阶段就被耗尽，返回 `stop_reason:"max_tokens"`。

建议：effort 或 thinking 生效时提高默认值（例如 32k），或者要求在 providers.yaml 中显式配置。同时配合 X1 让截断可见。

### Anthropic 侧已确认无需改动的部分
- thinking → text → tool_use 的块顺序，以及 thinking/redacted_thinking 的无条件原样回传：符合官方要求。
- effort 原样透传：官方取值为 low/medium/high/xhigh/max，xhigh 仅部分模型支持，与透传约定一致。
- cache_control 共 3 个断点（system、最后一个 tool、倒数第二条消息），不超过 4 个的上限。DeepSeek 会忽略它们，无害。
- 不发 `tool_choice`：避免了「强制 tool_choice 时不产出 thinking」的问题，也避开了 DeepSeek 思考模式下 `any`/`tool` 返回 400 的约束。

---

## 2. OpenAI（Chat Completions）

现状：只用 `client.Chat.Completions.New/NewStreaming`。

### O1 Chat Completions 的工具 + 推理限制 — P0

官方：「Starting with GPT-5.4, Chat Completions does not support tool calling with `reasoning_effort` values other than `none`」；GPT-6 Astra / 6.1 Sol 在 Chat Completions 上不支持 function calling（[Migrate to Responses](https://developers.openai.com/api/docs/guides/migrate-to-responses)、[Reasoning](https://developers.openai.com/api/docs/guides/reasoning)）。Chat Completions 本身仍受支持、没有下线日期，但它没有跨轮回传推理的通道；推理项保留和 `encrypted_content` 只存在于 Responses API。

建议：**新增 Responses API driver**（例如 `driver: openai-responses`），作为直连 OpenAI 的主路径；Chat Completions 驱动继续服务 DeepSeek、opencode 等兼容端点。在新驱动落地前，先在 `docs/reasoning-effort.md` 中注明「openai driver 直连 GPT-5.4+ 时，effort 必须为 none 才能使用工具」。

### O2 `max_tokens` 已弃用 — P2

官方：`max_tokens` 已被 `max_completion_tokens` 取代，且与 o 系列不兼容（[API reference: chat](https://developers.openai.com/api/reference/resources/chat)）。**但 DeepSeek 文档只定义了 `max_tokens`**（1–393216）。所以不能全局替换，可选做法：
- 在 provider 级加开关（如 `max_tokens_field: max_completion_tokens`），默认保持 `max_tokens`；或者
- 随 O1 的 Responses driver 一起解决（Responses 使用 `max_output_tokens`）。

### O3 其他次优项 — P3
- `completion_tokens_details.reasoning_tokens` 未读取（DeepSeek 也提供），导致成本和观测里缺少推理 token 的拆分。
- 未设 `prompt_cache_key`：对 GPT-5.6 之前的模型会降低缓存路由命中率；5.6+ 由服务端自动路由。
- 429 靠 body 文本分类：官方要求看 `error.code` / `error.type`。`insufficient_quota`（含 `credit_balance_exhausted` 等）重试无效，`rate_limit_exceeded` / `slow_down` 可退避重试。`*openai.Error` 可以直接拿到结构化字段。
- `reasoning_effort` 的官方取值已增加 `max`，CLAUDE.md 中 Reasoning Effort 表的 openai 行应补上。
- 流式 `include_usage` 的 usage chunk 在流中断时可能丢失；现有代码在 `TotalTokens==0` 时 usage 为 0，可以接受，但值得在观测上标注。

---

## 3. DeepSeek（OpenAI 兼容 + Anthropic 兼容）

### D1 模型 ID — P0

官方（[Models & Pricing](https://api-docs.deepseek.com/quick_start/pricing)、[Updates](https://api-docs.deepseek.com/updates)）：
- 在售模型：`deepseek-flash`（2026-12-14 起由 V4.1-Flash-1214 提供服务，1M 上下文，最大输出 384K，并发 2500）和 `deepseek-v4-pro`（1M 上下文，并发 500）。
- `deepseek-v4-flash`：2026-09-10 退役，目前「临时」路由到 V4.1 Flash。
- `deepseek-chat` / `deepseek-reasoner`：2026-07-24 已停用。

需要修改的位置：
- `drivers/llm/config.go` `DefaultProvidersConfig`：`DefaultModel` 和 `Models` 的键改为 `deepseek-flash`，保留 `deepseek-v4-pro`。
- 项目 `.rnix/providers.yaml` 的 `ds` provider（opencode 那一路以 opencode 自己的模型名为准，需另查），以及全局 `~/.config/rnix/providers.yaml` 的 `deepseek` provider（同样是 `deepseek-v4-flash` + `/v1`）。
- 相关测试（如 `atdd_75_2_default_config_openai_driver_test.go`）以及文档示例。

### D2 思考模式约束（记录，暂无触发）

官方（[Thinking mode](https://api-docs.deepseek.com/guides/thinking_mode)、[Tool calls](https://api-docs.deepseek.com/guides/tool_calls)、[Anthropic API](https://api-docs.deepseek.com/guides/anthropic_api)）：
- 思考默认开启；`reasoning_effort` 的取值为 none/low/high/max，其他值会被映射：minimal→low，medium/xhigh→high。`"max"` 合法。
- **请求带 tools 时，之前所有 assistant 轮次的 `reasoning_content` 必须完整回传，否则返回 400**。现有实现每轮都回传，符合要求。但要注意：69.4 擦除和 compact 不能把 assistant 的 `Reasoning` 清空。这一点与 A3 的建议方向相反，**两条改动必须按 driver 区分处理**。
- （推断，未读内核代码逐一核实）A3 所说的 tools 列表变化来自 specialize 改 `AllowedDevices` 以及 MCP 挂载；69.4 擦除和 compact 后 `ReasoningBlocks` 仍随 assistant 消息回传。
- 思考模式下 `tool_choice` 为 required 或具名函数会返回 400；`/anthropic` 端点上 `any`/`tool` 会返回 400，`redacted_thinking` 不支持，`cache_control` 被忽略，`temperature` 固定为 1.0。
- `finish_reason` 新增 `insufficient_system_resource`、`aborted` 两个值，配合 X1 处理。
- 排队期间，非流式响应会返回空行、流式响应会返回 `: keep-alive`；10 分钟内未开始推理就断开连接。SDK 能处理这些内容；idle timer 会被 keep-alive 重置吗？流式路径的 `idle.Reset()` 只在 `stream.Next()` 产出事件时触发，SSE 注释不会产生事件，**排队超过 idle timeout（默认 5min）会被我们自己判为超时**，需实测确认。
- 错误码 402 表示余额不足，属于终态。驱动层目前没有任何 402 处理，走通用 `default` 分支，到内核后映射为 `ErrDriver`；是否会被重试取决于 `kernel/reason.go` 的子串兜底，这一点未逐一核实。建议在驱动层映射到与 `insufficient_quota` 相同的 quota 类，以便触发 73.3 的配额挂起。

### D3 base URL — P2
官方文档只写了 `https://api.deepseek.com`（Anthropic 兼容端点为 `/anthropic`，Beta 功能用 `/beta`）。内置默认的 `/v1` 文档未提及，历史上可用，建议对齐文档。

### D4 额外回传字段 `reasoning` — P3
DeepSeek Chat Completions 文档没有提到 assistant 消息上的 `reasoning` 字段。现网能用，说明目前被忽略了，但这是未文档化的行为。建议做一次探针测试，或者改为按 provider 只发对应的拼法。

---

## 4. 跨协议

- **X1 StopReason**：Anthropic 应映射 `msg.StopReason`（官方 7 个值，已逐字复核：`end_turn`/`max_tokens`/`stop_sequence`/`tool_use`/`pause_turn`/`refusal`/`model_context_window_exceeded`，见 [Stop reasons](https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons)），OpenAI/DeepSeek 应映射 `choices[0].finish_reason`（`stop`/`length`/`tool_calls`/`content_filter`/`insufficient_system_resource`/`aborted`）。`LLMResponse.StopReason` 和 `StreamEvent.StopReason` 字段已经存在，只是没有填。
- **X2 SDK 升级**：
  - `anthropic-sdk-go` 升到 v1.84.0 属于同一大版本内。需要它来获得 adaptive thinking、`display`、`BetaThinkingBlockBindingParam` 等类型。
  - `openai-go` 先升到 v3.111.0（同一大版本，v3.67.0 起遵守 `Retry-After`，v3.33.0 起默认 HTTP client 带超时，需确认不与我们的 idle timer 冲突）。注意 v3.86.0 在 minor 版本里有破坏性改动，但只涉及我们没用到的 Decisions/Live。v4 改了 import 路径并删除了 Assistants，可以等 Responses driver 时再升。
  - 顺手执行 `go mod tidy`，修正 `// indirect` 标记。

## 5. 建议的落地拆分（供 create-story 参考）

1. **Story A（P0，✅ 已完成）**：DeepSeek 默认模型改为 `deepseek-flash`（内置默认、全局与项目 providers.yaml 都要改；用户级配置文件需由用户自行修改），base URL 对齐文档，402 归入 quota 类。
2. **Story B（P0）**：effort 生效时发 `thinking:{type:"adaptive"}`（`display` 可配置）；`thinking_budget` 降级为 4.5 遗留开关并修正注释；提高默认 `max_tokens`。
3. **Story C（P1）**：两个驱动填充 StopReason，内核对截断/refusal 做可观测处理。
4. **Story D（P1）**：Anthropic 思考块前缀校验的防护（识别 400 → 剥离 thinking 后重试；擦除/compact 时按 driver 区分处理 ReasoningBlocks 与 DeepSeek 的 `reasoning_content`）。
5. **Story E（P1）**：升级 openai-go 到 v3.111；`max_completion_tokens` 开关；`reasoning_tokens`；结构化 429 分类。
6. **Story F（P0）**：新增 OpenAI Responses API driver（含推理项和 `encrypted_content` 跨轮回传、`max_output_tokens`），先做设计 spike 再实现。

需实测的探针：DeepSeek `/v1` 是否可用、额外的 `reasoning` 字段是否会 422、排队 keep-alive 与 idle timeout 的交互。

## 6. 落地进展（Epic 79）

| 条目 | 状态 | 落地 |
|---|---|---|
| D1 / D3 | ✅ | `8bd579c`：默认模型改为 `deepseek-flash`，base URL 去掉 `/v1`，402 归入 quota 类 |
| A1 / A2 / A4 | ✅ | Story 79.1 `c960671`：`thinking_mode` 透传；按 effort 推导 adaptive；`display` 默认 summarized；开思考时默认 32000 / 16000 |
| X1 | ✅ | Story 79.2 `17a129d`：三个 HTTP 驱动原样上报停止原因，写入 `steps.jsonl`，异常时发 `StopReason` 事件（只观测，不改行为） |
| X2 / O2 / O3（429 部分） | ✅ | Story 79.4：见下文 |
| O3（`reasoning_tokens`） | ✅ 单步 | Story 79.6 `a0b52ed`：OpenAI Chat / Responses / Anthropic / Gemini / codex-cli / claude-cli 的推理 token 数逐步写入 `steps.jsonl`，Meta lens 显示，只作观测、不并入合计。进程级累计未做；Gemini 口径与 claude-cli 是否转发未逐字核实（见 CLAUDE.md） |
| A3 | ✅ 检测 + 主动 drop_block / 「只追加」改造未做 | Story 79.3 `81392dc`：400 后为该进程置 drop_block 闩锁（跨 resume 保留），compact 同样恢复，可选 `thinking_binding: error` 严格模式。Story 79.7：内核按请求指纹检测自身的前缀改写（含 resume），在支持 binding 控制的端点且思考为 adaptive 时主动发 drop_block，免去 400 往返，也避免 5.5 静默消费失效推理。生效范围与「只追加」改造的遗留见 CLAUDE.md 与 deferred-work |
| O1 | ✅ | Story 79.5a `800cec2`：`driver: openai-responses`（无状态 `store:false`、流内错误映射、不完整流检测）；Story 79.5b：工具调用 + 推理项（含 `encrypted_content`）按原顺序原样回传 |

**Story 79.4 实测发现**（已修复）：
- openai-go 自 v3.67 起，`(*apierror.Error).Error()` 只返回 `OpenAI API error: <code> <status>`，**不再带响应体**。直接升级会造成两处回归：
  - 429 额度耗尽被误判为可重试的 throttle；
  - 400 上下文超长识别失效。
- 修复方式：驱动改为把结构化的 `Type` / `Code` 和 `RawJSON()` 拼回证据文本。anthropic-sdk-go v1.84 的 `Error()` 仍然带响应体，已加回归测试锁住这个前提。
- 两个 SDK 默认都会重试 2 次，openai-go 新版还会按 Retry-After 等待，和内核 Epic 73 的重试链叠加。现在 429/503/529 由中间件打上 `x-should-retry: false`，直接交给内核处理。5xx 和网络错误保留 SDK 的退避重试：compact、intent、fallback 这些调用点没有内核重试，内核的瞬时重试也是零延迟的。
- openai-go v3.111 遇到 `{"error":"<字符串>"}` 等非对象的 `error` 会丢失 HTTP 状态码。已加中间件修正，raw capture 仍记录原始字节。
- openai-go v3.111 默认用 `http.DefaultClient`，`RequestTimeout` 为 0，与 rnix 的 idle timer 不冲突（实读 `internal/requestconfig/requestconfig.go`）。

## 真实端点联调（2026-12-16，Claude 官方 API）

provider `claude-api`（`driver: anthropic`，`claude-sonnet-5-5`，effort medium / high）：

| 项 | 结果 |
|---|---|
| 连通与鉴权（`rnix doctor --probe`） | ✅ |
| adaptive thinking + `display: summarized` + `output_config.effort` 请求形态 | ✅ API 接受 |
| 停止原因（`tool_use` / `end_turn`）落盘 | ✅ |
| 推理 token（`output_tokens_details.thinking_tokens`）落盘 | ✅ |
| 工具调用跨轮回传 | ❌→✅ 发现并修复缺陷：`tool_use.input` 被编码成 base64 字符串，工具循环第二个请求必 400（`0e7b239`，自驱动创建起即存在） |
| 带签名的思考块跨轮回传 | ✅ API 接受 |
| Story 79.7：resume 后主动 `drop_block` | ✅ beta 头被接受；API 报告丢弃 1 个 `prefix_binding_mismatch` 块，无 400；内核发 `prefix_rewritten` + `dropped` 事件 |

仍未在真实端点验证：compact 请求的 `drop_block`、79.3 的 400 闩锁恢复（需要 Fable 5.2 才会稳定触发）、「`drop_block` 只丢失配块、保留匹配块」、OpenAI Responses 驱动、DeepSeek。

## 真实端点联调（2026-12-16，DeepSeek 官方 API）

provider `ds`（项目级，`driver: openai`，`deepseek-flash`，`reasoning_effort: max` 开启思考模式）与全局 `deepseek`：

| 项 | 结果 |
|---|---|
| 连通与鉴权（base URL 不带 `/v1`，即 D3） | ✅ |
| 思考模式 + 多步工具调用，`reasoning_content` 每轮回传 | ✅ |
| 额外回传字段 `reasoning`（D4） | ✅ 无 422 |
| 推理 token（`completion_tokens_details.reasoning_tokens`）、停止原因、缓存命中落盘 | ✅ |
| X3：工具调用轮把 reasoning 回填进 content | ❌→✅ 实测确认存在：同一段推理回传了三遍（`content` / `reasoning_content` / `reasoning`），模型会把它当成已对用户说过的话。改为只在**无工具调用**时回填（只有推理的最终回答仍回填，避免空答案），非流式与流式两处同改；复测 content 为空、API 正常 |

DeepSeek `/anthropic` 端点（curl 直连，`deepseek-flash`）：
- `thinking: {type: adaptive, display: summarized}` + `output_config.effort`：✅ 接受，返回带 `signature` 的 thinking 块与正文，`usage.output_tokens_details.thinking_tokens` 有值。
- `thinking: {type: enabled, budget_tokens}`：✅ 同样接受（与官方 Claude 4.7+ 拒绝 budget 不同）。
- 未测 binding beta 头 / `block_binding`：79.7 的门控本就不对兼容端点发送。
