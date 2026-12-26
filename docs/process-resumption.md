# Process Resumption

本文档说明 Rnix 进程恢复的设计哲学、命令、与故障排查。Rnix 自 Epic 42 起把"Dead 是终态"的 Unix 默认语义升级为"Dead 是冻结状态"：进程数据保留在磁盘上直到 gc 清理，任何 Dead/Zombie 进程都可以通过 `rnix resume` 命令复活继续推进。

## 为什么 Dead 不是终态

2026-05-16 EchoMatrix 长任务诊断报告暴露了一个反复出现的痛点：明明磁盘上有完整的观察数据（`~/.local/share/rnix/projects/<项目>/steps/<uuid>/` 下的 `steps.jsonl` / `events.jsonl` / `ctx-profile.json` / `process-meta.json` / 可选 `checkpoint.json`），但 daemon 崩溃后 / 用户手动 kill 后 / 进程自然 complete 后却无法继续——状态机锁死了恢复入口。

对抗性审查后选定 **Bundle 1（A5 + B1 + C1）** 方案：

- **A5 状态机零改动**：不引入新的"Frozen"状态，沿用 Dead/Zombie/Suspended。Resume 不是状态转换，而是基于历史"造一个新进程"。
- **B1 双模式 UUID**：默认 `rnix resume <uuid>` 继承原 UUID（续跑语义），`--fork` 切到新 UUID + `origin_uuid` 链路（探索语义）。
- **C1 best-effort checkpoint**：运行中每 5 步或 30 秒写一次 `checkpoint.json`；挂起和 daemon 正常停机时再同步写一次，记下准确的停止位置。失败不阻塞主推理循环。

设计文档详见 `_bmad-output/test-artifacts/decision-42-4-time-travel-reuse.md` 和 ADR `Decision 40`。

## Resume 模式对比

| 模式 | 命令 | UUID | 用途 |
|------|------|------|------|
| 续跑 | `rnix resume <uuid>` | 继承原 UUID | 挂起、退出或 daemon 崩溃后接着跑 |
| 分叉 | `rnix resume --fork <uuid>` | 新 UUID + origin_uuid | git 式探索 |
| 截断分叉 | `rnix resume --fork --from-step N <uuid>` | 新 UUID | 从历史中段重试 |
| 从录制处分叉 | `rnix replay <id>` 中的 `fork` | 新 UUID | 从录制里看到的那一步继续；等同于带对应步数的 `--fork --from-step` |
| Compose 节点 | `rnix compose resume --node <name>` | 复用上述 | DAG 失败节点单独恢复 |

实现层面：
- 所有状态（Suspended / Dead / Zombie，在内存或只在磁盘）走同一个函数 `resumeFromDisk`（`kernel/resume.go`）。
- 对话历史从 `checkpoint.json` 和 `steps.jsonl` 里取较新的一份。checkpoint 损坏时自动改用 `steps.jsonl`。
- 分叉：新 PID + 新 UUID，`OriginUUID` 字段链接到父，便于 Dashboard 显示血缘。
- 截断分叉：`--fork --from-step N` 从 `steps.jsonl` 截断重放，有没有 checkpoint 都可以。不带 `--fork` 时，只要存在 checkpoint 就不能回退到别的步。

## 恢复哪些内容

| 内容 | 来源 |
|------|------|
| system prompt | `process-meta.json` 里冻结的原文，恢复前后逐字节相同；文件缺失时重新合成（有损，会记日志） |
| 对话历史 | `checkpoint.json` 或 `steps.jsonl` |
| provider、model、工具白名单、MCP 挂载、token 累计 | `proc-info.json` |
| 启动参数：step timeout、token/花费上限、fallback、循环检测阈值、compact 阈值、grace period、planning、language 等 | `proc-info.json` 的 `launch`；旧数据没有这一项，step timeout 回落 5 分钟，其余用默认值 |

- **正在等子进程的父进程**：恢复后继续等同一个子进程；子进程已经结束的，直接取它的结果，不会重复派生。分叉出来的进程不接管原来的子进程。
- **正在执行意图的进程**（`rnix apply`、`IntentExecute`）：恢复后接着执行同一个意图，见下文「被中断的意图」。
- **挂起时被打断的其他工具调用**：补一条「已中断，可能没有执行」的结果，由模型自行确认当前状态。
- **因 `context_full` 挂起的进程**：恢复时先压缩上下文，再继续推理。

### 被中断的意图

意图树保存在 `<数据目录>/intents/<intent-id>.json`，daemon 重启后仍可用 `rnix intent list` 查看。执行意图的进程被暂停、被杀掉，或 daemon 停止时，意图变为 `interrupted`，不算失败，也不占用重试次数。

