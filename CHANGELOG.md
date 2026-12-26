# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.20.0] - 2026-12-26

Theme: **Say What You Do** — limits and options that were silently ignored now take effect, failures are reported as failures, and the documentation matches the program.

### Before You Upgrade

- **Compose files are checked strictly.** An unknown or misspelled field is an error now. Remove it, or give your own fields the prefix `x-`.
- **`timeout_ms` in compose files covers the whole run of a node**, including pauses. Raise values that were meant for a single request.
- **`--max-steps` now stops claude and qwen too.** Raise it if your runs need more turns.
- **Scripts that call rnix**: `kill`, `suspend`, `resume`, `strace`, `log`, `record` and `top` exit with 1 on failure, and `rnix skill list --json` reports the source `local` instead of `builtin`.
- Coming from 0.18.0 or earlier, read the notes of the versions in between too. Records of finished processes are compressed since 0.19.0, and older versions cannot read them. From 0.15.0 or earlier: old `raw.jsonl` files are deleted when the new daemon starts, unless you turn that off.
- Restart the daemon after upgrading (`rnix daemon stop`).

### Added

- `rnix ps -a` shows past processes without a running daemon, `rnix strace` works
  on ended processes, and `rnix --version` prints the version.
- WebFetch and web search use the proxy from `HTTPS_PROXY`, `HTTP_PROXY` and
  `NO_PROXY`. WebFetch checks the address of a page before it asks the proxy for it.
- gemini providers support `base_url` and `max_tokens`.
- Compose files: `skills`, `candidates`, `sla` and `max_parallel` take effect. A node
  starts as soon as the nodes it depends on are done.
- Dashboard: `f` forks a process, the detail pane and the help scroll, and
  `RNIX_ASCII=1` applies everywhere.
- Dashboard: `A` or `rnix dashboard --follow` selects the most active process until
  you select one yourself. It is off by default.
- `--json` works for `rnix daemon start`, `stop` and `status`, `rnix config show` and
  `rnix heartbeat status`.
- `rnix skill update --force` allows a downgrade. Without it, an older version in the
  registry is not installed.

### Changed

- **Compose files with unknown fields are rejected** instead of ignoring them. Use the
  prefix `x-` for your own fields. `context_budget` never had an effect; use
  `max_tokens`.
- **`timeout_ms` in compose files limits the whole run of a node**, including the time
  it is paused.
- **`--max-steps` applies to claude and qwen**, as the number of turns of the CLI. This
  includes the limit of 90 steps for the sub-tasks of `rnix apply`. codex and cursor
  have no such option; the event `MaxStepsNotEnforced` says so.
- **`kill`, `suspend`, `resume`, `strace`, `log`, `record` and `top` exit with 1 on
  failure**, and all but `top` print an error object with `--json`. `kill --json`
  prints `{"pid", "signal"}`.
- **`rnix replay` forks through resume**, with the commands `append`, `show`, `continue`
  and `cancel`. `set prompt`, `remove` and `replace` are gone.
- `rnix replay` has no `diff` command any more. Recordings never contained the
  context snapshots it compares.
- `rnix init` no longer creates `.rnix/config.yaml`, which was never read.
- `rnix top` calls its column `SKILLS`, which is what it shows; `rnix immune status`
  shows agent and project in separate columns; `rnix skill list` calls skills that
  were not installed from the registry `local` instead of `builtin`.
- A CLI provider may be silent for 15 minutes instead of 5 before it counts as hung.
- A supervisor waits before repeated restarts of a child (up to 30 seconds), and
  `max_restarts: N` allows N restarts.
- When the API rejects a request as too long, the context is compacted and the
  request sent once more. Compaction counts towards tokens and cost.
- Results of all tools are cut at their declared limit; for MCP tools it is 25,000
  tokens.
- SkillManage writes to the project of the calling process, and refuses to outside
  of a project or for tools that the caller does not have.
- The default agent remembers which skills helped per project.
- `memory.inject.order` accepts only `global_first` and `project_first`.
  `overflow_policy`, which had no effect, is gone.
- Unknown fields in `providers.yaml` are reported in the daemon log.
- The daemon log is rotated at 10 MiB.

### Fixed

- **Tools**: Grep searches files with very long lines and over 50 MB; Read, Grep and
  Glob can be cancelled and do not hang on named pipes; Bash accepts `timeout` as
  `"30s"` and reports invalid arguments instead of running them as a command.
- **MCP**: a server that hangs is restarted, one huge result fails only its own call,
  and all pages of `tools/list` are read.
- **Scheduled tasks** do not overlap, and an expression that never matches is an error.
- **LSP** requests have time limits and no longer block other directories.
- SkillManage could delete the whole skill directory when given the name `.`.
- **LLM providers**: errors for invalid keys, daily quotas and long contexts are
  recognised for gemini; a failed tool call is marked as failed for the model; large
  integers in tool arguments keep their digits (not with gemini); codex runs outside
  of git repositories and its file changes, searches and MCP calls appear as steps;
  very long prompts reach the CLIs.
- **Compose, scripts and intents**: failed and skipped nodes are shown with their
  reason, `ok` in the JSON output is accurate, `compose resume` runs nodes that never
  started, and quotes, empty strings and `parallel` errors work in scripts.
- **agtest** ends its agents after a timeout or Ctrl-C.
- **Dashboard**: cache hit rates never exceed 100%, times leave out pauses, failed
  requests are retried, narrow terminals no longer crash it, and Ctrl+C works
  everywhere.
- **Dashboard filter**: `r`, `z`, `X` and Esc act on the open Timeline filter. `r`
  resumed the selected process instead. A replay switches panes with Tab and `1`–`8`.
- **`rnix mcp reload`** applies to agents started afterwards, not only to `mcp test`.
- **`rnix serve`** answers 504 instead of 502 when the model does not answer in time.
- A compose node with an `sla` counts once for the reputation of its agent, not twice.
- `rnix compose up` shows each node when it ends instead of all of them at the end.
- `break quality` in `rnix gdb` accepts text with spaces.
- Recordings contain the input tokens of each request.
- Several hints named commands that do not exist or do nothing.
- Stopping the daemon waits for all processes at once instead of one by one.
- A resumed process is watched by the immune system again.
- `rnix doctor` checks the providers of the project, and `RNIX_ENV` applies to
  `rnix run`.

## [0.19.0] - 2026-12-25

Theme: **Pick Up Where You Left Off** — processes on CLI providers continue their session, finished processes take a fraction of the disk space, and agents reach less by default.

### Before You Upgrade

- **Records of finished processes are compressed, and older versions of rnix cannot read them.** To keep them as they are, set this in `~/.config/rnix/config.yaml` before the new daemon starts:
  ```yaml
  gc:
    compress_after_days: 0
  ```
  The first run works through all existing records in the background and can take several minutes.
- **WebFetch refuses addresses on this machine and in private networks.** If your agents open a local server, set `web.allow_private_network: true` in the global `config.yaml`.
- **`rnix apply` asks before it runs the sub-tasks when started in a terminal.** Pass `--yes` to skip the question.
- **HTTP MCP servers with configured headers** must not redirect to another host. Configure the final address.
- Coming from 0.17.0 or earlier, read the notes of the versions in between too. From 0.15.0 or earlier: old `raw.jsonl` files are deleted when the new daemon starts, unless you turn that off.
- Restart the daemon after upgrading (`rnix daemon stop`).

### Added

- **Resuming a process on a CLI provider continues its session** instead of
  starting the task over. This also applies after a restart of the daemon, when a
  quota resets and when a failed call is retried. `--fork` works with claude and
  codex. If the CLI no longer has the session, the task starts over with a warning.
- **Records are compressed.** A day after a process finished, the daemon turns its
  `steps.jsonl`, `events.jsonl` and `raw.jsonl` into `.jsonl.zst` files, which are
  typically 10 to 80 times smaller. All rnix commands read them as before and
  resuming restores them. `gc.compress_after_days` in `config.yaml` sets the delay
  (0 = off). **Older versions of rnix cannot read these files**; `zstd -d --rm`
  turns them back.
- Tool limits per agent: `tools: [Read, Grep]` for a compose node, and
  `--tools=Read,Grep` for `rnix`, for `spawn` in scripts and for pipelines. They
  only narrow what the agent may use otherwise, and do not apply to CLI providers.

### Changed

- When a supervised process suspends itself (token or cost limit, full context, a
  loop) and its restart policy starts a new one, the old one is ended instead of
  staying suspended next to it. `rnix resume <uuid>` still continues it.
- **`rnix apply` in a terminal shows the sub-tasks and asks before it runs them**,
  as its help always said. With `--yes` or `--json`, or without a terminal, they
  run at once as before.
- **WebFetch no longer opens addresses on this machine and in private networks.**
  Set `web.allow_private_network: true` in the global `config.yaml` to allow it.
  Link-local addresses are always refused. Search backends are not affected.
- Task lists (`TaskCreate`, `TaskList`, ...) are kept per project instead of one
  for all.
- An HTTP MCP server with configured headers that redirects to another host is an
  error. Use the final address as its `url`.

### Security

- WebFetch reports a redirect to another site without contacting it.
- A process can no longer call the MCP servers of an unrelated process.
- Without `XDG_RUNTIME_DIR`, rnix refuses a socket directory in `/tmp` that
  another user created or can write to.
- A skill name with path separators can no longer place a link outside the skill
  bundle of the Claude CLI.

### Fixed

- The check for dangerous `Bash` commands looks at the commands that would run. It
  catches more forms of deleting `/` or the home directory, and no longer blocks
  words such as `reboot` in file names, commit messages and searches. It guards
  against accidents only; it does not contain an agent.
- **Supervisor**: pausing a supervised process no longer starts a second one next
  to it, and its supervisor waits until it is resumed. Pausing a supervisor pauses
  its children instead of ending them; `rnix resume` continues the tree.
- Killing a paused supervisor ends its children too. Supervised processes that are
  paused when the daemon stops are ended, since the next daemon starts the tree
  from `init.yaml` again.

## [0.18.0] - 2026-12-25

Theme: **Nothing Lost, Nothing Glossed Over** — intents survive a pause or a restart of the daemon and go on where they stopped, and interrupted, refused or cut-off work is no longer reported as success.

### Before You Upgrade

- **Let running `rnix apply` commands finish before you stop the old daemon.** It does not save intents, so they cannot be continued.
- **Scripts that check exit codes**: a refusal or a cut-off without any answer text, an intent that fails after an interruption, and `rnix skill update` with skills it could not update now exit non-zero.
- **Scripts that read `rnix intent list --json`** get sub-task results of up to 500 characters. Use `rnix intent status <id> --json` for the full text.
- Coming from 0.16.0 or earlier, read the 0.17.0 notes too, and the 0.16.0 notes when coming from 0.15.0 or earlier: old `raw.jsonl` files are deleted when the new daemon starts, unless you turn that off.
- Restart the daemon after upgrading (`rnix daemon stop`).

