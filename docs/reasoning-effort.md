# Reasoning Effort 配置（Epic 55）

Rnix 支持通过 `providers.yaml` 为每个 provider 配置 **reasoning_effort**，统一控制推理强度。这是行业（OpenAI/Anthropic/Gemini 最新模型）已收敛到的离散 effort/level 语义，用于取代正在 legacy 化的 `thinking_budget`。

## 解析优先级链（四级兜底）

effort 的最终生效值在 spawn 时按以下顺序解析，与 `model` 同构（`kernel/spawn.go`）：

| 级别 | 来源 | 入口 | 说明 |
|------|------|------|------|
| 1（最高） | per-spawn override | CLI `--reasoning-effort`（`rnix -i`、`rnix run` 等）、AgentShell `spawn --effort=`、compose.yaml 的 `reasoning_effort` | 归一到 `opts.ReasoningEffort`，单次生效 |
| 2 | **agent 清单默认** | `lib/agents/{name}/agent.yaml` 的 `models.reasoning_effort` | 该 agent 的「思考强度」身份默认值 |
| 3 | driver 实例默认 | `providers.yaml` 的 `reasoning_effort` | 该 provider 实例的兜底值 |
| 4（兜底） | 透传 `""` | — | 不下发该字段，落到 API/CLI 原生默认 |

高级别非空即胜出、跳过低级别；全空才落到下一级。

> ⚠️ **「事实地板」陷阱**：`providers.yaml` 的 `reasoning_effort` 一旦设值，就成为该 provider 的**事实地板**——当 per-spawn 与 agent.yaml 都没指定时，生效值是这个 provider 值，而**不是** API/CLI 原生默认（第 4 级只在前三级全空时才到达）。若想让某个 agent 显式回到「原生默认」，目前没有「清空」语义（空字符串=未设置=继续向下兜底），只能不在任何一级配置该 provider 的 effort。

### agent.yaml 配置示例

```yaml
# lib/agents/deep-reasoner/agent.yaml
name: deep-reasoner
models:
  provider: openai-high
  preferred: gpt-5.1
  reasoning_effort: high        # 此 agent 默认高强度推理；小写/大写规则同 provider（见下方陷阱）
```

同样**纯透传**：rnix 不校验/不映射/不转大小写。为使用 gemini provider 的 agent 配 `reasoning_effort` 时必须写**大写**（如 `HIGH`），与 providers.yaml 的 Gemini 规则一致。

## 透传语义（重要）

`reasoning_effort` 是**纯透传**字段：

- rnix **不校验、不映射、不维护规范等级集**——你写什么就原样下发给底层 API/CLI。
- 写错的值由底层自行报错或降级（各家有自己的降级策略，如 Claude 回退到 ≤ 请求值的最高支持档）。
- 三个 SDK（OpenAI/Anthropic/Gemini）的 effort 字段均为开放 `string` 类型且无运行时校验，因此 **`xhigh`（OpenAI gpt-5.1-codex-max+）及厂商未来新增等级无需升级 rnix 即可透传**。
- `""`（空，默认）= 不设置，行为与未配置时完全一致（零回归）。

## 各 driver 支持形态对照

| Driver | 机制 | 已知取值 | 备注 |
|--------|------|----------|------|
| `openai` | API 参数 `reasoning_effort` | none/minimal/low/medium/high/**xhigh**/max（小写） | 各模型支持的子集不同；⚠️ GPT-5.4+ 在 Chat Completions 上 effort≠none 时**不能调工具**，直连 OpenAI 新模型请改用 `openai-responses` |
| `openai-responses` | API 参数 `reasoning.effort` | 同上 | Story 79.5a，见下方「OpenAI Responses 驱动」一节 |
| `anthropic` | API 参数 `OutputConfig.Effort` | low/medium/high/xhigh/max（小写） | effort 与 thinking 类型独立；`thinking_mode` 留空且设了 effort 时自动发 `thinking:{type:"adaptive"}`（见下节） |
| `gemini` | API 参数 `ThinkingConfig.ThinkingLevel` | **MINIMAL/LOW/MEDIUM/HIGH（大写！）** | 与 `thinking_budget` **互斥** |
| `claude-cli` | CLI flag `--effort <value>` | 透传 | 旧版 CLI 不识别会自行报错 |
| `codex-cli` | CLI flag `-c model_reasoning_effort=<value>` | 透传 | — |
| `cursor-cli` | **不支持** | — | thinking level 绑在 model 名后缀，配置非空时仅记 warning |
| `qwen-cli` | **不支持** | — | Qwen3-Coder 无 effort 概念，配置非空时仅记 warning |

### ⚠️ 大小写不统一陷阱

