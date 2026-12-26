# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Rnix is an operating system for AI agents, inspired by Unix design philosophy. It provides process management, a virtual filesystem (VFS), IPC via Unix domain sockets, multi-agent orchestration, intent decomposition, and debugging tools. Written in Go 1.26, module `github.com/rnixai/rnix`.

## Project Context

_bmad-output/project-context.md

## Build & Development Commands

每次会话的编码工作完成后，要运行一次 `make all` 检查是否有错误需要修复。

```bash
make build          # Build binary → ./rnix
make test           # Run all tests with race detection
make lint           # golangci-lint
make vet            # go vet
make all            # lint + vet + modernize-check + test + build
make vulncheck      # govulncheck: known vulnerabilities in called code (needs network; own CI job, not part of `all`)
make agtest         # Tier1 agent-behavior regression suite, isolated daemon (PR gate; not part of `all`)
make agtest-live    # Tier2 advisory suite against your ambient daemon + real provider/API key

# Run a single test
go test -race -run TestFunctionName ./package/...

# Run tests for a specific package
go test -race ./kernel/...
go test -race ./ipc/...
```

Prerequisite: Go 1.26+ (managed via `mise.toml`).

## Architecture

### Daemon Model

Rnix runs as a background daemon holding the kernel and process table. CLI commands communicate with the daemon over a Unix domain socket (`$XDG_RUNTIME_DIR/rnix/rnix.sock` or `/tmp/rnix-$UID/rnix.sock`). The CLI auto-starts the daemon via `EnsureDaemon()` if not running. Manage the daemon with `rnix daemon status` and `rnix daemon stop`.

### Core Data Flow

```
CLI (cmd/rnix) → IPC Client → Unix Socket → IPC Server → Kernel
                                                            ↓
                                              Process ReasonStep Loop
                                                  ↓           ↑
                                             VFS Devices    Context
                                            (LLM, FS, Shell, MCP)
```

### Package Dependency Hierarchy

```
cmd/rnix           ← Entry point, Cobra CLI, all commands
├── ipc            ← Client/Server, NDJSON protocol over Unix socket
├── kernel         ← Microkernel: process table, spawn, kill, wait, reaper
│   ├── vfs        ← VFS file abstraction, device registry, FD table
│   ├── context    ← Per-process conversation history (CtxAlloc/Write/BuildPrompt)
│   └── debug      ← Strace, recording (time-travel navigation + fork-continue, not deterministic replay — superseded in practice by raw/events/steps), distributed tracing, GDB
├── drivers/       ← VFS device implementations
│   ├── llm        ← /dev/llm/{provider} - CLI drivers (claude, cursor, qwen, codex), API drivers (openai, openai-responses, anthropic, gemini), replay (tests)
│   ├── fs         ← /dev/fs - sandboxed host filesystem
│   ├── shell      ← /dev/shell - subprocess execution
│   └── mcp        ← /dev/mcp/* - MCP server stdio transport
├── intent         ← Declarative intent decomposition (Epic 19)
├── compose        ← DAG-based multi-agent orchestration from YAML
├── shell          ← AgentShell scripting language (spawn, pipe, variables, control flow)
├── agents         ← Agent loader (lib/agents/{name}/agent.yaml + instructions.md)
├── skills         ← Skill loader (lib/skills/{name}/SKILL.md with YAML frontmatter)
├── skillpkg       ← Skill package management (install/search/update from registry)
└── internal/      ← Shared utilities
    ├── types      ← PID, FD, CtxID, Signal, ProcessState, ErrCode
    ├── xsync      ← Thread-safe SyncMap, Registry, Future
    └── ui         ← Terminal rendering, progress reporting
```

### Key Abstractions

**Process** (`kernel/process.go`): The primary compute unit. State machine: Created → Running → Zombie → Dead. Each process runs a `reasonStep` goroutine that loops LLM calls through VFS devices. Stores `Provider` and `Model` fields (immutable after spawn) for display in spawn/exit output. Reaped processes are persisted to `steps/<uuid>/proc-info.json` in the data directory (`$RNIX_DATA_DIR`, default `~/.local/share/rnix`) and loaded on daemon startup via `LoadHistory()`. Per-process observation data is fully persisted: `steps.jsonl` (reasoning steps), `events.jsonl` (syscall events; spawn 早期 `ConfigResolve`/Mount 等事件自 Story 56.5/CAP-5 起落盘——EventWriter attach 提前到 `ConfigResolve` emit 之前，命中 0→>0), `raw.jsonl` (raw LLM request/response captures from every driver; one NDJSON line per reasonStep; queried 事后 via Story 56.4 三路——`rnix strace <pid> --raw`、dashboard inspector `❻ Raw I/O` lens、IPC `get_raw_capture`,共用单一后端), `ctx-profile.json` (context heatmap snapshot), `process-meta.json` (system prompt + tool defs).

**Resume 设计哲学** (ADR Decision 40 / Bundle 1: A5 + B1 + C1): Dead 是冻结状态而非终态——进程数据保留在数据目录的 `steps/<uuid>/` 直到 gc 清理。Resume = 基于历史的新 Spawn，状态机零改动（参考 ADR Decision 40 / Bundle 1: A5 + B1 + C1）；通过 `rnix resume <uuid>` (续跑保 UUID) 或 `rnix resume --fork <uuid>` (分叉新 UUID) 触发。保留策略：`gc.retention_days` + `gc.max_entries` 双重退路（两者默认都不设，即永久保留）；Running/Suspended 进程永久豁免。`raw.jsonl` 单独清理：默认删 30 天未写入的，合计超过 10 GB 从最旧的删起（`gc.raw_retention_days` / `gc.raw_max_total_mb`，0 = 关闭），resume 不依赖它。磁盘恢复只有一个入口 `resumeFromDisk`（`kernel/resume.go`）：身份与限制取 `proc-info.json`（启动参数在其 `launch` 字段），system prompt 取 `process-meta.json` 并逐字节沿用，对话取 checkpoint 与 `steps.jsonl` 中较新的一份；daemon 重启后的占位进程走 `LoadSuspendedFromDisk`，两者共用 `restoreProcState` 与 rehydrate。CLI provider 的对话历史在外部 CLI 手里：`kernel/cli_session.go` 记下会话 ID（落在 `launch.cli_session`，CLI 有了第一个输出才算可用），恢复、额度重置和瞬时重试都用它续接；无法续接（会话丢失、换 provider、`--from-step`、cursor / qwen 的 `--fork`）才从头开始并发 `ResumeWarning`。🔴 续接失败看行为不看文案：打开会话之前就失败且不是已知错误类别 → `ErrSessionUnavailable`，用完整任务重发一次；旧会话保留到新会话有输出为止，否则 key 失效之类的问题会永久丢掉会话。详见 [docs/process-resumption.md](docs/process-resumption.md)。

**Supervisor** (`kernel/supervisor.go`): 用户暂停不是退出，`watch` 会跳过它并跟到恢复后的新实例；预算、上下文已满、循环检测等自行挂起仍会上报：策略要重启时先结束旧进程再启动新的，策略不重启时继续 `watch`。supervisor 被暂停时 `monitor` 直接返回，恢复时由 `resumeOneForSubtree` 重新启动。停机时必须先由 `stopSupervisors` 结束整棵树，不能当成普通进程挂起，否则下一个 daemon 会自动恢复旧子进程，又按 `init.yaml` 再启动一套。重启有退避（首次立即，之后 1、2、4…最多 30 秒，单次不超过 `MaxWindow/(2×MaxRestarts)`，否则窗口内永远数不到上限）；`max_restarts=N` 允许 N 次。

**VFS** (`vfs/`): All resources (LLM, filesystem, shell, MCP) are accessed as files via Open/Read/Write/Close. Devices register path prefixes. Each process has an FD table.