### Added

- Intents are saved and survive a restart of the daemon. One that was cut off is
  shown as `interrupted`; `rnix intent resume <id>` continues it. The 200 most
  recently finished intents are kept (`intent.history_max` in `config.yaml`,
  0 = all).

### Changed

- An intent whose process was paused or killed is `interrupted`, not `failed`.
- `rnix intent list --json` shortens sub-task results to 500 characters;
  `rnix intent status <id> --json` has the full text.
- After a restart of the daemon, `rnix apply` waits for as long as its process
  exists instead of 10 minutes.
- A final turn that was refused or cut off before any answer text now fails the
  process with `no answer: <stop reason>` instead of completing with an empty
  result. Refusals that come with a text still complete.
- Redefining an intent node that is being worked on ends its process first and
  then starts the new one. Before, both ran side by side.
- `rnix skill update` without names reports the skills it could not update and
  exits non-zero; the others are still updated.

### Fixed

- **Data**: garbage collection no longer deletes a process that is resumed while
  it runs. A resumed fork keeps its link to the original process.
- **Pause and kill** during a fallback provider call work as during the primary
  call; a pause used to end the process.
- **Compaction**: pausing a process during an automatic compaction no longer
  switches automatic compaction off, and the active plan survives more than one
  compaction.
- **Results**: slow clients always receive the final result; answers over 1 MiB
  are read completely; a stray output line of a CLI provider no longer discards a
  successful session; tool calls survive OpenAI-compatible endpoints that change
  the chunk id; failed Claude subagents are no longer recorded as successful.
- **Interrupted intents** go on where they stopped. Pausing `rnix apply` or
  restarting the daemon used to kill the running sub-tasks and lose the intent, and
  the command could still report success. Now finished sub-tasks are not run
  again, running ones are suspended and resumed with their process, and a failure
  is reported.
- **Intent updates** that are rejected leave the tree exactly as it was.
- **Supervisor**: when a child cannot be restarted, the other children are
  stopped with the supervisor instead of being left unattended.
- **Daemon**: a panic in a request handler closes that connection only, and
  requests over 1 MiB get an error message. One damaged immune profile no longer
  disables all the others, and agents that start at the same time no longer drop
  out of the similarity matrix.

## [0.17.0] - 2026-12-24

Theme: **Keys, Files & Records** — API keys stay with the endpoints you configured, agents cannot rewrite the configuration that controls them, and crashes, full disks or compaction no longer lose files, history or messages.

### Before You Upgrade

- **MCP servers that use one of rnix's API keys** need it in `mcp.yaml`: `env: { OPENAI_API_KEY: "${OPENAI_API_KEY}" }`. They no longer inherit it, and neither do commands that agents run with Bash.
- **Projects that send a globally configured key to a different `base_url`** need the key in the project's `.env`, or a provider with that address in the global `providers.yaml`.
- **Agents can no longer create or change files in `.rnix/` with Write or Edit**, except compose files.
- Coming from 0.15.0 or earlier, read the 0.16.0 notes first: old `raw.jsonl` files are deleted when the new daemon starts, unless you turn that off.
- Restart the daemon after upgrading (`rnix daemon stop`).

### Changed

- **Write refuses to replace a file that changed since the agent last read it.** The agent has to read it again first. Before, the other change was overwritten and only a warning given. Edit still only warns.
- **Agents cannot write rnix and git configuration that starts programs or widens access**: anything in `.rnix/` except compose files, `.git/hooks` and `.git/config`, and the credential stores that Read already refuses. This applies to the Write and Edit tools.
- **Commands run by agents and MCP servers no longer get the API keys rnix uses** (every `api_key_env` of an API provider or search backend). An MCP server that needs one names it in `mcp.yaml`: `env: { OPENAI_API_KEY: "${OPENAI_API_KEY}" }`. `${NAME}` in `env` is now replaced by the daemon's variable.
- **A project cannot send a key from the global configuration to an address the global `providers.yaml` does not use it for.** Put the key in the project's `.env`, or add a provider with that `base_url` globally.
- Process records are readable only by their owner; the daemon restricts an existing data directory when it starts.

### Fixed

- Write and Edit no longer follow symlinks out of the working directory.
- A crash or full disk while Write or Edit saves a file leaves the old file intact.
- Messages that arrive while the conversation is being compacted are kept.
- Half a line left in `steps.jsonl` by a crash no longer keeps the process from being resumed, and one failed write no longer stops the recording of steps, events and raw requests.
- A line in `.env` that cannot be parsed is skipped with a warning instead of keeping every process in the project from starting. The message no longer contains the line. Quoted values may span lines, and a byte order mark is accepted.

## [0.16.0] - 2026-12-24

Theme: **Reliability & Safety** — a full review of the code base followed by nine batches of fixes: processes resume with the same prompt, conversation and limits; interrupted answers and lost connections are no longer reported as success; only one daemon runs per data directory; tool restrictions reach sub-tasks and scheduled jobs; and the Dashboard shows complete, current data. Provider behaviour was tested against local servers, not the live APIs.

### Before You Upgrade

- **Old `raw.jsonl` files are deleted when the new daemon starts, and cannot be recovered**: those not written to for 30 days, and the oldest beyond 10 GB in total. They hold raw request captures and are not needed to resume a process. To keep them, add this to `~/.config/rnix/config.yaml` first:

  ```yaml
  gc:
    raw_retention_days: 0
    raw_max_total_mb: 0
  ```

- **`rnix serve` requires an API key.** Clients send the key printed at startup, or the one set in `RNIX_SERVE_TOKEN`.
- **Providers whose `api_key_env` names an unset variable fail** instead of sending a request without a key. Remove the setting for endpoints that need none.
- **Agents that declare only unknown tool names no longer start.** Patterns such as `Bash(git:*)` are not supported.
- Restart the daemon after upgrading (`rnix daemon stop`).

### Changed