透传语义下 rnix **不转换大小写**：

- **Gemini** 的 `ThinkingLevel` 枚举是**大写**：`HIGH`、`LOW`、`MINIMAL`、`MEDIUM`。
- **OpenAI / Anthropic** 是**小写**：`high`、`low`、`medium`、`max`。

为 gemini provider 配 `reasoning_effort` 时必须写大写，否则底层会报错。这是「透传不统一」的直接后果。

## providers.yaml 配置示例

```yaml
version: "1"
default_provider: openai-high
providers:
  # OpenAI 官方 SDK —— reasoning_effort 写入 ChatCompletionNewParams.ReasoningEffort
  - name: openai-high
    driver: openai
    default_model: gpt-5.1
    api_key_env: OPENAI_API_KEY
    reasoning_effort: high          # none/minimal/low/medium/high/xhigh（小写）

  # OpenAI 兼容端点（DeepSeek/Groq/Ollama 等，统一 openai driver）—— body 字段 reasoning_effort
  # 注意：reasoning_effort 与 thinking_budget 正交，可同时配置
  - name: deepseek
    driver: openai
    base_url: https://api.deepseek.com   # 官方文档地址（无 /v1）
    default_model: deepseek-flash        # deepseek-chat/reasoner 已于 2026-07-24 停用；deepseek-v4-flash 已退役仅临时路由
    api_key_env: DEEPSEEK_API_KEY
    reasoning_effort: high               # DeepSeek 取值 none/low/high/max；思考默认开启

  # Anthropic 原生（Claude 4.6+ / 5.x）—— effort + 自动 adaptive thinking
  - name: claude-api
    driver: anthropic
    default_model: claude-opus-5-5
    api_key_env: ANTHROPIC_API_KEY
    reasoning_effort: high          # low/medium/high/xhigh/max（小写）；thinking_mode 留空 → adaptive

  # DeepSeek 经 Anthropic-兼容端点 —— 官方文档：budget_tokens 被忽略，
  # 思考默认开启，深度用 output_config.effort（low/high/max）控制
  - name: deepseek-anthropic
    driver: anthropic
    base_url: https://api.deepseek.com/anthropic
    default_model: deepseek-flash
    api_key_env: DEEPSEEK_API_KEY
    reasoning_effort: high

  # Gemini —— ThinkingConfig.ThinkingLevel（大写！与 thinking_budget 互斥）
  - name: gemini-high
    driver: gemini
    default_model: gemini-3-pro
    api_key_env: GEMINI_API_KEY
    reasoning_effort: HIGH          # MINIMAL/LOW/MEDIUM/HIGH（大写）

  # Claude Code CLI —— 追加 --effort <value>
  - name: claude-cli
    driver: claude-cli
    default_model: claude-opus-4-6
    reasoning_effort: high

  # Codex CLI —— 追加 -c model_reasoning_effort=<value>
  - name: codex
    driver: codex-cli
    default_model: gpt-5.1-codex
    reasoning_effort: high

  # Cursor CLI —— reasoning_effort 无效（仅 warning）；effort 经 model 名后缀表达
  - name: cursor
    driver: cursor-cli
    default_model: sonnet-4.5-thinking-high   # ← thinking level 在这里，不用 reasoning_effort
```

## Anthropic thinking 配置（Story 79.1）

anthropic driver 的 thinking 由三个独立字段组合而成，全部**原样透传、不校验、不按模型名推断**。值写错时由 API 返回 400。

| 字段 | 写入位置 | 说明 |
|---|---|---|
| `thinking_mode` | `thinking.type` | 保留值 `omit` 表示不发 thinking 字段（见下文）；留空时按三级推导：设了 effort → `adaptive`；否则设了 `thinking_budget` → `enabled`；否则不发 thinking。`between_tools` 等 SDK union 之外的类型以 raw JSON 注入 |
| `thinking_display` | `thinking.display` | 仅 `adaptive` / `enabled` 时发送；留空默认 `summarized`（部分模型默认 `omitted`，会让 dashboard 看不到推理；计费不受影响） |
| `thinking_budget` | `thinking.budget_tokens` | 仅 extended thinking（`enabled`）：Claude 4.5 系列唯一的思考模式；4.6 已废弃；**4.7+ 返回 400**；DeepSeek `/anthropic` 忽略此字段 |

`reasoning_effort` 与以上字段相互独立，设了就发 `output_config.effort`。

**默认 max_tokens**：请求会开思考（类型非空且非 `disabled`），且没有显式配置 `max_tokens` 时，流式默认 32000，非流式（`mode: call`）默认 16000。非流式取较小值是为了避开 SDK 的客户端限制：非流式下 max_tokens 超过约 21333 时，SDK 会直接报错要求改用流式。其他情况仍为 4096。