- **暂停或 daemon 正常停止**：子任务和发起进程一起挂起。发起进程恢复后，已完成的子任务不重跑，没跑完的接着跑，模型拿到的是意图的真实结果。
- **发起进程被杀，或 daemon 被强杀**：来不及记下停在哪里。用 `rnix intent resume <intent-id>` 恢复发起进程，并让它继续这个意图；已完成的子任务不重跑，没跑完的重新开始。这一步要靠模型重新发起调用。
- 接上原来的子任务后，它的超时重新计时。
- 分叉出来的进程不接管原来的意图。

已结束的意图默认保留最近 200 个，在 `~/.config/rnix/config.yaml` 里调整；未结束的不会自动删除：

```yaml
intent:
  history_max: 200   # 0 = 全部保留
```

### CLI provider 的限制

`claude-cli`、`codex-cli`、`cursor-cli`、`qwen-cli` 由外部 CLI 自己管理会话和对话历史。rnix 记下会话 ID，恢复时让 CLI **接着原来的会话继续**：没做完的接着做，已经答完的只发送 `--new-input` 的内容。额度恢复和瞬时错误重试也走同一条路径。

以下情况无法续接，会开一个新会话，**从原始任务重新开始，已经做过的步骤可能重复执行**。此时 rnix 打印警告、记录 `ResumeWarning` 事件，并在任务文本后面注明「这是继续之前的任务」，附上 `--new-input` 的内容和上一轮的结果：

- 中断时 CLI 还没有任何输出，或进程由不支持续接的旧版 rnix 启动；
- CLI 已经没有这个会话（例如被它自己清理，或工作目录变了）；
- 恢复时换了 provider，或之后由 fallback provider 完成了一次调用；
- 使用 `--from-step`；
- 对 `cursor-cli`、`qwen-cli` 使用 `--fork`（`claude-cli` 和 `codex-cli` 支持分叉会话，原会话不变）。

其他说明：

- 续接已用真实的 claude 和 codex 验证。`cursor-cli` 和 `qwen-cli` 按官方参数实现，未经实测。
- 不对这类进程做自动 compact，由 CLI 自己管理上下文。

### 脚本（`rnix run`）的限制

脚本执行到哪一句只保存在 daemon 内存里：

- 按 Ctrl-C 或在 Dashboard 按 `p` 会暂停脚本和它启动的 agent。用 `rnix resume <uuid>` 或 Dashboard 的 `r` 从暂停处继续，PID 和 UUID 不变。
- 不支持 `--fork`、`--from-step` 和 `--new-input`。
- daemon 停止后脚本无法继续，会记录为 `dead`（原因 `interrupted`），需要重新运行。脚本启动的 agent 可以单独恢复。

### supervisor 的限制

- 暂停受监管的子进程不会触发重启，supervisor 会等它恢复。
- 暂停 supervisor 会连同子进程一起暂停，用 `rnix resume <uuid>` 或 Dashboard 的 `r` 从原处继续；同样不支持 `--fork`、`--from-step` 和 `--new-input`。
- 子进程因预算、上下文已满或循环检测**自行挂起**时，按重启策略处理：要重启就先结束旧进程，再启动新的，不会两个同时存在；旧进程的数据保留，可以用 `rnix resume <uuid>` 单独继续。策略为 `temporary` 时不重启，supervisor 等它恢复。
- 重启策略仍按配置执行：例如 `one_for_all` 下别的子进程失败时，已暂停的子进程也会被结束并重新启动。
- daemon 停止时整棵树都会结束，包括已暂停的；下次启动按 `init.yaml` 重新创建。

## 韧性与 gc 协同

daemon 崩溃时来不及写最后的 checkpoint，此时用 `steps.jsonl` 里更新的步骤，最多丢失正在进行的那一步。checkpoint.json 也是进程历史目录 `steps/<uuid>/` 下的文件之一，gc 清理 UUID 目录时一并清除——这是预期行为，因为 gc 只清 Dead/Zombie 进程（AC#3），而 Suspended/Running 进程永久豁免（用户主动 resume 之前 checkpoint 不会被回收）。

gc 策略（Story 42.5）：

```yaml
# ~/.config/rnix/config.yaml
gc:
  retention_days: 30   # 删除 dead_at 早于 30 天的条目；0 = 关闭
  max_entries: 500     # 每个项目保留最多 500 条历史；超出按 dead_at 升序清理；0 = 关闭
  interval_seconds: 3600  # 后台扫描周期，最小 60，默认 3600 (1h)
```