**Context** (`context/`): Per-process message history. `CtxAlloc` → `CtxWrite` → `BuildPrompt` cycle. 可增长消息切片；`MaxSize` 是**准入上限**（`CtxAlloc` 建的是 `make([]Message, 0)`，不是预分配定长数组）。⚠️ **Story 71.1 起 `MaxSize == 0 = 无上限，且是生产默认值**——`spawn.go` / `ipc/server_record.go` / 两条 resume 路径一律传 0，`CtxAlloc(size<=0)` 不再报错，四处准入校验全部加 `MaxSize > 0 &&` 前缀，`AvailableSlots` 在无上限时返回 `unlimitedSlots`（`math.MaxInt32`）哨兵。不要恢复槽位默认上限：槽位量的是消息条数，容量量的是 token，二者没有稳定换算率（实测跨度 4.0x），slot 轴会远早于 token 轴触发。`SpawnOpts.CtxSize` / `agent.yaml ctx_size` >0 时仍设上限，作运维逃生阀（但**不跨 resume 存活**——`Deserialize` 恒把 `MaxSize` 置 0 以防旧快照的 `max_size: 256` 复活上限，见 deferred-work）。`ErrContextFull` 的**原子准入**职责（assistant + 全部 tool_result 必须同时入列，否则 provider HTTP 400）逐字保留：无上限时该保证以更强形式满足，有上限时检查逻辑不变，故 `ErrContextFull` → `selfSuspend("context_full")` 整条路径**保持可达可测**。

compact **只由 token 轴触发**（Story 71.1 AC3）。`SlotUsed` 仍是真实历史长度并保留在 IPC wire / dashboard 中作观测，`SlotMax` / `SlotPercentage` 恒 0（消费端守卫本就存在，零改动）。

**回收落点与最小释放量是同一算术的两面**（Story 71.2 AC1+AC2）：`landingPct = threshold / compactHysteresisRatio`（80/1.5 = 53.3%）→ `targetTokens = limit × landingPct/100` → `clearAtLeast = max(used − targetTokens, 0)`。`clearAtLeast` 同时是**准入下限**（达不到则一个字节都不改）与**回收目标**，即 cc-src 的 `trigger − keep` 形状（该字段本身是 Anthropic **服务端**参数，本地零消费，只借语义）。旧算术落点**恰为阈值线**（零下探），下一步追加 1 assistant + N tool_result 即重回越线——实测 310 次 fallback 中 164 次只释放 2 槽、49 次释放 0 槽，而每次重写都赔一整个 provider 缓存前缀。
- `compactHysteresisRatio = 1.5`（`kernel/process.go`，紧邻 `proactiveReclaimWatermarkRatio`）**必须是比例而非减法**——`threshold − 26.7` 在运维把 threshold 配到 ≤26 时变负数，落点倒挂。
- 🔴 **「回滞比」不是冷却状态机**：禁止引入任何冷却计时器 / `lastCompactStep` 进程字段。落点下探是回滞机制的**替代方案**，滞后性由结构提供（placeholder 37 字节 < `LeakedThreshold` 1000，重写过的条目永不再匹配谓词）。
- **物理可达性**：post-compact 地板受 restore 预算硬约束（files ≤50k + skills ≤25k + **plan 无任何截断**），plan 极大时落点可能物理达不到。此时事件带 `landing_reached=false` **如实上报**，不得静默失败，也不得为凑数破坏轮边界。
- **豁免仅一处**：`reclaimForResume` 不传下限——它只由 `compactForContextFull`（`lastResort` 时）调用，回收为空时上层 `resumeFromContextFull` 会 `finishProcess(ExitContextFull)` 杀进程，下限是一种拒绝，最后防线不能拒绝。其余全部调用点传值。

**`PruneOpts` 的两个下限判不同的量，不可互换**（Story 71.2 F4）：`MinTokens` 判 `CandidateTokens`（候选消息的**重量**），`ClearAtLeast` 判 `ReleasableTokens`（替换后**实际释放**量）。二者恒差 `11×Pruned + Σtok(ToolCallID)`（placeholder 37 字节 = 11 tokens），故传 `MinTokens: 5000` **不保证释放 5000**。两个零值都读作「无闸门」，且 `PruneOpts{}` ≡ 全零的逐字节等价性是 69.3/69.4 钉死的红线。

**compact 前置闸门**（Story 71.2 AC3）：发 LLM 请求**之前**判可压缩量，低于 `minCompactionFractionPct`(5%) 则 NOOP 直接 return——**不是 error**（各 `Compact()` 调用方对 error 处理各异，`autoCompactIfNeeded` 的处理恰是机械兜底，闸门返 error 会让 NOOP 触发它本要避免的回收），**不发事件**（NOOP 是早退不是尝试，每步发会淹没事件流）。分子 = `reclaimable − restore 预算`（compact 会把 files/skills/plan 原样放回，这部分不因压缩而消失）；🔴 分母取**可回收池** `max(usage.Used − sysPromptTokens, 0)` 而非总用量——system prompt 永不可回收，计入会把闸门抬到大 system prompt agent 的消息历史永远够不着的高度。🔴 **闸门 fail-open**：`reclaimable <= 0` 时**照常压缩**，因为该值是跨两个来源的减法（`usage.Used` 含 ctx 自己的 system prompt，`sysPromptTokens` 读 kernel 侧 `proc` 字段），二者不一致时差值归零，fail-closed 会**永久禁用该进程的 compact**——用不可恢复的溢出换一次可恢复的 30s 超时，不对等。闸门落在 kernel 侧 `autoCompactIfNeeded` 而**不在 `Compact()` 内**，故 manual IPC 与 `compactForContextFull`（上下文已满时的压缩，含 resume）天然绕过（等价于 qwen 的 `force` 语义），且不会误伤 `context/compact_test.go` 那 18 个 2–4 条极短消息的固件。

**compact 请求体削减**（Story 71.2 AC4）：`context/compact.go` 在浅拷贝之后、append compactPrompt 之前，把 `Role == RoleTool` 的 `Content` 截到 `compactToolResultTokenLimit`(600 tokens)——摘要不需要工具输出全文。与 Story 69.4 就地擦除**正交分层**：69.4 改 `ctx.Messages[i].Content`（持久生效），本层只改**本次请求的副本**；已是 `DefaultPrunePlaceholder` 的条目直接跳过防双重截断（持久层优先，同 opencode）。🔴 **只削 `Content`**：该快照是浅拷贝，`ToolCalls` / `ReasoningBlocks` 是**共享 backing array 的切片头**，写它们会在 RUnlock 之后跨 goroutine 静默污染真实上下文（`context/context.go:644-645` 的 never-mutated 红线）。**剥离媒体不适用**（`Message.Content` 是扁平 string、driver 层同形、全仓 image/inline_data 零命中），刻意不写恒 no-op 的 strip 函数。

**compact 超时派生**（Story 71.3）：compact 超时由 driver 层超时**派生**：`compactTimeout = driverTimeout × compactTimeoutMultiplier`（倍数 = 4，codex `COMPACT_REQUEST_TIMEOUT_IDLE_MULTIPLIER` 同行依据 + idle→wall-clock 语义换算）。×4 的理由：compact 是单次 unary 请求，外层 `gocontext.WithTimeout` 覆盖**完整响应**而非事件间的一个 idle 周期（内层 `NewIdleTimer` 由 8 个 driver 共用，不动）。**四级优先**：`opts.CompactTimeout` > `agent.Manifest.CompactTimeout` > 派生值 > `DefaultCompactTimeout`（30s 地板）。前两级由自由函数 `applyCompactTimeout`（签名不变，AC6-① 红线）处理，派生由 kernel 方法 `resolveCompactTimeout`（`kernel/driver_timeout.go`）在字段仍为 0 时填。**driverTimeout 三级解析**（与 `context_window` 同源同形）：①项目级 `.rnix/providers.yaml` 的 `timeout_sec`（`lookupProjectDriverTimeoutSec`，照抄 `lookupProjectContextWindow` 形状）②全局 `SetDriverTimeoutFunc` 闭包（`cmd/rnix/main.go`，签名只取 provider——`TimeoutSec` 是实例级字段）③`llm.DefaultTimeout`（5min，driver 家族公共默认，直接引用不自定义常量）。🔴 **溢出防御**：`time.Duration × 4` 在极大 `timeout_sec` 时溢出为负 → `WithTimeout(ctx, 负)` 立即超时 = compact 永久不可用；Go 无 `saturating_mul`，须显式钳到 `llm.DefaultTimeout × 4`（20min），**不钳 MaxInt64**（292 年 ≡ 永不超时）。🔴 **`CompactTimeout == 0` 绝不等于禁用**（`effectiveCompactTimeout` 映射 0 → 地板）。**AC5 resume**：两条 resume路径在 `resolveContextBudget` 之后调 `resolveCompactTimeout` 重新派生；显式值经 `procInfoDisk.CompactTimeoutMs`（毫秒，omitempty）落盘 + 重放，**只落显式值**（派生值不落盘，providers.yaml 改了 `timeout_sec` 后 resume 用新值）。⚠️ **agtest 零保护**：Tier1 用 replay driver，**replay 完全无超时机制**（`factory.go` 不处理 `TimeoutSec`），派生基数恒为地板——验证全部落单测。

**compact 失败可观测与闩锁**（Story 71.4）：`autoCompactIfNeeded` 的每次失败都必须可见，三件事：
- **started/completed 配对**（AC1）：前置闸门（71.2 AC3）**之后**、`ctxMgr.Compact()` 之前 emit 一条 `phase: "started"` 的 Compact 事件，与既有三条 completed emit（失败/成功/precompact，字段逐字保留只追加）按 `step` 关联。started 只在 `autoCompactIfNeeded` 发（reclaimLeakedIfNeeded 发 `CtxReclaim`、手动 IPC、`compactForContextFull` 不发）；闸门 NOOP 早退不发（否则每步一个孤儿 started）。🔴 既有 completed emit **不得删改字段**（`compact_error`/`pre_tokens`/`post_tokens`/`landing_reached` 被 71.2 测试与卷宗脚本消费）。
- **失败分类 `failure_kind`**（AC2）：失败事件追加 `failure_kind` ∈ `"timeout"`/`"cancelled"`/`"other"`（三类互斥穷尽），成功事件不加。被截断、拒答或为空的摘要由 `checkCompactResponse` 判为失败（归 `"other"`），不得用来替换历史。🔴 **分类在错误产生点打哨兵，不在消费点猜**：`BuildCompactLLMCall` 的超时分支历史上**不带 `%w`**（`DeadlineExceeded` 不在 Unwrap 链上），消费点 `errors.Is(err, gocontext.DeadlineExceeded)` 会把 90% 超时静默归入 `other`——正是本 story 要修的归因失真。修法：`ErrCompactTimeout`/`ErrCompactCancelled` 哨兵 + `classifyCompactFailure(err)` 读 `errors.Is` 哨兵；cancelled 分支用多 `%w`（Go 1.20+）同时保留 `compactCtx.Err()` 在原 Unwrap 链。错误消息文案逐字保留（`compact_test.go` 断言含 `"timed out"`/`"100ms"`）。🔴 **排障提示**：`setupFallbackKernel` 注入的 `errors.New("compact: LLM call timed out after 30s")` 是**假超时**——不经 `BuildCompactLLMCall`、不带哨兵，`failure_kind` 恒为 `"other"`（这是**正确**的）；测真超时必须用 `slowMockLLMFactory`（Write 中真阻塞触发 `compactCtx` 死线）。
- **qwen 式一次闩锁**（AC3）：自动 compact 失败一次即置 `proc.CompactLatched`（`kernel/process.go`，`proc.mu` 保护；`failure_kind` 为 `cancelled` 时不置位，那只说明进程被暂停或终止），`autoCompactIfNeeded` 紧跟 `CompactionDisabled` 之后短路 `return`（不是 error/不是 selfSuspend/不是 finishProcess——AC5 best-effort 契约逐字保留）。**仅自动路径置位**（手动/`compactForContextFull` 失败不置位；但运行中的 context_full 压缩会先看闩锁，已置位就直接挂起）；清除点在成功分支 + kernel 导出方法 `ClearCompactLatch`（`ipc/server_observe.go` 手动 compact 成功后调用——手动成功证明「压缩现在能 work」，继续锁着是把逃生阀焊死）。🔴 **手动路径绕过是结构自带的**：`handleCompact`/`compactForContextFull` 直接调 `ctxMgr.Compact()`，根本不经过 `autoCompactIfNeeded`，故**不给 `Compact()` 加 `force` 参数**（与 71.2 前置闸门落点同构同理由）。🔴 **闩锁不跨 resume 存活**：`CompactLatched` 上 `vfs.ProcInfo` + IPC wire（`ProcInfoWire.compact_latched`，omitempty）但**不上 `procInfoDisk`**——resume 会重新派生 compact 超时（71.3 AC5），失败成因可能已变，带旧闩锁进新配置是把一次失败判成永久结论。
- **强制可观测三通道**（AC4，验收条件非建议）：闩锁置位同时 ①emit 独立 `CompactLatch` 事件（`step` + `failure_kind`，幂等只发一次）②`CompactLatched` 上 wire 进程级可见（`rnix ps`/IPC 消费者可读）③`log.Printf("[kernel] pid=%d step=%d compact latch set: ...")`。🔴 **不写 `proc.SuspendReason`**：`kernel/invariant.go:48-52` 禁止 `Running` 携带非空 SuspendReason（Story 44.5 AC6，`atdd_44_5_invariant_test.go:236` 守着），`TestATDD_71_4_AC4_InvariantHoldsWhenLatched` 是永久护栏。qwen 的闩锁是零信号的 private bool（telemetry 在闩锁之后根本到不了）——rnix 主动偏离参考实现。dashboard 渲染不在本 story 范围（上 wire 即满足可见性）。


**backpressure 提示词注入挂 token 轴**（Story 71.1 AC2）：`kernel/sections.go` 的 `backpressure` section 分子取 `proc.LastInputTokens`（provider 上报的真实 prompt tokens，经 `promptTokens()` 归一：Anthropic 加回缓存读写 token；CLI provider 恒 0，故不注入），分母取 `proc.effectiveContextTokenLimit()`——与 `applyCtxTokenLimit` **同源**，闸门同为 `ContextWindow > 0 && ContextBudget > 0`，否则回落 `DefaultTokenLimit`(200k)。🔴 该 ComputeFn **绝不能调 `ctxMgr.TokenUsage()`**：`TokenUsage` 内部调 `sections.Build()`，`Build()` 又调该 ComputeFn → 无限递归 stack overflow；方案全取 kernel 侧 `proc` 字段正是为了不碰 ctx 锁、零重入（`GetLastInputTokens` 仍取 `proc.mu`——`LastInputTokens` 在 `reason.go` 每步于 `proc.mu` 下写，该锁必要且与 ctx 锁无关）。`backpressureTier` / `backpressureText` 的签名与文案逐字未变（69.1 的两条约束——tier 内 byte-identical、qualitative never quantitative——天然保住）。

⚠️ **排障须知**（Story 69.4）：上下文中冷区的 tool result 正文可能被**主动就地擦除**为占位标记 `context.DefaultPrunePlaceholder`（"[tool output cleared to free context]"），消息条目本身与 Role/ToolCallID 逐字保留。这**只影响后续请求体**——`steps.jsonl` / `raw.jsonl` 是每步独立的写盘快照（写入时即定），历史正文不受影响，故排障时查这两处而非当前上下文。

**token 轴刻度来源**（Story 69.2 接线 + Story 71.1 补项目级来源，配置语义的唯一路径）：`providers.yaml` 的 `providers[].models[<model>].context_window` → **两个来源，项目级优先**：①项目级 `.rnix/providers.yaml` 经 `ipc/server_spawn.go` 的 `DeepMergeYAML` → `ProjectConfig.Providers` → `lookupProjectContextWindow`（`kernel/ctx_token_limit.go`）②全局 `~/.config/rnix/providers.yaml` → `SetContextWindowFunc` 闭包（`cmd/rnix/main.go`）→ `k.contextWindowFunc` → `proc.ContextWindow` → `*9/10` → `proc.ContextBudget`（clamp 到 window）→ `ctx.TokenLimit`（`kernel/ctx_token_limit.go` 的 `applyCtxTokenLimit`，覆盖 spawn 与磁盘恢复共用的 rehydrate）→ `TokenUsage().Limit` → compact 的 token 阈值分母。取 `ContextBudget`（9/10）而非裸 window 是为与四处既有观测分母统一（`debug/ctx_profile.go` 的 `usagePct`、`ipc/server_process.go`、`cmd/rnix/top.go`）。未配 `context_window` 时 `ctx.TokenLimit` 保持 0 并回落 `DefaultTokenLimit`（200k）。

⚠️ 来源①是 Story 71.1 补的（R5）：`SetContextWindowFunc` 的唯一生产注入点按值捕获 daemon **启动期的全局快照**，项目级配置合并后只流向 `ProjectConfig.Providers` / driver factories / status cache 三处，无任何一条边回到 `contextWindowFunc`——于是"只在项目级声明"的 provider 刻度恒为 0（69.2 的接线完好，喂进去的数却是 0）。**写该链路的测试务必走 `SpawnOpts.ProjectConfig` 真实路径**：用 `SetContextWindowFunc` 打桩会天然绕过这个真实来源，缺陷在桩下完全不可见。

⚠️ **`proc.ContextBudget` 是语义重载字段**：除了由 window 派生，它同时是 `agent.yaml` 的 `context_budget` / `init.yaml` / `SpawnOpts` / supervisor `ChildSpec` 设的**单步 prompt 大小勒绳**（`reason.go` 用 `promptTokens()` 与它比较：还要继续调工具的步骤越限时先压缩一次，仍越限才以 `context_full` 挂起；最终答案越限只告警、照常完成；CLI provider 不参与比较。manifest 里 4096 这类小值很常见）。故 `applyCtxTokenLimit` 的闸门是 `ContextWindow > 0` 而非「budget 非零」——把勒绳当容量刻度会让进程每步都越 80% 阈值并被 compact。

**token 统计口径**：`EstimateMessageTokens`（`context/tokenizer.go`）是**唯一**的 per-message 口径，`TokenUsage` / `estimateMessagesTokens` / `Compact` 的 `postTokens` 三处共用，`GetContextInfo`（gdb `inspect context`）亦按角色循环调它——与 `TokenUsage` 对同一 `effectiveTokenLimit()` 分母保持分子一致（69-2 Review P1，此前 Content-only 分子使 gdb 百分比偏低 4-8 倍）。计入 `Content` + `Reasoning` + `ToolCalls[].ID`/`.Name` + `json.Marshal(ToolCalls[].Input)` + 消息级 `ToolCallID` + `ReasoningBlocks[].Type`/`.Thinking`/`.Data`；刻意不计 `Signature` / `ThoughtSignature`（不透明凭据，非模型可见文本）。`EstimateTokens` 的 3.5 / 1.5 比率不得改、不得加补偿系数。`debug/ctx_profile.go` 的 `TotalTokens` 仍是 Content-only 口径（其 `CtxMessage` schema 只有 Role/Content/ToolCallID），故**低于** `TokenUsage().Used`，属已知残差。

**Kernel** (`kernel/kernel.go`): Composed of sub-interfaces — ProcessManager, MountManager, IPCManager, SignalManager. Holds SyncMap-based process table.

**Intent System** (`intent/`): LLM-based decomposition of high-level intent into a DAG of sub-tasks. Reconciler executes with retry, timeout, and cascade-failure handling. States: pending → decomposing → await_confirm → executing → completed/failed, plus `interrupted`. 每棵树落盘到 `<dataDir>/intents/<id>.json`（`intent/store.go`，持有 `tree.mu` 时写）。
- 执行随调用进程中断时树为 `interrupted`，**不是失败**，不计重试。调用进程被挂起（`IsSuspendRequested`）时子进程保留并一起挂起，被 kill 时子进程一起结束。
- 驱动用 `DriverError.InterruptedIntent` 告诉内核这次调用没有结果；内核记入 `pendingChild`（`IntentID` 非空），恢复后由 `settlePendingIntent` 继续执行并填回真实结果。不要把它改成普通工具错误，否则 LLM 会误报成功。
- 找回子进程一律用 UUID（`intent.ProcessTracker`、`kernel.WaitUUID`），PID 在恢复后会变。同一节点不能有两个进程同时运行：换新进程前先用 `stopProcess` 等旧进程结束。

**Unified Reasoning Loop**: Single `reasonStep` loop where LLM autonomously selects action type per step: tool_call, plan, spawn, complete, specialize, replan, text. Planning is a configurable capability (`planning: true/false`, default true), not a separate mode.

### IPC Protocol

NDJSON over Unix socket. Request: `{"method": "spawn|kill|list_procs|...", "payload": {...}}`. Response: `{"ok": true/false, "payload": {...}}`. Streaming: progress events during spawn.

### Agent & Skill Loading

- Agents: `lib/agents/{name}/agent.yaml` (manifest with model, skills, MCP) + `instructions.md` (system prompt)
- Skills: `lib/skills/{name}/SKILL.md` (YAML frontmatter with allowed_tools + markdown body)
- System prompt = agent instructions + concatenated skill bodies
- `AllowedDevices` = union of all skill `allowed_tools`, intersected with the parent's limits. If tools are declared but none is recognised, spawn fails (an empty whitelist means unrestricted). `SpawnOpts.Tools` (`--tools`, compose `tools:`) narrows it further; CLI providers ignore it
- The default agent (`stem`) picks skills by keyword: at most 3, 40 KB of bodies in total (`kernel/stem_terms.go`). These picks never restrict its tools; only the parent's limits apply

### Configuration Files

Two-tier configuration: global (`~/.config/rnix/`) + project (`.rnix/`). Run `rnix init` to bootstrap.

- `providers.yaml` — LLM provider definitions (`default_provider`, driver type, model, base URL, API key env)
- `init.yaml` — Bootstrap services and supervisor trees
- `compose.yaml` — Multi-agent workflow DAGs
- `agents/*/agent.yaml` — Agent manifests
- `skills/*/SKILL.md` — Skill definitions

## Conventions

- Import aliases: `rnixctx` for context, `drivershell` for drivers/shell, `agentshell` for shell (to avoid stdlib conflicts)
- Custom types in `internal/types`: use `types.PID`, `types.FD`, `types.CtxID`, etc. — not raw integers
- Thread safety via `internal/xsync.SyncMap` — not stdlib sync.Map
- Error codes: use `types.ErrCode` constants (TIMEOUT, NOT_FOUND, PERMISSION, etc.)
- Signals: `types.SIGTERM`, `types.SIGKILL`, `types.SIGINT`, `types.SIGPAUSE`, `types.SIGRESUME`
- Environment: `RNIX_ASCII=1` forces ASCII mode (disables Unicode glyphs in UI)
- Environment: `RNIX_ENV` selects .env file set (default: `development`); CLI passes to daemon via IPC
- Environment: `RNIX_FEATURE_PROFILE` overrides the feature profile — **read once at daemon startup**（daemon 进程内 `os.Getenv`）；对已运行的 daemon 无效（CLI 侧检测到不匹配会打 stderr 警告），需 `rnix daemon stop` 后重跑生效；CLI 自启动 daemon 时因 env 继承而生效
- Project `.env` files: loaded per-spawn from project root (`.env` → `.env.local` → `.env.{RNIX_ENV}` → `.env.{RNIX_ENV}.local`); API keys resolved via env snapshot, not `os.Getenv`; a configured but unset `api_key_env` fails locally with an auth error, and third-party `base_url`s never get the SDKs' own `OPENAI_*` / `ANTHROPIC_*` defaults
- `.env` 中无法解析的行跳过并告警；告警只写行号和变量名，绝不带原文
- 全局 key 的去向：`llm.CheckKeyScope` 拒绝项目配置把全局 `providers.yaml` 用过的 key 变量发往全局没有配置过的地址（项目 `.env` 自带的 key 不受限）
- agent 启动的程序（Bash、MCP 服务器）一律用 `internal/childenv.Environ()`，不要直接用 `os.Environ()`：它去掉了 rnix 自己用的 API key。MCP 需要 key 时在 `mcp.yaml` 的 `env` 里写 `${NAME}`
- 运行数据的文件 0600、目录 0700；steps / events / raw 的 jsonl 用 `internal/jsonl.Appender` 追加（启动时截掉半行，写失败后可继续）
- 🔴 读这三种文件一律用 `jsonl.Open` / `OpenAt` / `Stat` / `Exists`，不要用 `os.Open` / `os.Stat`：后台 gc（`kernel/gc_compress.go`，`gc.compress_after_days` 默认 1）会把已结束进程的压缩成 `.zst`，直接读会当成文件不存在。大小、修改时间和字节偏移都以未压缩内容为准，`steps.idx` 与 recall 指纹靠它保持有效；`OpenAppend` 会自动还原
- `WebFetch` 默认拒绝本机和内网地址（`web.allow_private_network`，只认全局 `config.yaml`），在建立连接时检查真实 IP；`198.18.0.0/15` 必须放行（fake-IP 代理）。搜索后端用另一个 client，不受限，按调用进程的项目选取。走代理时必须先在本地解析并检查 IP，再把 IP 交给代理（`drivers/web/proxy.go`）；做不到的组合（HTTP 页面、HTTPS 代理）直连
- compose 文件严格解码：新增字段要写进 `compose/types.go`，未知字段报错，`x-` 前缀除外
- `[CONFIRM_PLAN]` 前缀（`rnix apply` 在终端里、不带 `--yes`）：由 `/dev/intent` 驱动在确认和执行前询问用户，不依赖 LLM 照做
- `Bash` 的危险命令检查（`drivers/shell/danger.go`）只防误操作，不是安全边界
- 改写用户文件用 `atomicfile.Rewrite`；`Write` / `Edit` 不能写 `.rnix/`（compose 文件除外）、`.git/hooks`、`.git/config`，也不能经符号链接写到工作目录外

### Prompt Design Convention (Architecture Decision 33)

All prompt text (system prompts, VFS device descriptions, Action Protocol, compact prompts) follows the "Claude Code Baseline" principle:
- Reference the extracted Claude Code prompts in `.meta/claudecode/claude-code-system-prompts/system-prompts/` (local, gitignored) for established prompt patterns
- Apply concept mapping (Tool → VFS Device, Session → Process, etc.)
- Do NOT rewrite validated behavioral guidelines — adapt minimally
- New Rnix-specific content (signals, supervisor, intent) follows CC writing style

### VFS Device Registration Convention (Architecture Decision 35)

VFS device registration must declare full ToolDef metadata:
- Set IsReadOnly, IsConcurrencySafe, IsDestructive explicitly (fail-closed defaults: all false)
- Set MaxResultTokens to prevent context overflow; the kernel enforces it for every tool (`limitToolResult`, MCP default 25000)
- Use ShouldDefer + SearchHint for non-core devices
- Device descriptions use Go embed templates (not hardcoded strings)

### Claude CLI Driver 兼容性约定 (Epic 40)

Claude CLI driver (`/dev/llm/claude`) uses capability probing to adapt to different CLI versions:

- **Capability probe**: `claude -p --help` with 5s timeout; scans stdout for `--include-partial-messages`, `--add-dir`, `--permission-mode`. Only successful probes and path lookups are cached; failures are retried, so do not go back to `sync.Once`
- **Default permission**: `bypassPermissions` (daemon-managed, no-TTY agent loop)
- **Fallback binaries**: `claude` → `openclaude` (configurable via `WithFallbackBins`)
- **Extended search paths**: `~/.local/bin`, nvm latest, `~/.bun/bin`
- **DriverMetaProvider**: optional interface on LLM drivers; kernel spawn path type-asserts to populate `ProcInfo.DriverMeta` and emit `claude_cli.resolve` / `claude_cli.capabilities` strace events

| Key | Value | Example |
|-----|-------|---------|
| `resolved_bin` | Absolute path to resolved binary | `/usr/local/bin/claude` |
| `permission_mode` | Active permission mode | `bypassPermissions` |
| `cap_partial_messages` | `--include-partial-messages` supported | `"true"` / `"false"` |
| `cap_add_dir` | `--add-dir` supported | `"true"` / `"false"` |
| `cap_permission_mode` | `--permission-mode` supported | `"true"` / `"false"` |
| `fallback_candidates` | Comma-joined candidate binary names (split to `candidates[]` in the `claude_cli.resolve` event) | `claude,openclaude` |
| `probe_duration_ms` | Capability-probe wall-clock duration in ms (emitted as `probe_duration_ms` in the `claude_cli.capabilities` event) | `12` |

### Codex CLI Driver 沙箱配置约定 (Epic 62)

Codex CLI driver (`/dev/llm/codex`) configures shell-command sandboxing through `providers.yaml`:

```yaml
providers:
  - name: codex
    driver: codex-cli
    default_model: gpt-5.1-codex
    sandbox_mode: danger-full-access  # worktree with protected metadata symlinks