按模型的配置示例：

```yaml
# Claude 4.5 系列（只支持 extended thinking；发 adaptive 会 400）
- name: claude-45
  driver: anthropic
  default_model: claude-opus-4-5
  thinking_mode: enabled
  thinking_budget: 16000
  reasoning_effort: high        # Opus 4.5 官方要求 effort 与 budget 同时设

# Claude Opus 4.6–4.8 / Sonnet 4.6（thinking 默认关闭；effort 只在 adaptive 下控制思考深度）
- name: claude-47
  driver: anthropic
  default_model: claude-opus-4-8
  reasoning_effort: xhigh       # thinking_mode 留空 → adaptive

# Claude Sonnet 5.5，不先思考（不能发 disabled，会 400）
- name: sonnet-55-fast
  driver: anthropic
  default_model: claude-sonnet-5-5
  thinking_mode: between_tools  # 仅在 effort 为 high 及以下时合法
  reasoning_effort: medium
```

非 anthropic driver 配置了 `thinking_mode` / `thinking_display` 时，只记一条 warning 并忽略。

⚠️ **存量配置迁移**：Story 79.1 之前，只配 `reasoning_effort` 的 anthropic provider 不会发 `thinking` 字段；之后会自动带上 `thinking:{type:"adaptive"}`。以下情况需要显式配置 `thinking_mode`：
- **Claude 4.5 系列**只配了 effort：发 adaptive 会返回 400，需改为 `thinking_mode: enabled` 并配上 `thinking_budget`。
- **不认 adaptive 的 Anthropic 兼容端点**：同样需要显式设定 `thinking_mode`。

**保留值 `thinking_mode: omit`**：这是唯一一个**不透传**的取值，含义是完全不发 `thinking` 字段，但 effort 照常发送。它用于恢复 79.1 之前「只发 effort」的请求形态，适用于只想控制 effort、又不想指定 thinking 类型的端点。此时默认 `max_tokens` 保持 4096。

## Claude 5.x 思考块前缀绑定 `thinking_binding`（Story 79.3）

rnix 在 compact、擦除等操作中会改写对话历史，这会让 Claude 5.x 已经回传过的思考块失效：Fable 5.2 返回 400，Opus/Sonnet/Haiku 5.5 则可能不报错，直接把失效的推理喂给模型。

默认处理方式：收到这个 400 后，rnix 会让该进程之后的请求都带上 `drop_block`，然后自动重发一次。这个选择会跨 resume 保留。默认情况下请求不发任何额外字段。

如果想让 5.5 系列的静默失效也暴露出来，可以开启严格模式：

```yaml
providers:
  - name: claude
    driver: anthropic
    default_model: claude-opus-5-5
    reasoning_effort: high
    thinking_binding: error   # 每个 adaptive 请求都带 beta 头 + prefix_mismatch_behavior: error
```

- 只接受 `error`；写其他值时 `Validate` 直接报错。不提供全局 `drop_block`，官方明确不建议这样掩盖错误。
- 只在 thinking 为 adaptive 或未设置时生效。`thinking_mode` 为 `disabled`、`enabled`、`between_tools` 或 `omit` 时会记 warning，且不发送。`omit` 表示用户明确不发 thinking 字段，严格模式会尊重这个设置。
- ⚠️ **未设置 thinking 时开启严格模式的副作用**：请求会显式带上 `thinking: {type: adaptive}`，随之启用 `display: summarized` 和开思考时的默认 `max_tokens`（流式 32000 / 非流式 16000，见上方 79.1 小节）。同一 provider 上如果覆盖成**不支持 adaptive 的旧模型**（Claude ≤ 4.5），请求会 400，此时不要开严格模式。
- 只对 `anthropic` 驱动生效。


## OpenAI 输出上限字段 `max_tokens_field`（Story 79.4）

OpenAI 已弃用 Chat Completions 的 `max_tokens`，o 系列等推理模型只认 `max_completion_tokens`；而 DeepSeek 等兼容端点的文档只写了 `max_tokens`。两边不能一刀切，所以由 provider 显式选择：

```yaml
providers:
  - name: openai
    driver: openai
    default_model: o4-mini
    max_tokens: 8192
    max_tokens_field: max_completion_tokens   # 直连 OpenAI 推理模型
  - name: ds
    driver: openai
    base_url: https://api.deepseek.com
    default_model: deepseek-flash
    # max_tokens_field 留空 = max_tokens（兼容端点保持默认）
```