### 压缩

已结束的进程一天没有写入后，daemon 在后台把它的 `steps.jsonl`、`events.jsonl`、`raw.jsonl` 压缩为同名的 `.zst` 文件（小于 64 KB 的不压缩），通常只剩原来的 1/10 到 1/80。

```yaml
gc:
  compress_after_days: 1   # 多少天没有写入后压缩；0 = 关闭，已压缩的仍可读取
```

- 所有 rnix 命令照常读取；`rnix resume` 续写前会自动还原，需要相应的磁盘空间。
- 压缩后先完整读回校验，再删除原文件；运行中和挂起的进程不压缩。
- 直接看文件用 `zstd -dc steps.jsonl.zst`；还原用 `zstd -d --rm <文件>`。**旧版 rnix 读不了压缩后的文件**，降级前要先还原。
- 配置值写错，或 `config.yaml` 无法读取、无法解析时，不压缩。

边界：
- `retention_days` 与 `max_entries` 同时配置时取并集（命中任一即清理）。
- 两项都为 0（默认）时不清理进程目录，`rnix gc --dry-run` 会直接说明。`raw.jsonl` 另有默认生效的上限，见 [raw-request-logging.md](raw-request-logging.md#留存)；它不影响恢复。
- Running/Suspended 永远豁免（即使 `dead_at` 字段为空且 `created_at` 已超期）。
- `proc-info.json` 损坏 / `dead_at` 字段为空 → 保守跳过，warning 日志。

CLI 操作：

```bash
rnix gc --dry-run        # 预览候选（表格）
rnix gc --dry-run --json # 预览候选（JSON，脚本友好）
rnix gc                  # 实际清理；> 100 条会提示 [y/N]
rnix gc --force          # 跳过提示直接清理
rnix gc --json           # JSON 输出（隐含 --force）
```

## 故障排查

常见错误消息（均为 `ErrNotFound` / `ErrInvalid`）：

- `ErrNotFound: process data has been garbage collected (UUID xxx)`
  — gc 已自动清理。检查 `gc.retention_days` / `max_entries` 配置；如果想保留更久，调大数值并重启 daemon。
- `ErrNotFound: no data found for UUID xxx: never spawned or never persisted`
  — UUID 拼写错误，或历史目录 `steps/<uuid>` 被手动删除。`rnix ps -a --uuid` 查实际可用 UUID。
- `ErrInvalid: from_step N invalid (must be >= 0)`
  — `--from-step` 必须非负。
- `ErrInvalid: from_step N exceeds total steps M`
  — `--from-step` 超过 steps.jsonl 的实际行数。
- `ErrInvalid: from_step N requires history path; checkpoint at step M (full snapshot, no partial replay); use --fork`
  — 不带 `--fork` 不能回退到别的步，加上 `--fork` 重试。
- `ErrInvalid: process with UUID xxx is in Running state, cannot resume`
  — 进程还在跑。先 `rnix suspend <pid>` 暂停，或等待 complete。

### Dashboard 显示

- `rnix top`：默认隐藏 Dead 进程；历史记录用 `rnix ps -a --uuid` 或 `rnix dashboard` 查看。
- `rnix dashboard`：Inspector → Lineage tab 显示 `OriginUUID` 链 + 截断标记（`Truncated=true` 表示链超 32 层或检测到循环）。
- Process detail panel: 显示 `ResumedFromStep` 字段，方便分辨续跑还是新 spawn。

## 引用

- `_bmad-output/problem-solution-2026-05-16.md` — Bundle 1 决策动机
- `_bmad-output/implementation-artifacts/42-1-resume-mechanism-layer.md` — `ResumeWithOpts` + `OriginUUID` 设计
- `_bmad-output/implementation-artifacts/42-2-resilience-checkpoint-and-daemon-scan.md` — checkpoint 与 daemon 启动扫描
- `_bmad-output/implementation-artifacts/42-3-observability-from-step-dashboard-lineage.md` — `--from-step` 与 Lineage
- `_bmad-output/implementation-artifacts/42-4-ecosystem-time-travel-compose-resume.md` — Compose 节点 resume + Time Travel 边界决策
- `_bmad-output/implementation-artifacts/42-5-governance-gc-and-documentation.md` — gc 策略 + 本文档
- `_bmad-output/test-artifacts/decision-42-4-time-travel-reuse.md` — Time Travel 与 Resume 关系决策
- `_bmad-output/planning-artifacts/architecture/core-architectural-decisions.md` — ADR Decision 40