```

- **Config key**: `sandbox_mode` (codex-cli only)
- **Valid values**: `read-only`, `workspace-write`, `danger-full-access`
- **Default**: empty means `workspace-write`; the driver emits `codex exec --sandbox workspace-write`, not deprecated `--full-auto`
- **Safety visibility**: `danger-full-access` logs a construction-time warning because Codex sandboxing is fully disabled
- **Non-codex providers**: `sandbox_mode` is ignored with a warning; do not map it to Claude `permission_mode`
- **Escape hatch**: prefer `sandbox_mode` for normal use. `extra_args` remains a raw Codex escape hatch, but `--yolo` / `--dangerously-bypass-approvals-and-sandbox` can conflict with `--sandbox`; for worktrees that need no sandbox, use `sandbox_mode: danger-full-access` instead of `extra_args: [--yolo]`

In worktrees whose protected metadata paths (such as `.agents`) are symlinks, Linux bubblewrap fails closed under `workspace-write`; set `sandbox_mode: danger-full-access` there.

### HTTP 驱动的 SDK 约定 (Story 79.4)

anthropic（`anthropic-sdk-go` v1.84）和 openai（`openai-go/v3` v3.111）两个驱动遵守以下约定：

- **限流类响应绕过 SDK 重试，其余保留**：中间件 `noSDKRetryOnRateLimit`（`drivers/llm/ratelimit.go`）给 429 / 503 / 529 响应打上 `x-should-retry: false`。两个 Stainless SDK 都会先看这个头、再按状态码判断，所以限流类响应会直接交给内核 Epic 73 链路（分类、Retry-After 等待、额度挂起）。否则额度耗尽要先在 SDK 里按 Retry-After 白等，才轮到内核挂起。
- 🔴 **5xx 和网络错误必须保留 SDK 的退避重试，不要「顺手」全关**：compact、intent 分解、fallback 这些调用点不走 `reasonStep` 的重试循环，SDK 重试是它们唯一的保护。compact 失败一次就会触发 71.4 闩锁。`reasonStep` 自己的瞬时重试是 2 次零延迟重试，不能替代 SDK 的 0.5–8 秒退避。内核 `isTransientLLMError` 也不把 5xx 文本视为瞬时错误。`TestATDD_79_4_5xxKeepsSDKRetry` 是护栏。（Story 79.4 的 D1 起初决定全关 SDK 重试，实现后核实出上述问题，2026-12-15 经用户重新拍板改为现方案。）
- 两个中间件都**前置注册**，处于 raw-capture 中间件外层（先注册的在最外层），所以 raw.jsonl 记录的是原始响应。
- 🔴 **openai 错误分类只能读结构化字段**：openai-go 自 v3.67 起 `Error()` 不再带响应体。`classifyError` 从 `Type` / `Code` 和完整响应体（截断到 4 KiB）取证据，用于判断 429 是 quota 还是 throttle，以及 400 是否为 `context_length_exceeded`。
- 🔴 **openai-go v3.111 遇到非对象的 `error` 会丢失状态码**：响应体为 `{"error":"..."}`、数字或数组时，`apierror.Error.UnmarshalJSON` 报错，SDK 直接返回 json 错误。代理和兼容端点会发这种形状。`openaiErrorBodyShim` 把这类值包成 `{"message": 原值}`。anthropic-sdk-go 的 `Error()` 仍带响应体，由 `TestATDD_79_4_Anthropic_ErrorKeepsBody` 锁住这个前提。
- **`max_tokens_field`**（`providers.yaml`，仅 openai 驱动有效）：取值 `max_tokens`（默认）或 `max_completion_tokens`。直连 OpenAI 的推理模型用后者；DeepSeek 等兼容端点保持默认。这个字段决定的是 rnix 自己往哪个参数写值，所以由 `Validate` 校验取值，不透传；其他驱动配置了会记 warning 并忽略。

### OpenAI Responses 驱动 (Story 79.5a / 79.5b)

`driver: openai-responses` 走 `POST /responses`，与 openai 驱动共用 client 构造（`newOpenAISDKClient`，中间件顺序同上一节）和 HTTP 错误分类（`classifyOpenAISDKError`）。

- **分两层**：`drivers/llm/responses_conv.go` 只做格式转换，**不得**引用 client、认证或 endpoint——Epic 78（原生 Codex 订阅驱动）计划复用它，只另写 OAuth 传输层。`openai_responses.go` 是传输层。
- **无状态**：每次请求都显式发 `store:false`（API 默认是 true），不用 `previous_response_id`，每轮发完整历史。rnix 的 compact / 擦除 / resume / fallback 都会改写历史，服务端存的状态跟不上，所以只能以 rnix 自己的历史为准。`truncation` 保持默认 disabled（超长直接 400，由 rnix 负责 compact；`auto` 会让服务端从头部静默删消息）。
- 🔴 **HTTP 200 的流里也会出错**：顶层 `error` 事件和 `response.failed` 由转换层按 **code 优先**映射——限流 → `ErrRateLimitThrottle`；`insufficient_quota` / `*_spend_limit_exceeded` / `credit_balance_exhausted` 等 → `ErrQuotaExhausted`；`server_error` → `ErrServerOverloaded`；`context_length_exceeded` → `ErrContextLength`；其余 → `ErrStreamFailed`。`ErrStreamFailed` 在 `isTransientLLMError` 的永久错误否决名单里（服务端已经明确回答，重发结果一样）。SDK 只会把**顶层带 `error` 键**的非标准数据行转成 `StreamError`，这种情况按消息文本兜底分类。
- 🔴 **流没收到终态事件就结束 = `ErrStreamIncomplete`**（瞬时，允许重试），不能把已收到的部分文本当成功。官方：「Keep streamed text provisional until you receive `response.completed`」。
- 推理摘要**不回填**到空的 Content（openai 驱动会回填，那是 DeepSeek 的 reasoning；Responses 的摘要不是答案）。
- StopReason：`completed`，或 `incomplete_details.reason` 原值（`max_output_tokens` 等），内核 `classifyStopReason` 已收录。
- **工具（79.5b）**：实现 `ToolCallingDriver`；工具一律显式 `strict:false`（rnix schema 不满足 strict 的「每层 additionalProperties:false + 全字段 required」）；`ToolCall.ID` 取 **`call_id`**，不是 item 的 `id`；工具调用以终态 response 的 output 为准（参数完整），不交出半截 delta。拒答（`refusal`）写进 Content。
- 🔴 **推理项归档 = `ReasoningBlock{Type:"openai_item", Data: 该 output item 的原始 JSON}`**（spike D1 方案 A），每个 output item 一块、按原顺序，reasoning item 的摘要放 `Thinking`。官方要求「preserve every item … in their original order」，包括带 `phase` 的 message item，所以存的是**全部** item 而不只是 reasoning。三份 ReasoningBlock 结构、checkpoint、procInfo **零改动**即可往返；其他驱动按 Type 白名单取用，fallback 时天然不泄漏（`TestATDD_79_5b_FallbackNoLeak`）。**不要改成加字段**。
- 🔴 **回放规则**：有 `openai_item` 的 assistant 轮按原顺序原样回放（`param.Override`），**不再**另发 Content（message item 里已有正文）；`function_call` 以内核的 `ToolCalls` 为准——参数变了才改写 `arguments`（`{}` 与 nil 视为相同，否则会无谓改写字节），归档里没有的追加末尾。`responsesReplaySkipTypes` 是按类型排除的唯一开关，默认空。
- 🔴 **以下三种情况整轮改走 Content + ToolCalls 重建，不回传任何归档 id 与加密推理**：①归档里有内核 ToolCalls 中不存在的调用（否则会留下后面没跟着调用的孤立推理项，API 会校验 reasoning/function_call 配对；目前 context/ 与 resume 路径并不改 ToolCalls，这是防线不是活路径）；②归档时请求的模型（记在该块的 `Signature`）与本次请求的模型不同（推理只在同一模型家族内可复用；Pi 同样在换模型时去掉 `fc_` id）。比较的是**请求的模型名**，不是响应里带日期的快照名；③归档里有不带 `encrypted_content` 的 reasoning item（`store:false` 下服务端无从解析其 `rs_` id，只跳过它仍会让后面的 function_call 带着 `fc_` id 落单）。没有归档的轮（别家 provider / 旧会话）也走重建。
- **token 估算**：`EstimateMessageTokens` 对 `openai_item` 不计 `Data`（原始 JSON 与正文/参数重复，且含不透明的 `encrypted_content`）；残差由 provider 上报的 `LastInputTokens` 兜底。
- **不需要 79.3 式闩锁**：官方说明换模型家族或改写历史时，API 只是**静默丢弃**失效推理，不报错。代价是丢弃不可观测。

### Claude 思考块前缀绑定防护 (Story 79.3)

Claude 5.x（Fable 5.2 / Mythos 5.x / Opus·Sonnet 5.6 / Opus·Sonnet·Haiku 5.5）的思考块 `signature` 绑定了产出时的前缀，即 `system`、`tools` 加上之前的全部消息。rnix 的 compact、69.4 擦除、system prompt 的动态 section、specialize 改工具列表都会改写前缀。之后 Fable 5.2 和 Opus·Sonnet 5.6 一定返回 400 `The block is bound to a different conversation`；5.5 系列则可能 400，也可能**静默**地把失效推理喂给模型。79.3 负责报错后的被动恢复（下列各条），79.7 负责内核自己改写前缀时的主动处理（见本节末尾）：

- **闩锁**：anthropic 驱动把这个 400 识别为 `ErrThinkingBindingMismatch`，只匹配上面那一句（官方要求，其余措辞会变），并且排在 context/token 子串判断之前。
  - 内核收到后置 `proc.ThinkingBindingDrop`（`kernel/thinking_binding.go`），从此每个请求都带 `LLMRequest.ThinkingBinding = "drop_block"`，然后重发一次。这次重发**不占用**瞬时重试和限流重试的预算。
  - 闩锁已置位时再收到同一错误，就走终止路径，不再重试。官方解释这种情况是「设置没有送达 API」。
  - 🔴 这个错误在 `isTransientLLMError` 的永久错误否决名单里。官方说报错文本可能写明「变了什么」，措辞里一旦带上 `connection`、`timeout`、`stream` 之类的词，就会被关键词兜底误判为瞬时错误、盲目重试。`TestATDD_79_3_MismatchNeverTransient` 是护栏。
- 🔴 **compact 路径必须同样恢复**：compact 用的是**另一套** system prompt，所以历史里的思考块在 Claude 5.x 上**每次**都会失效。`BuildCompactLLMCall` 会带上闩锁值；遇到 mismatch 就置闩锁，按同样的 gate 规则重发一次。否则这个 400 会触发 71.4 的 compact 闩锁，自动 compact 从此被关掉。
- 🔴 **闩锁跨 resume 保留，与 71.4 的 `CompactLatched` 刻意相反**：失效的思考块就在历史数据里，resume 之后依然存在（官方：store the setting with the conversation）。它经 `procInfoDisk`、checkpoint 和 `LoadSuspendedFromDisk` 占位进程三条路径恢复，**不要「对齐」**成和 `CompactLatched` 一样不持久化。三条路径都有端到端测试，并做过变异验证。
- **驱动怎么执行 `drop_block`**：
  - thinking 为 `adaptive` 或未设置时：发 beta 头 `thinking-binding-controls-2026-08-01`（`WithHeaderAdd`，不覆盖已有的 beta 头），并设置 `thinking.block_binding.prefix_mismatch_behavior`。未设置时显式写成 adaptive；官方说明带 preserved thinking 的模型默认就是 adaptive。
  - 其他模式不能发这个字段（会 400），改为在**请求副本**上剥离**全部** thinking / redacted_thinking 块。rnix 的工具结果是一串连续的同角色消息，官方要求这种情况必须全剥；剥离时不得改动共享的 `req.Messages`。
- **严格模式**（可选）：providers.yaml 配 `thinking_binding: error`，每个 adaptive 请求都会带头和 `"error"`，把 5.5 的静默失效变成显式 400，再走同一条闩锁路径。只接受 `error` 这一个值，`Validate` 会拒绝其他值；**不提供**全局 `drop_block`，官方明确反对。严格模式尊重 `thinking_mode: omit`，不会发送；但闩锁恢复仍然生效。
- **可观测**：
  - 闩锁置位时发 `ThinkingBinding` 事件（`action: drop_block_latched`，`source: reason|compact`），并记日志；`ProcInfoWire.thinking_binding_drop` 上 wire。
  - 发了 beta 头的响应里，`input_transformations` 中 `prefix_binding_mismatch` 的条目数会上报为 `LLMResponse.ThinkingDropped`，内核发 `ThinkingBinding`（`action: dropped`, `count`）。
- 默认（未配置且没发生 mismatch）时，请求和基线逐字节一致；DeepSeek `/anthropic` 不受影响，它不做签名校验。

**主动检测（Story 79.7）**：内核**检测**自己对前缀的改写，不是等 API 报错。

- **检测**：`kernel/prefix_rewrite.go` 在 reasonStep 组装请求时记录指纹，包括 system、tools 和每条消息的哈希。只要本次请求不是「上次请求 + 追加」，就判定为改写。
  - 指纹从第一个请求就开始记录。
  - 只有历史里存在**带签名的 Anthropic 思考块**（签名非空的 `thinking`，或 `redacted_thinking`）时才会置标志。
  - 进程实例的第一个请求如果历史里已经有签名块（resume / fork），一律视为改写：内存里的基线没了，无从比较，只能按最坏情况处理。所以 `PrefixRewritten` **不落盘**，各恢复路径自动覆盖。
- 🔴 **不复用 79.3 闩锁**：置的是另一个标志 `proc.PrefixRewritten`，发的是另一个值 `ThinkingBinding = "prefix_rewritten"`。79.3 闩锁只用于 API 真正报出 mismatch 的情况，因为它在非 adaptive 模式下会全剥思考块，主动置位会让从不 mismatch 的配置（`thinking_budget`、`omit`）白白丢失思考。
- 🔴 **由驱动决定是否生效**：anthropic 驱动只在 ①端点支持 binding 控制（未配 base_url 且 `ANTHROPIC_BASE_URL` 也为空，或 host 是 `api.anthropic.com`，或显式配了 `thinking_binding: error`）**且** ②解析后的思考模式是 `adaptive` 时，才把它变成 beta 头加 `drop_block`。其他情况请求**逐字节不变**：
  - 不全剥；
  - 思考模式未设置时也不替用户打开思考；
  - 兼容端点（DeepSeek `/anthropic`、代理）不认识这个 beta，手工全剥又会触发 DeepSeek 的「thinking must be passed back」400，所以只能什么都不做，仍由 79.3 被动恢复兜底。
- **compact 请求**：用的是另一套 system prompt，并且不带 tools。历史里有签名块时直接带上 `prefix_rewritten`（`compactThinkingBinding`）。**不置**进程标志，也不改 compact 快照里的 ReasoningBlocks。
- 🔴 **生效范围**（`TestATDD_79_7_SpawnEffortScope` 钉住）：
  - reasonStep 请求需要**任一级** effort（providers.yaml、agent.yaml、`--reasoning-effort`），或者 `thinking_mode: adaptive`。
  - compact 请求不带 `ReasoningEffort`，所以只认 **provider 级**配置（providers.yaml 的 effort / thinking_mode）。
  - effort 和 thinking_mode 都不配是 rnix 的默认配置，此时 Claude 5.x 默认会思考，但主动路径**什么都不做**，只剩 79.3 被动兜底。
  - 不改的理由：给 compact 发 effort 会改变它的耗时，有触发 71.4 闩锁的风险；把「未设置」当 adaptive，前提是当前模型就是产出这些块的模型，内核证明不了。
- **可观测**：`ThinkingBinding` 事件，`action: prefix_rewritten`，`kind` 取 `system`、`tools`、`messages` 或 `resume`。⚠️ 这个事件只表示**内核检测到了改写**，不表示 `drop_block` 已经发出，发不发由驱动按上面的门控决定。指纹也覆盖 VFS 层并入 SystemPrompt 的 skill 正文。`kind: resume` 只表示没有基线：现在 resume 会逐字节沿用原 system prompt，前缀通常不变，只有 `process-meta.json` 缺失、需要重新合成提示词等情况才会真的改写。下面的真实 API 记录早于这项修复，当时 resume 会重建提示词（2026-12-16，Sonnet 5.5，effort high）：resume 后首个请求带 beta 头与 `drop_block`，API 返回 `input_transformations: [{type: thinking_dropped, reason: prefix_binding_mismatch}]`，无 400。
- **测试裁判**：`kernel/atdd_79_7_prefix_rewrite_test.go` 的假服务器**按线上字节自行执行绑定校验**（哈希前去掉 `cache_control`，因为断点每步都会移动），不拿内核指纹验证内核指纹。
- **未核实**：「`drop_block` 只丢弃失配的块、匹配的块保留」没有找到官方逐字说明，是根据 `input_transformations` 逐块上报推断的。
- **不做「只追加」改造**：backpressure / loaded_skills 移出 system、工具变更改走 system 消息（官方推荐做法）、恢复 `role:system` 消息，都已登记 deferred-work。

### 工具 Input/Result 权威回填与 flush 时序 (Story 40-4 / 62-5)

CLI driver（`/dev/llm/claude`、qwen 等）的工具 Input 以 **assistant 块**为准，Result 以 **user(tool_result)** 为准。claude CLI 会把上一轮 `user`(tool_result) 与下一轮工具的 partial input deltas 交错输出，所以 `kernel/observe.go::setupDriverStreamHandler` 遵守以下规则：

- assistant tool_use 三种 content 形态（`[]map[string]any` / `[]any` / `map[string]any`）均读 `block["input"]`，按 `call_id` 存为权威 input；此时只记录，不 flush。
- `user` 事件只在 tool_result 的 `tool_use_id` 命中 pending `call_id` 时回填 result 并 flush，避免误 flush 正在收 input 的下一轮工具。done backstop 负责终端工具兜底，result 允许为空。
- **可观测取舍**：claude/qwen 的 steps.jsonl 在 user(tool_result) 或 done 时写盘；步骤序号仍按 started 顺序，实时视图出现会略晚，但 ToolInput/ToolResult 完整性优先。
- **driver 兼容**：codex/cursor 工具仍由各自的 `completed` 事件 flush，不受影响（它们不 emit 携带 tool_use block 的 assistant 事件）。渲染层（`internal/dashboard/timeline/render.go`）零改动——`detail.ToolInput` 完整即自动正确。

### Timeline Fold & Navigation (Story 41-3)

**toolAggGroup vs RootIntent**: These are distinct fold granularities. toolAggGroup (≥3 consecutive steps with same ToolPath, defined in `event.BuildToolAggGroups`) is the Timeline pane's fold unit. RootIntent is the Intent pane's collapse unit. Do not confuse them.

**HasExpandableContent**: Returns false when detail is loaded but has no additional content beyond the summary. This is by design — "already loaded, nothing new to show" is not a bug.

**V2.1 key bindings**:
- `j`/`k`/`↑`/`↓` — visible-row navigation (skips collapsed group internals)
- `Enter` — context-aware: on group header → toggle fold; on leaf → drill-in (Level 2 expand)
- `[`/`]` — dual-mode: no search → jump to prev/next group; search active → cycle matches
- `e`/`E`/`C` — sticky expand mode (unchanged)
- Fold markers: `▶` = collapsed, `▼` = expanded (ASCII: `>` / `v`)

### 项目根 AGENTS.md 注入 (Story 35.7 / Architecture Decision 47)

进程 spawn 时自动读取项目根 `AGENTS.md` 并作为 `project_doc` cached section 注入 system prompt，对齐 AGENTS.md 行业标准（Linux Foundation AAIF 托管、30+ 工具原生读取；机制同 CLAUDE.md）。详见 [docs/agents-md-injection.md](docs/agents-md-injection.md)。

- **落点**：`kernel/sections.go registerSections` 在 `agent_instructions` 之后、`memory` 之前注册 `project_doc`（`cached=true`）；helper `internal/config.FindNearestAgentsMD(startDir, projectRoot)` 仿 `internal/config/paths.go ProjectDir` 向上遍历（nearest-wins，边界=projectRoot 不越界）。
- **冻结快照**：eager 闭包捕获（仿 `agent_instructions`，强于 `memory` 的 lazy ComputeFn）——spawn 时读盘一次、`Invalidate`（specialize 重建 prompt）也不重读，保护 LLM prompt cache 命中率（同 35-2 教训）。注入正文经 `Build()` → `proc.FinalSystemPrompt` → `process-meta.json` 的 `system_prompt` 字段可见。
- **排他只认 `AGENTS.md`**：硬编码文件名，**绝不**回退读本仓库根写给 Claude Code 的 `CLAUDE.md`（避免内容错位 + 文件双主人 + 文件名冒名三重冲突，见 `SPEC-agents-md-injection` Non-goal）。
- **降级 + 截断**：`ProjectConfig==nil`/文件缺失/读失败 → 空段（显式 `os.ReadFile` error 处理，不靠 `Build()` 的 panic recovery）；超 `config.MaxAgentsMDBytes`（64 KiB，仿 Story 48.6 `max_output_bytes`）→ UTF-8 边界安全截断 + 尾标记 + `log.Printf` 警告，进程不 crash。
- **默认开 + 可禁用**：`agent.yaml` 的 `project_doc: false`（manifest `ProjectDoc *bool`，nil=开，仿 `planning`）禁用，传导至 `proc.ProjectDocInjection`（`NewProcess` 默认 true）。无 agent 的直接 spawn 默认开。⚠️ 当前架构进程工作目录==`ProjectConfig.ProjectDir`（无独立 cwd 字段，`spawn.go SetWorkDir(PID, ProjectDir)`）：项目内是项目根，项目外是执行命令的目录，真实 spawn 只命中这一级；nearest-wins 语义由单元测试喂深 startDir 验证。

## BMAD Workflow

Story artifacts live in `_bmad-output/implementation-artifacts/`. Sprint status tracked in `sprint-status.yaml`. Development follows the BMAD pipeline: create-story → ATDD → dev-story → code-review → traceability.

## Known Test Issues

- resume 后要断言进程仍存活或查 `ListResumable` 的测试：mock LLM 若立即返回 `complete`，进程会秒退并被 reap，产生竞态。用共享 mock 的 `mockLLMFile.parkOnRead`（`ipc/atdd_42_1_resume_ipc_test.go`）让进程停在首次 LLM Read，收到 `reached` 后再断言，断言完 `close(release)` 放行。

## Driver Token Semantics (Cache Hit Rate)

The `input_tokens` field has driver-dependent semantics:
- **DeepSeek / OpenAI**: prompt_tokens INCLUDES cached_tokens; hit rate = cached / input
- **Anthropic** (native API): input_tokens EXCLUDES CacheReadInputTokens; hit rate = cached / (input + cached)
- **CLI drivers** (claude-cli / cursor-cli / codex-cli): use OpenAI fallback semantics; the value is the sum over a whole CLI session, not the size of one prompt. Exception: claude-cli reports like Anthropic (`InputExcludesCache`)

To compare with context limits use `promptTokens()` (`kernel/reason.go`), never raw `input_tokens`: it adds cached tokens back for Anthropic and returns 0 for CLI drivers.

See `internal/dashboard/inspector/meta_lens.go:ComputeCacheHitRate` for branching.

**推理 token 数**（Story 79.6）：`ReasoningTokens`（steps.jsonl / IPC 的 `reasoning_tokens`）是 provider 上报的原值，各家口径不同：
- **OpenAI Chat / Responses / Anthropic / codex-cli**：是 output 的**子集**（`completion_tokens_details.reasoning_tokens`、`output_tokens_details.reasoning_tokens`、`output_tokens_details.thinking_tokens`、`reasoning_output_tokens`）。codex 已核实：codex-rs `codex-api/src/sse/responses.rs` 直接取 Responses 的 `output_tokens_details.reasoning_tokens`。
- **Gemini**：`thoughtsTokenCount` 与 `candidatesTokenCount` 按**分开报**处理，`OutputTokens` 不含思考部分。依据：官方 thinking/tokens 文档（Interactions API）把 thought tokens 列为与 output 并列、可加和的独立桶，计费为「output + thinking」之和；generateContent 的这两个字段文档未逐字说明，属同源推断。
- claude-cli 在 result 帧带 `output_tokens_details` 时读取。⚠️ **未核实** CLI 是否真的转发该字段（本机没有真实 claude-cli raw.jsonl 可查），不转发时恒为 0。cursor-cli、qwen-cli 没有数据源，恒为 0，不估算。
- 🔴 只作观测，**不并入** `TokensUsed`、`OutputTokens` 或任何 `Cum*`，也不做「输出减推理」。目前只有单步数据（Meta lens 的 `Reasoning:` 行，>0 才显示），进程级累计未做。

## Reasoning Effort (Epic 55)

`ProviderConfig.reasoning_effort` (`drivers/llm/config.go`) configures discrete reasoning strength — the离散等级语义 that OpenAI/Anthropic/Gemini newest models have converged on, replacing the legacy `thinking_budget(int)`. **透传语义（spec owner 决策 2026-06-14）**：rnix 原样下发该字符串，**不校验、不映射、不维护规范等级集**。SDK 的 effort 字段均为开放 `string` 类型且无运行时校验，因此 `xhigh`（OpenAI gpt-5.1-codex-max+）及厂商未来新增等级无需改代码即可透传——实现禁止 `switch`/枚举白名单。写错的值由底层 API/CLI 自行报错或降级。

各 driver 的 effort 支持形态对照（详见 `_bmad-output/implementation-artifacts/investigations/llm-driver-effort-level-investigation.md`）：

| Driver | 机制 | 写入位置 | 已知取值 | 备注 |
|--------|------|----------|----------|------|
| `openai` | API 参数 | `ChatCompletionNewParams.ReasoningEffort` | none/minimal/low/medium/high/**xhigh**/max（小写） | 空=省略字段；⚠️ GPT-5.4+ 在 Chat Completions 上 effort≠none 时不能调工具，直连 OpenAI 新模型请用 `openai-responses` |
| `openai-responses` | API 参数 | `ResponseNewParams.Reasoning.Effort` | 同 openai | **Story 79.5a**：Responses API；`reasoning_summary` 默认 `auto`（不设则推理完全不可见），保留值 `off` 表示不发；支持工具与推理项跨轮回传（79.5b） |
| `anthropic` | API 参数 | `MessageNewParams.OutputConfig.Effort`（stable 非 beta） | low/medium/high/xhigh/max（小写） | **Story 79.1**：effort 与 thinking 类型独立；`thinking_mode`（透传到 `thinking.type`）留空时按三级推导：设了 effort → `adaptive`、设了 budget → `enabled`、都没设 → 不发；唯一保留值 `omit` 不透传，表示不发 thinking 字段，用于恢复「只发 effort」的旧请求形态；`thinking_display` 默认 `summarized`；`thinking_budget` 仅用于 extended thinking（Claude 4.5；4.7+ 返回 400；DeepSeek `/anthropic` 忽略）；未配 `max_tokens` 时的默认值：开思考 32000（流式）/ 16000（call）；没开思考 32000（流式，第三方端点 8192，Claude 3 保持 4096）/ 4096（call） |
| `gemini` | API 参数 | `ThinkingConfig.ThinkingLevel` | **MINIMAL/LOW/MEDIUM/HIGH（大写！）** | **迁移**：level 与 `thinking_budget` **互斥**（Gemini 3 同传两者报错）；level 非空时不传 budget；budget 保留给 Gemini ≤2.5 |
| `claude-cli` | CLI flag | `--effort <value>`（内置 args → effort → extraArgs） | 透传 | 旧版 CLI 不识别 `--effort` 会自行报错（见「Claude CLI Driver 兼容性约定」，MVP 不做 probe） |
| `codex-cli` | CLI flag | `-c model_reasoning_effort=<value>` | 透传 | 空=不追加 |
| `cursor-cli` | **不支持（no-op + warning）** | — | — | thinking level 绑在 model 名后缀（如 `sonnet-4.5-thinking-high`），无独立 effort 参数；factory 配置非空时记 warning |
| `qwen-cli` | **不支持（no-op + warning）** | — | — | Qwen3-Coder 无 effort 概念（仅 non-thinking）；factory 配置非空时记 warning |

⚠️ **大小写不统一陷阱**：透传语义下 rnix 不转换大小写——Gemini 的 `ThinkingLevel` 是**大写**（`HIGH`），OpenAI/Anthropic 是**小写**（`high`）。为 gemini provider 配 `reasoning_effort` 必须写大写（agent.yaml 入口同样适用此陷阱）。

**解析优先级（四级兜底，`kernel/spawn.go`，与 model 同构）**：`opts.ReasoningEffort`（per-spawn：CLI `--reasoning-effort`、AgentShell `spawn --effort`、compose、intent）> `agent.Manifest.Models.ReasoningEffort`（`lib/agents/{name}/agent.yaml` 的 `models.reasoning_effort`）> driver 快照（`providers.yaml` 实例级）> 透传 `""`（API/CLI 原生默认）。高级别非空即胜出。⚠️ **providers.yaml 一旦设值即成该 provider 的事实地板**——agent/任务都没指定时，落到的是 provider 值而非 API 原生默认（第 4 级仅在前三级全空时到达）。

配置文档与示例见 [docs/reasoning-effort.md](docs/reasoning-effort.md)。

## 免疫系统检测语义与存储约定 (IN-3)

`kernel/immune.go` 的 `syscall_freq` 检测经 IN-3（2026-07-30）修复确定性误报退化。碰免疫检测/威胁库/Sec 面板任务前先读[卷宗](_bmad-output/implementation-artifacts/investigations/immune-false-positive-degeneration-investigation.md)。

- **三重门，缺一不报**：`cur > mean+3σ` **且** `cur > minAnomalyFloor(5)` **且** `cur > SyscallMax×histMaxGrowthFactor(1.5)`。旧实现只有第一条，对出现率 p≲0.1 的稀有 syscall 单次正常调用必报（偏差倍数 = 样本数，纯基率算术），重尾混合负载下正常长任务也必越界。`SyscallMax` 为 0/缺失时跳过增长门（兼容 legacy profile）。
- **只统计进程自己发起的调用**（`immuneSyscalls` 白名单）：`Driver*` 等驱动事件和 `Compact`、`Suspend` 等内核事件不计入，新增 syscall 时要考虑是否加入。同一进程同一 syscall 报过后，计数翻倍才再报（`realertFactor`）。失败的运行不进基线；旧 profile 里的非 syscall 统计在启动时清掉。
- **威胁签名只标注、不报警**：`MatchThreat` 命中**不再**短路。顺序恒为「统计检验先行 → 命中则 Detail 追加 `matches known threat <id> (created <date>)` 并跳过重复铸签名」。`AnomalyAlert.Deviation` 恒为当前实测（旧实现填签名冻结的历史阈值，违反 provenance 原则）。
- **威胁库唯一写路径 = `ImmuneStore.RewriteThreats`**（`SaveThreat` append-only 已删）。内存为准：`upsertThreat` 同 `(template,type,metric)` 键替换；`Start` 跑一次清洗（去重留最新 + `threat_ttl_days` 默认 30 + `max_threats` 默认 500，0 = 关闭）。纠错口 `rnix immune forget <template> [--metric M] | --all`（IPC `immune_forget`）。
- **store 按项目分桶**：`<dataDir>/immune/<projectID>/{<template>.jsonl, profiles/, threats.jsonl}`，`projectID` = `config.ProjectDataID(ProjectDir)`，无项目上下文落 `"global"`。⚠️ 内存 `profiles`/`threats` 键为 scoped（`immuneScopedKey`），但 similarity / coopHistory / `AgentTemplateForPID` **保持 agent 级全局语义不分桶**。旧顶层文件被忽略——这就是存量污染数据的清洗方式，勿写迁移代码。
- **`syscall_freq` 名不副实**：实为 lifetime-count 检验（累计计数 vs 完整运行总量，无时间窗）。枚举字符串值**不可改**（threats.jsonl / `AlertWire.Type` / dashboard `AlertTypeColor` 兼容），正名只在注释与文档层。
- 空 `agentTemplate` 的裸 spawn 在 `OnProcessStart` 直接 no-op（无行为身份，共享 `""` 桶只会制造跨负载误报）。

## 循环检测阈值语义 (Story 70.1)

**新不变量：结果重复是循环判定的必要条件。** `kernel/loop_detector.go` 两条轨道均把 tool result hash 混入判据——细粒度 = `(actionType, toolPath, toolInput, result)`，粗粒度 = `(actionType, toolPath, result)`（仍忽略 input，捕捉「LLM 变参数但结果不动」的 thrashing）。修复前粗粒度 hash 对所有 `Bash` 调用是同一常量，「连续 30 步 Bash」即挂起，与是否原地打转无关——长跑编排器每跑完一个 story 撞线一次。

- **默认值**：`DefaultLoopThreshold` 30（挂起线 60）、`DefaultCoarseLoopThreshold` 60（挂起线 120）。结果判据落地后粗粒度退化为纯兜底，故阈值抬高而非收紧。
- **三级解析**：`SpawnOpts` > `agent.yaml` 的 `loop_threshold` / `coarse_loop_threshold` > 默认常量（`applyLoopThresholds`）。⚠️ 判定用 `!= 0` 而非 `> 0`——照抄 StepTimeout 的 `> 0` 会让负数被当「未设置」，禁用意图静默消失。**不入** CLI flag / IPC wire（运维逃生阀由 manifest 提供）；随 `proc-info.json` 的 `launch` 落盘，resume 后沿用。
- **结果 hash 取全批顺序敏感聚合**（`ToolResultHash`，含 `Error`）。⚠️ 禁止按下标配 `toolCallsAcc[i]` 与 `resp.ToolCalls[i]`——`tool_exec.go` 的 parse_error / think / unknown tool 三分支 `continue` 时不 append，对应关系不成立。action 侧仍只取 `ToolCalls[0]`（deferred-work 已登记），该不对称是刻意的：结果侧取全批更保守（更易判为「不同」= 更少误报）。
- **滞后一格**：检测点在 `executeToolCalls` **之前**，本步 result 尚不存在，故传入的是**上一个** tool_call 步骤的结果 hash（首步哨兵 `0`）。保留「执行前拦截」避免真死循环在挂起前多跑一次副作用工具（`git commit` / `spawn` / `rm`）；连续同 action 同 result 的真循环其 result 序列亦全同，错位只把触发点从 2N 推到 2N+1。
- **已知局限**（不得掩盖）：结果含时间戳 / PID / 随机 ID 时两条轨道**均永不触发**。这是该不变量的固有代价，兜底是 `--max-steps` / `MaxTokens` / `MaxCost` / `StepTimeout` 四道独立闸门。
- **写测试须知**：新默认值 30/60 下「40 步各异」这类反证会**真空 PASS**（40 撞不到 60，判据一行未改也绿）。反证必须显式构造小阈值 `NewLoopDetector(3, 5)`。

**三种零值约定并存对照**（加旋钮前先确认落在哪一栏，勿盲目对齐相邻字段形状）：

| 旋钮 | 类型 | `0` 的含义 | 负数 | 禁用方式 |
|---|---|---|---|---|
| `StepTimeout` | duration 字符串 | **禁用**超时检测 | — | 设 `0` |
| `CompactTimeout` | duration 字符串 | 回落**派生值**（driver 超时 ×4），地板 30s（**无**禁用语义） | — | 不可禁用 |
| `loop_threshold` / `coarse_loop_threshold` | **int 步数** | 回落默认 30 / 60 | **禁用该轨道** | 设负数（如 `-1`） |

## 循环检测警告机制 (Story 70.2)

`LoopWarning` 只发 `LoopDetected` 事件并记日志，**不**向上下文追加消息（`kernel/reason.go` 的 `handleLoopDetection`）。原因：注入的消息会以 `RoleUser` 身份在之后每次 BuildPrompt 中重放，而「换个方法」对按既定流程执行的编排器是错误建议。注入在真循环时是否有用，目前没有证据，不等于已证明无用。

判断一处上下文改动是否破坏 prompt 缓存，看两点：写入位置是否在已缓存前缀之内，内容是否逐步变化。向尾部追加静态内容两条都不占，不影响缓存命中。

**已知缺口**：LLM 对循环检测零感知。`selfSuspend` → `suspendProcess` 只写 `proc.SuspendReason` 并 emit `Suspend` 事件；resume 路径只有 `"context_full"` 会改上下文（`resumeFromContextFull`，`kernel/resume_state.go`），`"loop_detected"` 不匹配，所以进程是被**静默**挂起的。运维侧靠 `LoopDetected` 事件观测（dashboard timeline / strace 按 syscall 名消费；payload `step`/`threshold` 视为兼容约定）。

## Wiki Knowledge Base（跨项目研究资料）

Path: /mnt/disk0/project/note/claude-obsidian

当需要本项目代码之外的研究上下文时（尤其是 emergent 子系统：stem agents / skill synergy / immune system / feature profiles）：

1. 先读 `wiki/hot.md`（约 500 词最近上下文）
2. 不够再读 `wiki/index.md`
3. 涉及智能涌现设计决策时，读 `wiki/questions/Research - Emergent Intelligence for Agent OS.md`——包含 rnix 各子系统 ↔ 2025-2026 研究（DGM/SEAL/AlphaEvolve、bandit 技能选择、技能库终身学习、轨迹异常检测、多智能体涌现）的映射表与升级路径
4. 需要单篇细节再读 `wiki/sources/` 与 `wiki/concepts/` 下的对应页面

不要为一般编码问题或本项目已有文档能回答的问题读 wiki。