- 取值只有 `max_tokens`（默认，留空等同）和 `max_completion_tokens`，写其他值时 `Validate` 直接报错。注意这里**不透传**：这个字段决定的是 rnix 自己把上限写进请求的哪个参数，不是转发给上游的参数。
- 只对 `openai` 驱动生效，其他驱动配置了会记 warning 并忽略。


## OpenAI Responses 驱动 `openai-responses`（Story 79.5a）

直连 OpenAI 的新模型（GPT-5.4+ / GPT-6 系列）请用这个驱动。官方原文：「Starting with GPT-5.4, Chat Completions does not support tool calling with `reasoning_effort` values other than `none`」。

```yaml
providers:
  - name: openai
    driver: openai-responses
    default_model: gpt-5.5
    api_key_env: OPENAI_API_KEY
    reasoning_effort: high
    reasoning_summary: auto   # 可省略；auto / concise / detailed 原样透传；off = 不发
    max_tokens: 32000         # 映射为 max_output_tokens
```

- 支持工具调用（Story 79.5b），推理项按原顺序原样跨轮回传，开着 effort 也能用工具。工具一律以 `strict:false` 发送。
- `reasoning_summary`：Responses 的推理默认**完全不可见**，所以默认发 `auto`。据官方文档摘要，最新模型使用摘要可能需要组织先完成验证（未核实原文）；遇到这类报错时设为 `off`。`auto` 会随**每个**请求发送，**非推理模型**（如 gpt-4.1 系列）可能因此 400（未经真机验证），用这类模型时请设为 `off`。其他驱动配置了会记 warning 并忽略。
- 模型拒答（`refusal`）的文本会作为回复正文返回。
- `max_tokens_field` 对本驱动无效（Responses 只有 `max_output_tokens`），配置了会记 warning。
- 请求固定带 `store:false`：rnix 自己保存完整历史，不需要也不应该让 OpenAI 保存。
- 请求固定带 `include: ["reasoning.encrypted_content"]`（推理跨轮回传需要它；Pi 等无状态客户端同样始终发送）。⚠️ **非推理模型**（如 gpt-4.1 系列）可能因这个字段或 `reasoning.summary` 返回 400（未经真机验证），`reasoning_summary: off` 只能关掉后者。这类模型请继续用 `openai` 驱动（Chat Completions 对它们完整支持）。
- DeepSeek 等兼容端点没有 Responses API，继续用 `openai` 驱动。

## 防回归红线

- **anthropic effort 与 budget 不再互斥**（Story 79.1 取代 Epic 55 的「effort 优先、跳过 budget」）：两者是不同字段，只有 `thinking_mode` 决定发哪种 thinking 类型。旧的「DeepSeek `/anthropic` 必须配 budget，否则 400」的说法已被 DeepSeek 官方文档否定（该端点忽略 `budget_tokens`），不再作为保留 budget 的理由。
- **gemini level/budget 互斥**：Gemini 3 同时传 `thinking_level` 与 `thinking_budget` 会 API 报错。effort 非空时 rnix 不再传 budget。
- **空值零回归**：所有 driver 在 `reasoning_effort` 为空时行为与配置前完全一致。

## 参考

- 调查与官方核查对照表：`_bmad-output/implementation-artifacts/investigations/llm-driver-effort-level-investigation.md`
- OpenAI Reasoning: https://developers.openai.com/api/docs/guides/reasoning
- Anthropic Effort: https://platform.claude.com/docs/en/build-with-claude/effort
- Anthropic thinking 各模型支持表: https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
- DeepSeek Anthropic 兼容字段: https://api-docs.deepseek.com/guides/anthropic_api
- Gemini Thinking: https://ai.google.dev/gemini-api/docs/thinking
- Codex config: https://developers.openai.com/codex/config-advanced

## 与 Claude 思考块前缀绑定的关系（Story 79.7）

Claude 5.x 的思考块绑定了产出时的前缀。rnix 自己改写前缀之后（compact、上下文擦除、specialize、resume 等），只有在下面的条件下，内核才能主动让 API 丢弃失效的思考块：

- 对话步骤（reasonStep）：任一级设置了 `reasoning_effort`（providers.yaml、agent.yaml、`--reasoning-effort`），或者 providers.yaml 配了 `thinking_mode: adaptive`；
- compact：只认 providers.yaml 中的 `reasoning_effort` / `thinking_mode`；
- 端点必须是官方 API，或者配了 `thinking_binding: error`。

都不满足时，仍由 Story 79.3 的被动恢复兜底：收到 400 后置闩锁并重发一次。如果用的是 Claude 5.x，并且想避免 5.5 系列静默消费失效推理，建议在 providers.yaml 里设置 `reasoning_effort`。