- **raw.jsonl files are deleted automatically**: those not written to for 30 days, and the oldest beyond 10 GB in total. To keep them, set `gc.raw_retention_days` and `gc.raw_max_total_mb` to 0 before starting the new daemon. Other process data is still kept, and `rnix gc --dry-run` says so.
- Skills that the default agent picks by itself no longer restrict its tools. Limits set by the parent process still apply.
- Memory extraction and recall summaries are not run on CLI providers.
- An agent or skill whose declared tools are **all** unrecognised now fails to start with an explicit error; unknown names are logged. Previously they were dropped silently. (Skills that rnix auto-selects for an agent with no tool list of its own only log a warning.)
- A provider whose `api_key_env` is configured but unset now fails with an authentication error naming the variable, without sending a request. Remove `api_key_env` for endpoints that need no key.
- Resuming a process on a CLI provider (`claude-cli`, `codex-cli`, `cursor-cli`, `qwen-cli`) now prints a warning: the external session cannot be continued, so the task starts over. The input given with `--new-input` and the previous result are passed along, and these processes are no longer auto-compacted.
- `rnix resume --fork --from-step N` works whether or not a checkpoint exists.
- Providers with a third-party `base_url` no longer pick up the vendor SDKs' environment defaults (`OPENAI_*`, `ANTHROPIC_*`); only the key configured for that provider is sent.
- Only one daemon can use a data directory at a time. A second one (for example started from an environment with a different `XDG_RUNTIME_DIR`) exits with an error naming the running daemon.
- `rnix daemon stop` waits until the daemon has saved its state and exited.
- The daemon stays up while processes are running or cron jobs are scheduled, instead of exiting when no client is connected.
- Cron jobs run in the project they were created in, with its configuration and agents. Jobs created by earlier versions have no recorded project and keep using the global configuration.
- Disconnecting from a pipeline (including Ctrl-C) stops it.
- Pausing a process no longer ends the command that waits for it: `rnix -i` and `compose` keep waiting and continue when it is resumed. A process that suspends itself (budget, quota, loop detection) still ends the wait with exit code 2.
- Leaving `rnix gdb`, or losing its connection, removes the breakpoints and lets the process run on.
- An unknown supervisor `strategy` is rejected; without one, `one_for_one` applies.
- CLI providers are no longer limited to 4 concurrent sessions by default; set `max_concurrency` to limit them. API providers keep the default of 4.
- A final answer that exceeds the context, token or cost limit completes the process with a warning; the limits still suspend a process that wants to continue.
- The Anthropic driver asks for up to 32000 output tokens when streaming without an explicit `max_tokens` (8192 on third-party endpoints, unchanged for Claude 3 models), instead of 4096.
- Sub-tasks of an intent (`rnix apply`, `IntentExecute`) may run for 30 minutes, 90 steps and 1.5 million tokens each. A sub-task that reaches a limit or suspends itself fails at once instead of being started again from scratch; other failures are still retried. Set `timeout`, `max_steps`, `max_tokens` and `max_attempts` in the `intent` section of `config.yaml` to change this (0 steps: the agent's own limit; 0 tokens: no limit).
- The built-in agents `orchestrator`, `code-analyst` and `playwright-demo` no longer name DeepSeek models and use your default provider and model.
- `compose down` and `compose resume` only act on processes started from the given compose file. For processes of earlier versions, which did not record it, the project has to match.
- `compose resume` runs only the nodes that depend on the resumed one, and also continues suspended nodes.
- AgentShell: a failed `spawn` inside `for`, `while`, a function or a sourced file ends the script, as it already did elsewhere. A script in which a `parallel` task failed still runs to its end but exits with that task's code. Assigning the result to a variable or using `on-error` handles a failure as before.
- agtest rejects unknown fields and empty `assert` blocks, and a test that only has negative assertions (`not_contains`, `excludes`) fails when the agent exits with an error.
- Starting an agent with tool restrictions on a CLI provider logs a warning and emits `ToolRestrictionNotEnforced`: those restrictions apply to rnix's own tools, not to the CLI's.
- `rnix serve` requires an API key: clients send `Authorization: Bearer <key>` with the key printed at startup, or set `RNIX_SERVE_TOKEN` to choose it. Requests for other host names or from other web sites are refused.
- The `Read`, `Write`, `Edit` and `Grep` tools refuse credential locations (`~/.ssh`, `~/.aws`, `~/.netrc` and similar), rnix's own configuration except its skills and agents, and `/proc`. This does not restrict the shell tool.
- Agents started outside a project work in the directory of the command instead of the daemon's, and `Write` and `Edit` are confined to it.
- Sub-tasks of an intent and cron jobs inherit the tool restrictions of the process that created them. A sub-task whose agent cannot be loaded fails instead of running without one.
- `WebFetch` no longer passes page text to a CLI provider; without an API provider as default it returns the page itself.

### Security

- Builds use Go 1.26.12, and `google.golang.org/grpc` (1.86.0) and `golang.org/x/net` (0.65.0) are updated, which fixes known vulnerabilities in the standard library and in both modules.

### Fixed

- Dashboard: a multi-line intent or failure message no longer pushes the status bar and the kill prompt off the screen, and the Step Inspector shows its last lines, search box and key hints.
- Dashboard: the alert strip shows alerts of all processes, not only of the selected one.
- Dashboard: details of historical processes load, and results that arrive after switching to another process are dropped.
- Dashboard: automatic compactions appear in the timeline, and started and failed ones are no longer counted as completed.
- Dashboard: steps are fetched incrementally, idle panes are refreshed less often, and the Eval topology and synergy views keep refreshing.
- `rnix dashboard --load` can be quit with `q` or Ctrl+C.
- The default agent no longer adds most installed skills to its system prompt: common words are ignored, and at most 3 matching skills (40 KB) are loaded. Chinese intents can match skills described in Chinese.
- Memory extraction sends the end of the conversation, at most about 64 KB, instead of the complete step and event files, and uses `memory.writeback.model` as a model name.
- The `memory` section of `config.yaml` takes effect; `memory.writeback.enabled: false` turns extraction off.
- Whole numbers in the `gc`, `checkpoint`, `raw_capture` and `intent` sections of `config.yaml` were ignored.
- The immune system counts only calls made by the process itself, reports a repeated anomaly once until its count doubles, and leaves failed runs out of the baseline. False positives recorded by earlier versions are removed at startup.
- Stopping and immediately starting the daemon, or several commands starting it at once, no longer resumes a task twice or leaves two daemons running.
- The daemon reliably exits on SIGTERM; previously the signal was sometimes ignored.
- The daemon accepts requests only after all devices are registered, so tasks resumed at startup keep their full tool set.
- Ctrl-C in `rnix -i`, pipelines, `compose up`, `compose resume` and `apply` stops the running agents and does not start the next stage; a second Ctrl-C exits immediately.
- Losing the daemon in the middle of a run is reported as a failure by `rnix -i`, `compose`, `apply` and `agtest` instead of as success.
- Crashes of the daemon caused by concurrent access to intent trees and immune-system data, and by memory writeback during shutdown.
- Concurrent saves of process state no longer fail or overwrite each other's temporary files.
- Cron: runs are counted once, a job deleted while it runs is not rescheduled, and expired jobs are removed.
- `rnix trace`, `blame` and `replay` read the directory the daemon writes to, and handle very long lines.
- A daemon started from inside an agent session no longer treats itself as an orphan of that session.
- Several waiters on one process are all notified when it ends; previously only one was, and the others could hang.
- Processes that nobody waits for (resumed in place, started by a client that went away, resumed at startup) are released shortly after they end.
- A paused `rnix run` script can be continued with `rnix resume <uuid>`, which Ctrl-C now prints, and can still be killed after it was resumed. Scripts that were paused when the daemon stopped are shown as interrupted instead of remaining suspended forever.
- Killing a suspended process stops its MCP servers and closes its files.
- A process stopped at a breakpoint can be killed or paused.
- The immune system's enforce mode suspends the offending process instead of blocking it forever.
- `rnix wait` returns only after the final process record has been saved.
- OpenAI-compatible endpoints: tool calls without arguments and plans created with `EnterPlanMode` no longer produce requests that strict endpoints reject with HTTP 400.
- `TaskList` and `CronList` work when called without arguments.
- Errors sent inside a streaming response (rate limit, overload, exhausted quota) are recognised for OpenAI and Anthropic, so the process waits, retries or suspends as it does for HTTP errors.
- Anthropic tool calls cut off by the output limit are reported to the model instead of running with empty arguments.
- The context limit counts cached prompt tokens for Anthropic, and is no longer compared with the session-wide token total of CLI providers.
- Gemini: thought signatures of tool calls are kept across turns, results of parallel calls are sent together and matched to the right call, and server errors are retried.
- `Read` returns a file again when its content is no longer in the conversation or was changed by `Edit`, instead of claiming it is unchanged.
- `Read` accepts `offset` and `limit`, so all of a large file can be read, and says where to continue.
- `Write` rejects missing or non-text content instead of emptying the file, and `Edit` with an empty `old_string` no longer replaces an existing file.
- The check that a file was read before it is overwritten also holds for absolute and unusual spellings of its path.
- `Glob` and `Grep` support `{a,b}` and `**` anywhere in a pattern, and report malformed patterns.
- Commands with very large output no longer exhaust the daemon's memory; the start and end are shown and the output (up to 100 MiB) is saved to a file.
- MCP servers with `env` set keep the inherited environment (`PATH`, `HOME`), and a server that died is restarted on the next call.
- `WebFetch` falls back to HTTP for hosts without HTTPS.
- The LSP tools see files that were changed after the language server started.
- Codex: a session that recovers from a dropped connection is no longer reported as failed and run again; failure messages are kept.
- Claude and Codex subscription limits are recognised and suspend the process; for Claude it resumes when the limit resets.
- Claude CLI: installing or repairing the CLI takes effect without restarting the daemon, and a hanging capability check no longer blocks a start.
- A streamed answer cut off mid-way (timeout, dropped connection, CLI exiting without a result) is now reported as an error instead of being accepted as the complete answer, for all HTTP and CLI drivers.
- Compaction rejects a truncated, refused or empty summary and keeps the history, falling back to mechanical reclamation; it also asks for more output room so long summaries fit.
- Fetching a page that is not UTF-8 no longer crashes the daemon, and a panic inside one process now fails that process only.
- A slow or hanging MCP server no longer blocks listing, mounting or using other MCP servers.
- Sub-tasks started through `IntentExecute` run in the caller's project with its configuration.
- Built-in agents and skills edited by the user are no longer overwritten by a later daemon start.
- `rnix skill install --force` / `update` stage and validate the new version first: a failed upgrade leaves the installed skill untouched, and files you added to it are kept.
- `rnix skill` commands run from a project subdirectory now use the project's skills.
- Persistent memory: unknown targets are rejected, multi-line and hand-written entries survive rewrites, and files are replaced atomically.
- Resuming a process keeps its system prompt byte for byte (agent instructions, project rules and skills were lost or changed before), and the prompt is saved before the first step so it survives a crash.
- Resumed processes keep the limits they were started with: step timeout, token and cost budgets, fallback provider, loop-detection and compaction settings, planning.
- Suspending a process or stopping the daemon saves the exact conversation; a resume uses the newer of checkpoint and step history, and a damaged checkpoint no longer blocks it.
- A parent suspended while waiting for a child goes on waiting for that child after a resume or daemon restart instead of spawning it again; resuming the child with `rnix resume` no longer leaves the parent waiting forever.
- Steps that only spawn a sub-agent are recorded.
- A process whose context is full tries to compact before suspending, and compacts first when resumed from the Dashboard.
- Pausing a previously resumed process no longer makes it restart at an old step number.
- Dashboard: typing in the Timeline or Agent Tree search box no longer triggers global shortcuts, and the Timeline query is shown while typing.
- `compose`: agents receive the results of the agents they depend on. Previously the results were collected but never sent.
- `compose resume` recognises nodes that finished successfully; it used to report every resumed node as failed. A node whose other dependencies never succeeded is no longer run as if they had.
- `compose down` finds its processes by node instead of by intent text, and stops suspended ones too.
- `IntentExecute` reports failed sub-tasks instead of success, also when it is called again for a failed intent.
- AgentShell conditions compare against quoted strings and variables on the right-hand side.
- Skills load when `allowed-tools` is a list or separated by commas, when `metadata` has nested values, and when the file starts with a byte order mark.

## [0.15.0] - 2026-12-16

Theme: **Protocol Modernization for Anthropic, OpenAI & DeepSeek (Epic 79)** — the HTTP drivers were audited against the current official API documentation and brought up to date: reasoning effort now actually controls thinking on current Claude models, a new driver speaks the OpenAI Responses API with tools and reasoning carried across turns, Claude's thinking-block prefix binding is handled both proactively and on error, and stop reasons and reasoning token counts are recorded for every step. Anthropic and DeepSeek were verified end to end against the live APIs.

### Added

- **OpenAI Responses API driver** (`driver: openai-responses`): talks to `POST /responses` statelessly (`store: false`, full history every turn, so rnix's own compaction, resume and fallback stay authoritative). Supports tool calling and replays reasoning items — including encrypted reasoning — in their original order across turns; turns whose archive no longer matches (tool calls changed, different model, reasoning without encrypted content) are rebuilt from plain history instead. Errors reported inside a 200 stream are classified like HTTP errors, and a stream that ends without a terminal event is treated as incomplete rather than as a partial success. This is the driver to use for current OpenAI models that cannot combine tools with reasoning on Chat Completions.
- **Claude thinking-mode controls**: `thinking_mode` (passed through to the API; derived as `adaptive` when an effort is set) and `thinking_display` (defaults to `summarized`, so reasoning stays visible). When thinking is on and no `max_tokens` is configured, a larger default output budget is used so thinking no longer truncates answers.
- **Thinking-block prefix binding protection for Claude 5.x**: rnix detects when it rewrites the prompt prefix itself (compaction, context clearing, prompt changes, resume) and asks the API to drop the now-invalid thinking blocks, avoiding the `block is bound to a different conversation` error and silent reuse of stale reasoning. If the API still reports a mismatch, the process latches into a recovery mode (persisted across resume) and retries once. An optional strict mode (`thinking_binding: error`) turns silent staleness into an explicit error.
- **Stop reasons for HTTP drivers**: Anthropic, OpenAI and Gemini drivers now report the provider's stop reason (`max_tokens`, `length`, `refusal`, …) per step, and abnormal stops emit an event — truncation is no longer invisible.
- **Reasoning token counts**: the number of reasoning tokens reported by each provider is recorded per step and shown in the Dashboard inspector. Observation only — it is not added to token totals or cost.
- **`max_tokens_field`** for the `openai` driver: choose `max_completion_tokens` for OpenAI reasoning models while compatible endpoints such as DeepSeek keep `max_tokens`.

### Changed

- **SDK upgrades**: `anthropic-sdk-go` v1.84 and `openai-go/v3` v3.111. Rate-limit responses (429/503/529) now bypass the SDKs' own retries so rnix's rate-limit handling (waiting, quota suspension) takes over immediately; server errors and network failures keep the SDKs' backoff retries.
- **Error classification for OpenAI** now reads structured error fields and the response body (newer SDKs no longer include the body in the error text), and tolerates non-standard error payloads from proxies and compatible endpoints.
- **DeepSeek defaults**: the default model moves to `deepseek-flash` (the previous default was retired) and the base URL follows the official documentation; HTTP 402 (insufficient balance) is classified as quota exhaustion.
- **`rnix doctor`** now resolves environment variables from the project `.env` files exactly like a spawn does, instead of reporting keys that live only in `.env` as unset.

### Fixed

- **Anthropic tool use**: replayed tool calls were sent with their input encoded as a base64 string, so every second request of a tool-using conversation failed with HTTP 400. Found during live API verification.
- **Duplicated reasoning on DeepSeek**: in thinking mode, tool-call turns had their reasoning copied into the visible message content, so the same reasoning was sent back three times per turn. Only reasoning-only final answers are backfilled now.
- **Claude Code ≥2.1 compatibility**: the `claude-cli` driver's non-streaming path handles the event-array JSON output of newer Claude Code versions.

## [0.14.0] - 2026-08-09

Theme: **Rate-Limit Resilience, Token Cost Accounting & Unified OpenAI Driver (Epics 73–76)** — processes now survive provider rate limits: they suspend instead of dying on exhausted quota windows and resume automatically when the window resets, and per-provider concurrency caps stop retries from amplifying into thundering herds. Token spend is tracked per request and across each process's lifetime, and all OpenAI-compatible endpoints are served by a single unified driver.

### Added

- **Quota-window suspension & auto-resume**: when a provider reports a terminal quota window — or any rate limit whose required wait exceeds the in-process retry budget — the process is suspended with its state preserved instead of being killed. It resumes automatically when the server-declared window resets, and supervised children suspended by a quota are left alone: their supervisor waits for the window instead of restarting them into an immediate re-suspension loop.
- **Server-declared wait honoring**: rate-limit responses that state when a retry is allowed are honored literally — the process backs off for the server-required duration instead of firing retries that are all guaranteed to land inside the same window.
- **Per-provider concurrency gate**: concurrent LLM requests are capped per provider (configurable in provider settings, default 4), so when several agents hit a rate limit at once, their retries no longer pile up into 3N meaningless requests.
- **Process-level token spend tracking**: each process now records its cumulative input, cached, cache-creation and output tokens across its whole lifetime — persisted, restored on resume, and visible in process listings and the Dashboard's process detail view. Cache-write volume is also reported per request in the inspector, so cache cost is visible at both granularities.
- **Reasoning round-trip for the `openai` driver**: non-streaming, streaming and echoed model reasoning are now supported by the unified `openai` driver, matching the previously separate compatible driver.

### Changed

- **Unified OpenAI driver**: all OpenAI-compatible endpoints — DeepSeek, Ollama, Groq, OpenRouter, GLM — are now served by the single SDK-based `openai` driver; the legacy `openai-compat` driver has been removed. The default configuration now targets the unified driver, and compatibility was verified against all four endpoint families, including endpoints that omit usage data and endpoints that use different reasoning field spellings.
- **Rate-limit visibility**: rate-limit failures are now clearly distinguishable from other driver failures in exit reasons and process listings, and retryable throttles are separated from terminal quota exhaustion so each is handled with the right strategy.
- **WebFetch error semantics**: WebFetch now classifies upstream HTTP failures semantically (e.g. 404 as not-found, 401/403 as permission denied), and the circuit breaker no longer counts these informational errors against a process — an agent legitimately handling a 404 by trying another URL is no longer cascaded into failure.

### Fixed

- **Circuit breaker fairness**: provider timeouts are no longer counted as tool misuse by the circuit breaker.
- **Dashboard accounting accuracy**: context usage and budget percentages are now computed from current occupancy rather than cumulative token spend, and the detail card label was corrected to match.
- **Rate-limit error handling**: nil responses and truncated streams are now classified and surfaced more reliably instead of surfacing as ambiguous failures.

### Removed

- **`openai-compat` driver**: merged into the unified `openai` driver (see Changed); configurations using `driver: openai-compat` should switch to `driver: openai`.

## [0.13.0] - 2026-08-03

Theme: **Context Management Redesign & Long-Run Stability** — context pressure and compaction now operate on real token volume instead of message counts, compaction lands far enough below its trigger to stay there, loop protection no longer interrupts agents that are making steady progress, and the Dashboard stays responsive for processes with very long histories.

### Added

- **Configurable loop-protection thresholds**: loop detection thresholds can now be set per agent in the agent manifest, with defaults raised to suit long-running orchestrations. Setting a negative value disables the corresponding detection track entirely.
- **Configurable compaction timeout**: agent manifests accept a compaction timeout override. When unset, the timeout is derived from the provider's request timeout — with a safety floor — so context compaction is never cut off sooner than a normal LLM call.
- **`rnix immune forget`**: learned anomaly signatures can now be removed per agent template (or all at once), giving operators a corrective handle on the adaptive immune system.
- **Calmer "thinking" indicator**: while a model is thinking, the CLI now shows a single in-place animated line instead of scrolling out repeated status lines; plain terminals fall back to a sparse heartbeat.

### Changed

- **Context management on a token basis**: context pressure, usage display, and compaction triggers now all operate on estimated token usage — which now also counts tool-call arguments and reasoning output — rather than on message counts. The default message-count ceiling has been removed, so long-running sessions are no longer cut off by count while token headroom remains; explicit limits stay available for operational control.
- **Compaction that stays below the threshold**: compaction now targets a level well below its trigger threshold, and each run frees a meaningful minimum amount — or does nothing at all if it cannot — so it no longer re-triggers immediately after completing. Compaction requests also trim bulky tool outputs, and a pre-check skips compaction entirely when there is little to gain.
- **Bounded compaction failure handling**: repeated compaction failures no longer retry silently forever — automatic compaction pauses after a failure, with the state visible in process listings, and a successful manual compaction re-enables it.
- **Result-based loop protection**: loop detection now requires repeated identical results, not merely repeated use of the same tool — long-running agents making steady progress with general-purpose tools are no longer suspended mid-task. Loop warnings are also no longer injected into the conversation context, keeping prompts clean and stable.
- **Prompt-cache-friendly pressure hints**: context pressure hints no longer alter the cached prompt prefix, keeping provider prompt-cache hit rates high across long sessions — a significant latency improvement for long-running processes.
- **Context-window settings honored**: per-model context-window settings are now picked up from both global and project-level provider configuration, and consistently drive usage display, pressure warnings, and compaction.
- **Dashboard scales to large histories**: process steps and events are now read page by page through an index, keeping the Dashboard responsive for very long-running processes. Daemon startup is also faster, as the memory-recall index is persisted and reused instead of being rebuilt from scratch.

### Fixed

- **Very large tool outputs**: oversized step records no longer hide steps in the Dashboard, block resume, or break memory indexing.
- **Resume from a full context**: processes resumed after a context-full suspension now free up space before continuing instead of immediately running full again.
- **OpenAI-compatible streaming**: streamed responses now report token usage reliably, including streams that end without an explicit terminator.
- **Immune false positives**: anomaly detection no longer alerts on rare but normal behavior, and stale signatures are cleaned up automatically.

## [0.12.0] - 2026-07-12

Theme: **Process Lifecycle Accuracy & Agent-Behavior Testing (Epics 64–68)** — the Dashboard now reports process state truthfully across daemon restarts and interruptions, terminated processes carry a clear reason for why they ended, and a new `rnix agtest` framework makes agent behavior regression-testable with scripted LLM responses.

### Added

- **`rnix agtest` — agent-behavior regression testing (Epic 68)**: run declarative agent-behavior test cases (`rnix agtest [file-or-dir]`) against a replay LLM driver that serves scripted responses, so agent loops can be validated deterministically without a live provider. A Tier1 suite runs against an isolated daemon as a PR gate (`make agtest`), and a Tier2 advisory suite runs against a real provider (`make agtest-live`).
- **`rnix agtest import <uuid>`**: convert a previously recorded process session into a replayable test case, turning real-world runs into regression fixtures.
- **Resume with new input**: `rnix resume --new-input` carries a fresh user message into the resumed conversation, enabling continue-with-follow-up workflows instead of resuming verbatim.
- **Process exit reasons & termination attribution (Epic 66)**: terminated processes now record why they ended — including who or what killed them — and surface it in process listings and the Dashboard.
- **Fallback provider on spawn failure**: when the primary LLM provider fails at spawn, the process can fall back to a configured alternate provider, with a visible warning instead of a silent failure.
- **Interrupted process state**: processes cut off mid-stream (e.g. daemon shutdown or a dropped LLM connection) are now distinguished from cleanly failed ones, in both process history and Dashboard statistics.
- **Memory recall for newly committed memories**: memories written during a session are now immediately recallable by other processes, closing the write-to-read loop without a daemon restart.

### Changed

- **Dashboard state accuracy (Epic 64)**: dead processes no longer linger as Running after a daemon restart, running counts no longer include zombies, and duplicate history entries are reconciled — the Dashboard now reflects true process state.
- **Streaming tool-call traces (Epic 65)**: incremental tool-call input fragments from streaming drivers are aggregated into single readable trace entries instead of appearing as fragment noise, with cleaner previews in the Dashboard.
- **Interrupted-stream error handling**: an LLM stream that dies mid-response now produces an explicit, attributable error instead of an ambiguous failure.

### Fixed

- **Dashboard sub-agent display**: reconstructed sub-agent nodes no longer show a false failure badge, and their step details open correctly.
- **Resume output restoration**: resuming from a checkpoint now also restores the final assistant output of the prior run.
- **Orphaned OS process cleanup**: child OS processes are reconciled by process group, so nothing is left behind when an agent process ends.

### Removed

- **Legacy budget/SLA subsystem**: an unused internal budget and SLA tracking mechanism and its IPC methods were removed; unknown methods degrade gracefully.

## [0.11.0] - 2026-07-06

Theme: **CLI Driver Reliability & Shell-Channel Orchestration (Epics 61–63)** — orchestration exit codes now reflect real failures instead of incidental tool errors, the Codex driver's sandbox can be configured explicitly, and processes spawned from outside the daemon can attach correctly to the process tree and be waited on synchronously.

### Added

- **`rnix wait <pid>`**: blocks until a process reaches a terminal state and propagates its exit code, with a `--timeout` flag (exits with code 124 on timeout) and `--json` output. Already-finished processes return immediately from history.
- **`--parent <pid>` spawn option** (also settable via `RNIX_PARENT_PID`): lets a process spawned from outside a running Rnix process attach to the correct place in the process tree, so the Dashboard shows accurate parent/child relationships and spawn-depth limits still apply.
- **Codex driver `sandbox_mode` setting**: provider configuration now accepts an explicit `read-only` / `workspace-write` / `danger-full-access` sandbox mode for the Codex CLI driver, replacing a previously hardcoded mode that could fail closed in some workspace layouts.
- **Feature-profile mismatch warning**: the CLI now warns when `RNIX_FEATURE_PROFILE` is set in the environment but ignored by an already-running daemon, making a common misconfiguration visible instead of silent.

### Changed

- **Dashboard identity display**: UUIDs are now shown by their distinguishing trailing characters instead of a shared leading prefix; timestamps show time-only for today and a date prefix for older entries.
- **Agent Tree ordering**: row order is now fully deterministic, so entries no longer reshuffle between refreshes.

### Fixed

- **Orchestration exit codes**: a process that completes successfully no longer reports a failed exit code merely because of a handled, non-fatal tool error; failure is now driven by genuine child-task failures or repeated tool errors.
- **Codex stream reliability**: an idle or truncated Codex response stream no longer reports a false success with no output.
- **Transport timeout retries**: connection and handshake timeouts against LLM endpoints are now retried instead of immediately failing the process.
- **Dashboard Timeline navigation**: keyboard navigation and expand/collapse no longer freeze or jump unpredictably for long-running processes once step aggregation kicks in.

## [0.10.1] - 2026-06-25

Theme: **Dashboard Monitoring at Scale** — the Dashboard handles large process histories smoothly and reports process health more accurately, building on the observability work in 0.10.0.

### Added

- **Process-list pagination**: the Dashboard now loads processes page by page in most-recent-first order, so sessions with large process histories stay responsive instead of fetching everything at once. Historical processes are preserved as new pages load, keeping the process tree intact.

### Fixed

- **More accurate real-time health counts**: realtime monitoring now distinguishes the active process set from historical entries and folds in recently failed processes, so fast Running→Dead transitions are no longer missed or misreported.
- **Tree pane scrolling**: the process tree now scrolls correctly when the title bar grows taller, so the last row is always reachable instead of being clipped.

## [0.10.0] - 2026-06-20

Theme: **Deep Observability & Reasoning Control (Epics 55, 56)** — every LLM call can now be captured and inspected after the fact, model reasoning becomes visible in the UI, sub-agents spawned inside CLI drivers are reconstructed into the process tree, MCP gains an HTTP transport, and reasoning effort can be controlled end to end.

### Added

- **Raw LLM request/response inspection (Epic 56)**: each LLM call can be recorded and inspected after the fact — the request and response for API-based providers, and the full command invocation plus output for CLI-based providers. This makes it possible to verify exactly what was sent to a model (prompts, parameters, reasoning effort) when debugging behavior. Credentials (authorization headers, API keys, and similar secrets) are automatically redacted before anything is written. Captures are queryable three ways: `rnix strace <pid> --raw`, a new **Raw I/O** view in the Dashboard inspector, and over IPC. Enabled by default, with size limits and a retention policy.
- **LLM reasoning visualization**: a model's thinking/reasoning output is now aggregated into events and rendered in the Dashboard and Timeline, making the reasoning process visible alongside tool calls and results.
- **CLI sub-agent process tree reconstruction (Epic 56)**: when the Claude CLI driver runs an agentic loop containing sub-agents (e.g. Task/Agent) inside a single process, those sub-agents — and their internal steps — are now reconstructed as nodes in the process tree and shown in the Dashboard. Reconstructed nodes are marked as synthetic and are excluded from resume.
- **MCP Streamable HTTP transport**: MCP devices can now connect over a Streamable HTTP transport in addition to stdio, with HTTP protocol-version negotiation and hot-reload of `mcp.yaml`.
- **`reasoning_effort` across all LLM drivers (Epic 55)**: providers gain a `reasoning_effort` setting, passed through verbatim to each driver's native surface (OpenAI, openai-compat, Anthropic, Gemini, claude-cli, codex-cli). cursor-cli and qwen-cli have no effort parameter and intentionally no-op with a warning. See [docs/reasoning-effort.md](docs/reasoning-effort.md).
- **Per-request `reasoning_effort` entry points (Epic 55)**: effort can now be set per spawn — a CLI `--reasoning-effort` flag, a `reasoning_effort` field in compose YAML, an AgentShell `spawn --effort` option, and a `models.reasoning_effort` default in agent manifests. Resolution follows a four-tier fallback: per-spawn → agent → provider → native default.
- **Project-root `AGENTS.md` injection (Story 35.7)**: at spawn time, a project-root `AGENTS.md` is read and injected into the system prompt as a cached section, aligning with the AGENTS.md industry standard (same mechanism as CLAUDE.md injection). Uses nearest-wins lookup and can be disabled per agent via `project_doc: false`. See [docs/agents-md-injection.md](docs/agents-md-injection.md).
- **AgentShell per-spawn provider overrides**: `spawn` now accepts `--provider`, `--fallback-provider`, and `--fallback-model`, so the provider and fallback chain can be chosen per spawn.
- **Configurable shell command timeout**: shell command execution now supports a configurable timeout, with more robust timeout and cancellation handling.

### Changed

- **Anthropic / Gemini `thinking_budget` → effort migration (Epic 55)**: where `reasoning_effort` is set, it now takes priority over the legacy `thinking_budget`. The budget path is retained as a fallback for providers that still require it. Note: Gemini effort levels are uppercase (`HIGH`) while OpenAI/Anthropic are lowercase (`high`); the value is passed through without case normalization.

### Fixed

- **CLI tool-input display (Story 40.4)**: tool-call inputs that previously showed up empty or truncated in the Dashboard Timeline (for some CLI driver streaming sequences) are now captured and displayed correctly.
- **Cross-project resume**: resume now resolves configuration from the resumed process's own project directory, so processes can be resumed correctly across different projects.
- **Spawn cleanup & early event capture**: observation data is now attached earlier in the spawn path so early events are no longer lost, and failed spawns clean up their partial data more reliably.
- **Dashboard failed-process display**: a failed process's exit reason is now folded into its card's first line for at-a-glance visibility.

## [0.9.4] - 2026-06-14

Theme: **Feature Profiles, Tool Naming Standardization & Device-Path Internalization (Epics 52, 53, 54)** — feature flags become a first-class runtime profile surfaced through a new `rnix config` command; tool names converge on a uniform PascalCase convention aligned with the broader agent ecosystem; and device paths (`/dev/*`) become a pure internal routing concern, no longer leaking into prompts, agent instructions, or skill manifests.

### Added

- **Feature flags & profiles (Epic 52)**: a `FeatureFlags` / `FeatureProfile` model now controls which emergent subsystems are active at runtime. Named profiles (`baseline`, `core`, `adaptive`, `full`, `custom`) map to flag sets, and `custom` applies only the flags explicitly listed (the rest default to enabled). Conditional injection wires these flags into process management and tool definitions at the kernel layer, so a disabled subsystem adds no prompt or tool-definition overhead.
- **`rnix config` command**: `rnix config show` displays the active feature profile and individual flags, reading live state from the running daemon and falling back to the global config file when the daemon is down. Daemon status responses now include the feature profile.
- **`rnix daemon start` command**: explicit foreground start command complements the existing auto-start-from-CLI path, with a deterministic shutdown sequence and timeout.
- **Tool-level enforcement (Epic 54)**: process permission is now evaluated at the **tool granularity** rather than the device granularity. Declaring `allowed-tools: Read` on a skill grants `Read` but not `Write`, even though both belong to the same underlying device. MCP tools continue to use additive-permit semantics so dynamic tool surfaces from MCP servers are unaffected.
- **`using-rnix` capability skill (Epic 53)**: a new built-in skill (`lib/skills/using-rnix/`) gives external agents a portable capability map and verified CLI usage for driving Rnix from the outside — spawning agents, orchestrating workflows, decomposing intents, inspecting and resuming processes — without having to read Rnix source.
- **`.agents/skills/` scope at spawn time**: spawn now loads skills from both project (`<projectDir>/.agents/skills/`) and user (`~/.agents/skills/`) scopes, completing the runtime loop for the agentskills-style cross-tool skill convention.
- **`Glob` for directory listing**: directory enumeration is now expressed as a glob pattern via `Glob` rather than a separate `list_dir` tool; this is one tool fewer, with strictly more expressive matching.
- **Smart sync of embedded agents and skills**: on daemon startup, embedded agents and skills are synced into the workspace with content-aware diffing — local edits are preserved while upstream additions and updates land automatically.
- **`rnix apply` auto-resume**: orchestrator-driven apply runs reconnect to the daemon and auto-resume in-flight processes after transient disconnects, with clearer error messaging when orchestrator startup fails.
- **`make test-cover`**: a Makefile target mirroring CI's coverage path (`go test -race -coverprofile -covermode=atomic ./...`), so failures that only surface under coverage instrumentation can be reproduced locally before pushing.

### Changed

- **Tool naming convention — PascalCase across the board (Epic 53/54, ADR 44/45)**: every public tool name (driver registrations, ToolDef metadata, skill `allowed-tools`, agent instructions, system-prompt templates) now uses PascalCase semantic names — `Read`, `Write`, `Edit`, `Glob`, `Grep`, `Bash`, `WebFetch`, `WebSearch`, `MemoryCommit`, `MemoryRecall`, `IntentDecompose`, `IntentConfirm`, `IntentExecute`, `IntentStatus`, etc. The naming convention is now codified as an ADR.
- **Device paths are pure internal routing keys**: `/dev/*` paths no longer appear in user-facing or LLM-facing surfaces. System-prompt templates, `ToolDef.Description` text, runtime tool result/error messages, agent instructions for `orchestrator` and `playwright-demo`, and built-in skill `allowed-tools` frontmatter all reference semantic tool names instead. Device paths remain in place internally for routing and as an additive-permit channel for MCP mounts.
- **Spawn device-inheritance unified (Epic 37)**: child processes spawned via `ActionSpawn` now derive their device set the same way `IntentDecompose` children do — orchestration-only devices are stripped, leaving only executable devices, with recursive-orchestration prevented through a denylist. This eliminates a class of spawn-storm dead-locks where pure-orchestrator parents would propagate non-executable device sets to children.
- **Per-project memory isolation**: project-scope memory now resolves consistently from the project's data directory regardless of daemon working directory, preventing cross-project bleed.
- **Cumulative tool-error breaker decays on success**: instead of resetting to zero on the first successful tool call, the breaker decays gradually, preserving signal across mixed success/failure streams.

### Fixed

- **Intent provider inheritance**: intent decomposition now correctly inherits the calling process's LLM provider, supports project-level provider configuration, and propagates project context to reconciler-spawned children.
- **Intent recursive escape blocked**: intent-spawned processes can no longer re-enter `IntentDecompose` or shell out to `rnix apply` to escape the orchestration sandbox.
- **Intent `auto_start` daemon-restart guard**: declarative intents that would self-trigger a daemon restart are now detected and refused with a clear error instead of silently looping.
- **Resume preserves `DeniedDevices`**: the device denylist is now persisted alongside the allowlist so recursive-orchestration guards survive checkpoint/reap/resume cycles.
- **`rnix ps` records observation data without project config**: step and event data are now persisted for every process, even those running outside an initialized project — Dashboard inspection works uniformly.
- **`rnix apply` recursive-escape blocked**: shell processes can no longer recursively invoke `rnix apply` to bypass spawn-recursion limits.
- **Dashboard agent tree by UUID**: the agent tree now keys on UUID rather than PID, eliminating cross-merge artifacts when PIDs are reused after daemon restart.
- **Dashboard model display robustness**: long model identifiers no longer overflow the inspector pane; truncation appends an ellipsis to make the truncation visible rather than silently dropping characters.
- **Shell `spawn --agent`/`--model` strict variable expansion**: agent/model arguments to `spawn` now follow the same strict-expansion rules as the rest of AgentShell, surfacing missing variables instead of substituting empty strings.
- **Shell stage counting**: nested function calls are now recursively expanded when counting pipeline stages, so progress reporting falls back to an unbounded indicator only when the total is genuinely unknowable.
- **Inspector content wrapping**: inspector content now wraps to viewport width across all panes.
- **diffmemory**: `Lookup` validates the available-skill count before use, and recording/lookup now track that count accurately.
- **llm**: skip binary resolution when a custom command builder is supplied, avoiding spurious PATH lookups for embedded / test drivers.
- **Test isolation from host env / coverage mode**: the `claude-cli` fallback binary-resolution tests now use an injectable extended-search-dir seam (new `WithExtendedBinDirs` option) instead of the host's real `$HOME`/`$NVM_DIR`, so a real `~/.local/bin/claude` no longer shadows the sandboxed candidates; and the `drivers/shell` helper-process test injects a throwaway `GOCOVERDIR` so the re-exec'd child's exit-time coverage warning no longer pollutes the merged output under `go test -cover`. Both are test-only fixes; runtime behavior is unchanged.

### Removed

- **`list_dir` tool**: directory listing is now expressed via `Glob`. Skills and agents that previously declared `list_dir` should declare `Glob` instead.

### Breaking Changes

> Upgrade note: the following changes affect skill manifests, agent instructions, and any external automation that hard-codes tool names or device paths

- **Tool names converged on PascalCase**: skills, agent `instructions.md`, and any external scripts that reference tool names by string need to use the new PascalCase forms (e.g. `read_file` → `Read`, `shell` → `Bash`, `list_dir` → `Glob`, `memory_commit` → `MemoryCommit`). Built-in skills and agents have already been migrated.
- **`list_dir` removed**: replace with `Glob` plus a pattern such as `*` or `**/*`.
- **`allowed-tools` semantics tightened**: declaring a tool name no longer transitively grants every tool on the same device. If a skill needs both `Read` and `Write`, both must be declared explicitly. Existing manifests that use device paths (e.g. `allowed-tools: /dev/fs`) continue to work via a backward-compatibility expansion but should be migrated to semantic tool names.
- **Device paths removed from user-facing text**: prompts, error messages, and built-in skill/agent text no longer reference `/dev/*` paths. Custom tooling that pattern-matches on device-path strings in LLM output should switch to matching on the semantic tool name.

## [0.9.3] - 2026-06-02

Theme: **Claude CLI Compatibility & Adaptive Intelligence (Epics 40, 50, 51)** — Claude CLI driver gains version-adaptive capability probing and fallback binaries; adaptive immune system ships enabled by default; stem agents accumulate differentiation memory across restarts and use reputation-driven skill ranking.

### Added

- **Claude CLI driver capability probing (Epic 40)**: the driver now probes the installed CLI at spawn time to detect supported features (`--include-partial-messages`, `--add-dir`, `--permission-mode`) and adapts its behavior accordingly; incompatible flags are silently omitted instead of causing errors
- **Fallback binary resolution**: when `claude` is not found on PATH, the driver automatically searches for alternative binaries (e.g. `openclaude`) across common install locations (`~/.local/bin`, nvm, bun); the resolved binary path is visible in Dashboard and strace
- **Prompt context injection**: Claude CLI processes receive project working directory, skill paths, and user attachments in the initial prompt, reducing unnecessary tool calls during startup
- **Driver metadata in Dashboard**: process detail view now displays the resolved binary path, active permission mode, and detected CLI capabilities for Claude CLI processes
- **Differentiation memory persistence**: stem agent differentiation paths (intent-to-skill mappings learned at runtime) are now persisted to disk and restored on daemon restart, so agents retain accumulated specialization across sessions
- **Reputation-driven skill reranking**: stem agents now factor in historical reputation scores and synergy data when selecting skills at spawn time, with configurable exploration probability to prevent lock-in
- **Capability-based task migration**: when a process exhausts its retry budget, the kernel can migrate the task to a similar agent based on a capability similarity matrix, improving fault tolerance
- **Immune system enabled by default**: the adaptive immune system now ships enabled in warn-only mode — it observes and logs anomalies without suspending processes, graduating to enforcement when the operator sets `warn_only: false`
- **Spawn recursion guard**: a configurable depth limit prevents runaway recursive spawning; processes that exceed the limit are rejected with a clear error
- **Global data directory management**: centralized data directory resolution with project registry support
- **Unified context budget**: `context_budget` is now enforced as a per-step context window guard, providing consistent resource control across all process types
- **`rnix ps --all`**: new `-a`/`--all` flag shows both active and historical processes in a single listing

### Changed

- **Immune system mode**: anomaly detection defaults to warn-only — stall and deviation events are recorded for observability but do not trigger process suspension unless explicitly configured

### Fixed

- Spawn no longer inherits parent's full device permissions, preventing unintended privilege escalation in child processes
- Improved error messages when orchestrator agent startup fails

## [0.9.2] - 2026-05-29

Theme: **MCP Subsystem Production Hardening (Epic 48)** — MCP server tools surface as first-class agent capabilities, survive process resume, shut down cleanly, and gain operational tooling for inspection, health checks, and per-server tuning.

### Added

- **MCP tools as native agent capabilities**: tools exposed by mounted MCP servers are now presented to agents like any built-in capability, so an agent can call them directly without special handling
- **`rnix mcp list` / `rnix mcp test`**: inspect configured MCP servers and verify connectivity from the command line
- **`rnix mcp logs`**: capture and review an MCP server's diagnostic output for troubleshooting
- **`rnix check mcp`**: subsystem diagnostics command that reports MCP configuration and runtime health at a glance
- **`rnix init --with-mcp-examples`**: bootstrap a project with ready-to-use MCP example configuration and an example agent
- **MCP health checks and liveness probes**: mounted servers are monitored for availability, with automatic reconnection on transient failures
- **Per-server configuration**: each MCP server can set its own mount timeout, request timeout, and output size limit
- **MCP mount restoration on resume**: resumed processes automatically re-establish their MCP server mounts, so resumed agents retain full tool access

### Changed

- **Concurrent MCP mounting**: multiple MCP servers now mount in parallel rather than sequentially, substantially reducing startup time when several servers (including slow-starting ones) are configured
- **Graceful MCP shutdown**: MCP server processes are now torn down cleanly with proper process-group isolation, preventing orphaned child processes
- **Default compose file path**: the default multi-agent workflow file now resolves to `.rnix/compose.yaml`

### Fixed

- **MCP server tool availability**: agents that declare MCP servers now reliably receive those tools; a missing MCP configuration surfaces a clear error instead of silently dropping the servers
- **MCP permissions no longer override base devices**: mounting an MCP server adds to an agent's capabilities rather than restricting it to only those servers
- **Output truncation and validation**: improved handling of large MCP tool outputs and stricter configuration validation

## [0.9.1] - 2026-05-28

Theme: **Skill Trust & Installer Hardening** — project trust checks, single-scope installer refactor, and comprehensive test coverage for the skill management subsystem.

### Added

- **Project trust checks in skill operations**: skill installation and update now verify project-level trust before modifying `.rnix/` directories; enhanced diagnostics surface trust status clearly
- **Comprehensive skill management documentation**: `docs/skill-loading.md` covering skill lifecycle, scope resolution, and trust mechanics
- **Test coverage expansion**: tests for multi-scope installer, skill list filtering/diagnostics, `SkillScope`/`SkillNamespace` string representations, `resolveSkillScopes`, and project trust checks for project scope handling (5 test files, ~6200 lines)

### Changed

- **Installer single-scope migration**: installer refactored from multi-scope to single-scope approach, replacing `MultiScopeInstaller` with simplified `Installer` and streamlined loading diagnostics
- **`resolveWriteScope` signature simplified**: unused parameter removed

### Fixed

- **Shadow warning emission**: `ListAll` now only emits shadow warnings when a skill is genuinely shadowed, eliminating false positives

## [0.9.0] - 2026-05-27

Theme: **Process lifecycle reshape** — resume from history, unified subtree pause/resume, and heartbeat subsystem redirected from "active supervision" to "passive observation".

### Added

- **Process Session Resumption from History (Epic 42)**:
  - `rnix resume <uuid>` now works on any Dead / Zombie / context_full / circuit-broken process — no longer requires Suspended as a precondition (Story 42-1)
  - `rnix resume --fork <uuid>` forks a new UUID process while the original UUID remains independently resumable; `proc-info.json` records the `origin_uuid` lineage field
  - Periodic best-effort checkpoints: long-running processes refresh recoverable snapshots under `.rnix/data/steps/<uuid>/` (Story 42-2)
  - Daemon startup scans Suspended processes from disk and loads them into procTable (`LoadSuspendedFromDisk`); manual resume continues to work across restarts (Story 42-2)
  - `--from-step` step-level fork + Dashboard Lineage view (Story 42-3)
  - Disk GC governance: `gc.retention_days` + `gc.max_entries` dual safeguards; Running / Suspended processes are permanently exempt (Story 42-5)
  - Design doc: `docs/process-resumption.md`

- **Unified Subtree Pause/Resume Semantics (Epic 44)**:
  - New `SubtreeManager`: all pause/resume entry points (dashboard `p` / CLI `rnix kill -SIGPAUSE` / Ctrl+C) converge on the Suspended state machine (Story 44-1)
  - Pausing PID=X recursively suspends **X and all descendants**; parents and siblings are untouched. Resume symmetrically restores every Suspended node in X's subtree (Story 44-1)
  - Script-runners are now suspendable: Ctrl+C is equivalent to "press `p` on the root script-runner" — daemon does not cancel ctx; awaits manual resume (Story 44-2)
  - Suspended processes persist across daemon restarts: new paused fields in `proc-info.json`; after restart, `reasonStep` does not auto-start — it waits for `rnix resume` (Story 44-3)
  - In-flight LLM call suspension protocol: pending LLM calls are cancelled on suspend; replayed from historical context on resume (Story 44-5)

- **Heartbeat Subsystem Reform (Epic 45)**:
  - Cross-repo version observability: three-source version fallback — ldflags injection → BuildInfo VCS → `(devel)` fallback; `rnix --version` / `rnix daemon status` / startup banner uniformly show commit + dirty flag (Story 45-1)
  - HeartbeatMonitor switched to **warn-only**: emits `HEARTBEAT_STALL` events for observability only; no more `cancel_step`, no more auto-suspend (Story 45-2)
  - **Dashboard Stall Intensity Heatmap**: detail pane renders stall intensity so heartbeat anomalies surface as signals to the user rather than daemon-decided actions (Story 45-5)

- **Script-Runner Observability (Epic 43)**:
  - ScriptExecutor now writes to `events.jsonl`: while-iter, spawn-return, variable assignment, and condition eval become first-class observable events (Story 43-2)
  - Dashboard Timeline gains formatters for 5 Script* syscalls + a ScriptAggGroup fold (Story 43-3)
  - HB-1 heartbeat lifecycle is hoisted to `handleExecScript` so coverage extends across statement gaps, paused children, and user operations (Story 43-1) — retained as a warn-only signal under the Epic 45 P4 philosophy

- **Shell Process Group Isolation (Unix)**:
  - Shell driver launches subprocesses in their own process group by default; Ctrl+C no longer kills the wrong group. Background process behavior is also enhanced

### Changed

- **HeartbeatMonitor passive mode** — daemon stops guessing whether a business process has died. The HB-1 lifecycle ticker and the supervisor auto-recovery path are removed (Story 45-3). Slow LLM inference, retries, and long-running calls are normal business — hard failures are handled by the driver / `reasonStep` error-propagation chain
- **Tool names standardized to PascalCase**: unified naming style across drivers; docs updated in lock-step (commit `6dea40a`)
- **Dashboard ExitCode source change** — Timeline EXIT severity now uses the authoritative process `ExitCode` field instead of inferring from the result message (commit `6f6bc61`)
- **`IsFailedResult` → `IsProcessFailed`** — Dashboard failure judgement now uses process state rather than result text (commit `8e39604`)

### Fixed

- **PID reuse bug**: after daemon restart, the PID counter is seeded from disk to avoid colliding with persisted historical-process UUIDs (commit `fccd5ea`)
- **Lost project context for Suspended processes**: rehydrate correctly restores project context and placeholder runtime state (commits `7e033bf`, `3b901e7`)
- **`WaitChildInReason` guard**: race during the mid-state Suspend → Done transition (commit `cb6fbf9`)
- **Preserve relative paths when FS workDir is unset**: avoids being mistakenly resolved against CWD (commit `e333bc2`)
- **Dashboard rendering**: UUID truncation removed for clarity; DEBUG header deduplicated between titleBar and Timeline pane; detail-pane state-flicker regression test (commits `14311b8`, `4fd56d0`, `996fdaf`)
- **`TestATDD_42_2_INT_003_E2E_CrashRecovery` flakiness**: mock-LLM handshake gate eliminates the timing race between reap and `ListResumable` (commits `b6f056c`, `4cbd755`)

### Removed

- **HB-1 lifecycle ticker** — the 10s self-heartbeat ticker inside `ipc/handleExecScript` is gone (Story 45-3)
- **Supervisor auto-recovery path** — no more automatic restart or resume of children based on stall signals (Story 45-3)
- **Legacy version variables** — `version` / `gitCommit` / `buildDate` in package `main` are removed; resolution is unified through `buildVersionInfo()` (Story 45-1)
- **`reactivateCliDisconnectedAncestors`** — the Epic 43 ancestor-wakeup chain is deleted; resume is now strictly manual with no automatic ancestor cascade (Epic 44 background)

### Breaking Changes

> Upgrade note: the following behavioral changes may be observable from external scripts / automation

- **Daemon no longer auto-suspends or cancels processes**: scripts relying on `HeartbeatMonitor`-driven suspends will find the daemon no longer "intervenes" — only the `HEARTBEAT_STALL` warn event remains. LLM error recovery falls back to the driver / `reasonStep` error-propagation chain
- **Pause/resume semantics unified on the Suspended state machine**: the old SoftPause (process State stays Running on the signal path) is gone; all of `p` / `r` / Ctrl+C / `rnix kill -SIGPAUSE` now trigger state transitions. Clients that read `process_state` directly should expect Suspended to appear more often
- **Ctrl+C no longer terminates script-runners**: it is equivalent to "subtree SIGPAUSE"; the CLI exits to the shell but the daemon keeps the process Suspended — call `rnix resume <uuid>` to continue. Any assumption that "Ctrl+C kills the daemon-side task" is invalid
- **Tool names changed to PascalCase**: driver-layer tool registration names changed case; skill manifests / test fixtures with hard-coded old names need to be updated

## [0.8.0] - 2026-05-14

### Added

- **Agent Memory System (Epic 35)**:
  - MemoryStore with dual-scope providers (global + project) and security scanning
  - `/dev/memory/commit`: persistent memory management VFS device
  - `/dev/memory/recall`: cross-process knowledge search VFS device
  - `/dev/memory/profile`: user profile management VFS device
  - Writeback: async knowledge extraction from conversation context
  - Dynamic skill management: runtime skill add/remove/list operations

- **New LLM Drivers**:
  - Native Gemini driver (`gemini`)
  - Anthropic official SDK driver (`anthropic`)
  - Qwen Code CLI driver (`qwen-cli`)

- **Dashboard Enhancements**:
  - `p` key for pause/resume processes directly from process tree
  - Enhanced debug mode event handling and error reporting
  - Debug mode process selection stability improvements

- **CLI Driver Improvements**:
  - Claude CLI driver dynamic prompt construction
  - `extra_args` provider config field for CLI driver sandbox bypass

- **Dashboard Inspector & Tree-Timeline Unification (Epic 36)**:
  - Step Inspector merge: unified step + system event timeline replaces separate panels (Story 36-1)
  - Agent tree sort fix: time-based priority sorting and new process highlight with fade animation (Story 36-2)
  - Timeline information architecture refactor: default 1-line layout, tool call aggregation with expand, action-typed icons (Story 36-3)
  - Timeline ascending sort default (`o` key toggles direction) aligned with debug mode reading order (Story 36-4)
  - Three-state expand mode: `e` (expand all, sticky), `E` (errors only), `C` (collapse all) with new-step stickiness (Story 36-4)
  - Header indicators for sort direction and expand mode with ASCII fallback (Story 36-4)
  - One-time migration notice for ascending sort change, persisted to `~/.config/rnix/ui-state.json` (Story 36-4)

- **Dashboard Timeline Navigation (Epic 41)**:
  - Fold/expand navigation: `j`/`k`/`↑`/`↓` move across visible rows; `Enter` toggles group fold or drills into leaf detail
  - `[`/`]` jump between group headers, or cycle search matches when search is active
  - Fold markers: `▶` collapsed / `▼` expanded (ASCII fallback: `>` / `v`)
  - Dynamic per-model context window size displayed in timeline header
  - Cache hit rate column per step with driver-aware semantics (openai-compat vs. Anthropic native)

- **Multi-Backend Web Search**:
  - `/dev/web` search backend registry: Tavily, Exa, and SearXNG now supported alongside the built-in fetcher
  - Backend auto-selection and transparent fallback; configure via `TAVILY_API_KEY`, `EXA_API_KEY`, or self-hosted `SEARXNG_URL`

- **Anthropic Prompt Caching**:
  - Three `cache_control` breakpoints injected automatically (system prompt, tool definitions, last user turn)
  - Cache hit rate computed with Anthropic-specific semantics: `CacheReadInputTokens / (input_tokens + CacheReadInputTokens)`

- **LLM Permission Mode & Capability Probing**:
  - Processes declare required permission level; kernel gates execution before the first LLM call
  - Drivers report supported feature flags at init time; unsupported features are gracefully downgraded

- **DeepSeek V4 `thinking_budget` Support**:
  - `thinking_budget` parameter available via both `anthropic` and `openai-compat` drivers

- **Context Slot Tracking**:
  - `CtxSize()` and available-slots API expose precise slot headroom alongside token usage
  - Auto-compact triggers on slot saturation in addition to token thresholds
  - Atomic capacity checks for assistant messages with tool calls prevent split-turn overflow

- **Kernel Observability**:
  - TraceID auto-generated for all top-level processes (no manual `--trace` flag needed)
  - Suspend reason recorded: `budget`, `loop_detect`, `manual`, or `timeout`
  - `FinalSystemPrompt` captured and persisted per process for post-mortem inspection

### Changed

- Claude CLI driver uses `--bare` flag to prevent native tool interference
- Driver-reported tools merged into existing nativeToolDefs without overwriting
- Action execution guidelines and task handling instructions updated
- **Dashboard Architecture Overhaul (Story 38-5 PR11)**:
  - `PaneModel.OnTick(OnTickContext)` adopted across all 8 panes — eliminates ad-hoc poll timers and unifies the refresh contract
  - `StateProvider` interface replaces direct field access; all panes read state through stable accessors
  - Inspector helpers, diff state, hint builders, and status renderers extracted to `internal/dashboard/{inspector,status}` packages
  - `selectPIDMsg` broadcast replaces per-pane PID-change handlers — single source of truth for focused process
  - End-to-end integration test suite added for `dashboardModel`
- Tool I/O lens now shows raw LLM response payload alongside parsed tool calls
- Context reasoning handling enhanced in assistant messages for multi-step accuracy

### Fixed

- LLM viewer navigation and fetching logic
- Parent heartbeat kept alive while waiting for child in SpawnAndWait
- Paused child processes no longer killed on parent context cancel
- Stale detection skipped for paused processes in tree pane
- `Process.Model` backfilled from driver default at spawn time
- EventWriter flushed on every write for immediate disk persistence
- `PausedAt` added to ListProcs wire protocol
- Heartbeat monitor skips paused processes correctly
- Elapsed timer freezes in tree pane when process is paused
- Real step timestamps used in timeline offset column
- `IsPaused` added to ProcInfoWire for IPC transmission
- Tool error handling and recovery logic
- Empty LLM response detection and orphan process tree structure preservation
- Gemini nil parameters schema serialization
- System prompt `env_info` and format consistency
- `ParentUUID` added to IPC wire protocol for correct agent tree hierarchy
- Cross-session tree pollution prevented via ParentUUID
- Error step data recorded at all failure points in reason loop
- Dashboard scroll clipping, orphan tree display, and failed process observability
- Wall-clock timestamps added across all dashboard panels
- Dashboard debug event handling and historical data management
- `P` key unresponsive when timeline has 0 steps + 0 events
- LLM viewer showing "no step data" for processes with data
- "No step data" message for `P`/`L` keys on 0-step processes
- **DeepSeek V4 / Gemini compatibility**:
  - `thinking_budget` correctly wired for both Anthropic-native and OpenAI-compat drivers
  - Gemini rounds-trips `ThoughtSignature` on multi-turn thinking conversations
  - LLM factory warns when `driver=openai` targets a non-OpenAI `base_url`
- Step inspector data fidelity restored across all 5 lenses (Meta, Tool I/O, Context, Raw, Diff)
- Dashboard `DetailModel` cache initialized correctly; no panic on first render after PID change
- Context compaction correctly respects both timeout and slot budget simultaneously
- LLM call timeout and cancellation errors propagate to process state machine instead of hanging
- Tool error handling preserves original error across all three recovery layers (driver → kernel → dashboard)
- Base system prompt injected for all processes regardless of whether an agent config is present

## [0.7.3] - 2026-04-12

### Fixed

- **`rnix run` script runner visibility and killability**: Script runner is now registered as a `SkipReasonLoop` process in the kernel process table, making it visible in `rnix top` and killable via `K`. Child agents receive the script runner's PID as `ParentPID` so they appear correctly nested in the process tree. A three-way context ties together SIGTERM/SIGKILL, daemon shutdown, and client disconnect (Ctrl+C), with `Finish()+Reap()` called on completion to ensure full resource cleanup

## [0.7.2] - 2026-04-12

### Added

- **Reliability & Recovery (Epic 30)**:
  - Unlimited reasoning steps: `DefaultMaxSteps` set to `0` (no limit); `LoopDetector` detects repeated actions and auto-suspends
  - Step persistence and snapshot checkpoints: `CheckpointData` written asynchronously, resumable from last checkpoint
  - Process suspend state: new `Suspended` state with `Suspend()` / `Unsuspend()` kernel methods
  - Resume mechanism: `rnix resume <pid|uuid>` command restores context from checkpoint and allocates a new PID
  - Heartbeat liveness detection: processes emit periodic heartbeats during execution; dashboard shows a stale indicator
  - Supervisor heartbeat monitor: `HeartbeatMonitor` scans for timed-out processes with a three-tier recovery strategy (retry step → suspend → notify)
  - Resource budgets: `MaxTokens` / `MaxCost` config fields; processes are auto-suspended when budget is exceeded
  - Long-task observability in dashboard: Focus Card shows resource budget and heartbeat status; `R` key resumes suspended processes; Timeline auto-aggregates beyond 100 steps

- **Context & Token Management (Epic 31)**:
  - Token metering and VFS result control: `ToolDef` gains `MaxResultTokens`; file reads and shell output are auto-truncated when over limit
  - Context compaction and transfer: manual and automatic compact trigger; compacted context can be handed off to a new process
  - Two-phase shutdown and IPC message persistence: SIGTERM first, escalated to SIGKILL after grace period; IPC messages for permanent processes are persisted to disk and restored on restart

- **Skill System Enhancements (Epic 32)**:
  - New file operations: `edit_file` (exact string replacement), `glob` (path pattern matching), `grep` (content search)
  - `ToolDef` safety metadata: `IsReadOnly`, `IsConcurrencySafe`, `IsDestructive` flags; enforced read-before-write protection and mtime tracking
  - Declarative sectioned system-prompt assembly: `PromptSection` + `SectionRegistry` with static/dynamic partition caching; automatic invalidation on agent compact
  - Deferred skill loading: `agent.yaml` gains `deferred_skills` field (metadata-only load); new `discover_skill` action type loads skills on demand by keyword scoring

- **New VFS Devices (Epic 33)**:
  - `/dev/web`: web content fetching and search with built-in result cache
  - `/dev/lsp`: code intelligence with 9 operations (go-to-definition, find references, hover docs, symbol search, and more)
  - `/dev/tty`: process-to-user interaction for questions and confirmations
  - `/dev/tasks`: dynamic task management — processes can create and track subtasks
  - `/dev/cron`: scheduled task execution

- **Dashboard V2 Event-Stream Architecture (Epic 34)**:
  - Four-tier information hierarchy: process tree + event stream + global status bar + alert bar, replacing the original equal-weight 8-panel layout
  - Process tree visual enhancements: status badges, context usage metrics, retained exited-process hierarchy, common-prefix folding, highlight of most active process
  - Alert bar and unified Timeline: all event types (reasoning steps, compact, budget, spawn, exit, heartbeat timeout) merged into a single timeline; alert bar highlights errors and anomalies
  - Detail Card integration: replaces Focus Card; combines process details, context, and resource info; process tree adapts its width
  - Debug mode: press `d` to enter; strace events interwoven with reasoning steps; context Profile card (Active/Warm/Cold/Leaked); device latency card (per-VFS-device average latency)
  - Orchestration relationship visualization: Compose DAG dependency edge annotations (`◄╌deps`), Pipeline stage markers (`│►[i/n]`); full end-to-end trace across process model, wire protocol, and disk persistence

### Changed

- **VFS device prompts**: all 6 device prompt files (`read_file`, `write_file`, `edit_file`, `glob`, `grep`, `shell`) rewritten following Architecture Decision 33 (CC Baseline principle), restoring canonical CC behavioral guidelines
- **AgentShell code split**: `shell/script.go` (2152 lines) split into 5 single-responsibility files with zero API changes
- **Dashboard render framework**: introduced `renderFixedPanel` to enforce consistent panel dimensions and prevent content overflow

### Fixed

- Dashboard history view freezing when paginating
- Dashboard history view scroll position out of sync with IPC read timeout
- `treeCursor` out of sync with selected process in history view
- CJK character display-width padding errors in the agent tree intent column
- Spurious newlines in intent and result text within agent tree rows
- `computeCtxPercent` incorrectly falling back to global average when PID is not found

### Removed

- History View: functionality consolidated into the Expanded Tree view; press `L` from Expanded Tree to enter the LLM Viewer

## [0.7.1] - 2026-03-28

### Fixed

- **Dashboard Prompt Viewer**:
  - Prompt Viewer Messages tab showing empty `[user]` entries for CLI driver processes — seed initial intent as first user message and skip nil-content user events from CLI drivers
  - Prompt Viewer Tools tab showing `Tools (0)` for CLI driver processes — build tool definitions from tool_call events as fallback when system event doesn't include tools
  - Prompt Viewer Tools tab showing incomplete tool info — now displays step-level tool details: name, description, path, input, result, duration from StepRecord
  - StepRecord Action field incorrectly set to `"tool_call"` instead of actual tool name
  - StepRecord missing ToolResult and ToolInput for CLI driver processes
  - Cursor CLI driver not extracting full tool args and result from tool_call events
  - `extractContentText` not handling `map[string]any` and `string` content formats for assistant/user events
  - `tool_result` content in `[]any` format not being parsed for text extraction

## [0.7.0] - 2026-03-24

### Added

- **Dashboard UX Redesign**: Complete overhaul of the dashboard interaction experience
  - View mode system with navigation restructuring
  - Default focus card view
  - Dashboard file splitting for better maintainability
- **Dashboard Process Inspection**:
  - Kernel process history and IPC query support
  - History view with LLM conversation viewer
  - Process detail panel with timeline drill-down (three-level detail)
  - Prompt view for step-level inspection
- **Dashboard Observability**:
  - StepRecord type with automatic step data logging
  - GetStepDetail IPC method for detailed process step retrieval
  - Distributed tracing integration
  - Security anomaly panel
  - Intent tree integration
- **Dashboard Evaluation & Navigation**:
  - Multi-agent evaluation view
  - Evaluation pane key bindings and navigation hints
  - Top-to-dashboard navigation
- **Process Identification Upgrade**:
  - UUID v7 for process identification
  - StepRecord path migration to UUID-based paths
  - IPC PID-to-UUID mapping
  - Dashboard PID validity checks
- **Unified Reasoning Loop**: Replaced OODA-based dual-loop with a single reasoning loop
  - Extended ActionType with unified prompt templates and planning configuration
  - Circuit breaker and VFS flag downgrade mechanism
  - Comprehensive ATDD tests
- **Configurable Immune System**: Immune system now configurable, disabled by default
- **Native ToolCalls Support**: Native tool calling with VFS device self-describing architecture
- **MaxSteps / MaxTokens Configuration**: New configuration options for step and token limits
- **Project Environment Variable Loading**: Automatic loading of project-level environment variables

### Fixed

- Evaluation pane key binding and navigation hint issues
- Signal handling continuation after timeout in `runRoot`

## [0.6.8] - 2026-03-17

### Added

- Project-level environment variable and provider configuration loading
- VFS tool call protocol injection for both reasoning modes

### Fixed

- Provider merging by name instead of wholesale slice replacement

## [0.6.6] - 2026-03-15

### Added

- **Platform-specific Daemon Handling**: Cross-platform daemon process management
- **Version Management**: ldflags-based version injection with release workflow
- **GitHub Actions CI**: Quality gate CI pipeline
- **GoReleaser**: Automated release configuration with GitHub Actions
- **Process CLI Output Enhancement**: Provider/Model details in process and CLI output
- **Configuration System Redesign**:
  - `rnix init` command with global configuration loading
  - Project-level configuration merging and module adaptation
  - Deprecated configuration file cleanup
- **Community Files**: MIT License, CONTRIBUTING.md, GitHub issue/PR templates
- **Multilingual README**: Chinese and English README files
- **Project Environment Loading**: Project-specific environment variable loading

### Changed

- Configuration file structure and documentation updates
- Enhanced Makefile with GitHub CLI command integration
- Upgraded golangci-lint version with improved coverage handling

## [0.1.0] - 2026-02-23

### Added

- **Project Initialization**: Crux AI Agent OS project structure and infrastructure
- **Process Model**: Process lifecycle state machine (Created → Running → Zombie → Dead)
- **Virtual Filesystem (VFS)**: VFS framework with device registration and FD table
- **Context Management**: Per-process conversation history (CtxAlloc/CtxWrite/BuildPrompt)
- **LLM Driver**: Claude Code CLI driver for LLM interactions
- **Kernel Reasoning Loop**: Spawn and ReasonStep execution loop
- **CLI & UI**: Command-line interface with terminal UI components
- **End-to-End Integration**: Full integration and acceptance testing
- **Skill System**:
  - Skill loader with YAML manifest parsing
  - Host filesystem driver (`/dev/fs`)
  - Shell driver (`/dev/shell`)
  - Skill injection with device permission whitelisting
  - Code-Analyst reference skill
- **LLM Driver Error Handling**: Enhanced error handling and context propagation
- **Step Output Streaming**: Real-time step output streaming
- **Strace Observability**: ConfigResolve strace event tracking
- **Daemon Model**: Background daemon with Unix domain socket communication
- **IPC Protocol**: NDJSON over Unix socket request/response protocol
- **VFS Devices**: `/dev/llm/claude`, `/dev/fs`, `/dev/shell` device implementations

[0.12.0]: https://github.com/rnixai/rnix/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/rnixai/rnix/compare/v0.10.1...v0.11.0
[0.10.1]: https://github.com/rnixai/rnix/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/rnixai/rnix/compare/v0.9.4...v0.10.0
[0.9.4]: https://github.com/rnixai/rnix/compare/v0.9.3...v0.9.4
[0.9.3]: https://github.com/rnixai/rnix/compare/v0.9.2...v0.9.3
[0.9.2]: https://github.com/rnixai/rnix/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/rnixai/rnix/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/rnixai/rnix/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/rnixai/rnix/compare/v0.7.3...v0.8.0
[0.7.3]: https://github.com/rnixai/rnix/compare/v0.7.2...v0.7.3
[0.7.2]: https://github.com/rnixai/rnix/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/rnixai/rnix/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/rnixai/rnix/compare/v0.6.8...v0.7.0
[0.6.8]: https://github.com/rnixai/rnix/compare/v0.6.6...v0.6.8
[0.6.6]: https://github.com/rnixai/rnix/compare/v0.1.0...v0.6.6
[0.1.0]: https://github.com/rnixai/rnix/releases/tag/v0.1.0
