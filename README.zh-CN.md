# NullByte

> **一个以证据为原语的 Agent —— 面向安全，也面向一切“已知起点、未知路径、可判定目标”的任务。**
> 给它一个目标，它去行动、去观察，并留下一条你能审计的时间线。

[English](README.md) · **简体中文**

`Go 1.23+` · `React 18` · `SQLite` · `单二进制` · `AGPL-3.0`

---

NullByte 是一个本地优先、通用目的的 Agent。它不绑定某个领域，也不预设固定流程：
CTF、AWD、渗透测试、漏洞研究，或者任何“从已知事实出发，探索到某个可检查目标”的
问题，都可以用同一条时间线来跑。

它只围绕一个核心：**世界，而不是模型，决定什么是真的**。每一步都产生观测，每个结论
都必须指回支撑它的观测。

---

## 我们的思想

大多数 Agent 框架从 prompt 和一块可随意改写的草稿纸开始。NullByte 从一条
**只追加的时间线**开始，并强迫自己只依据观测行动。

**一、世界有否决权。**
计划是预测，工具结果是世界的回复。只有回复能确认或否定预测。Agent 允许犯错，但不
允许假装自己没犯过错。

**二、证据高于断言。**
finding 是记录，不是真理。它必须引用同一 run 里的证据；引用无效的 finding 会被标成
`[unverified]`，不能成为下一条 assignment 的源事实。`verified` 的含义是
**evidence-linked**——证据存在、属于这个 run、且确实被引用，而不是“自然语言已经被
语义证明”。语义判断留给 planner 和人。

**三、只追加的记忆。**
时间线是共享世界。没有原地修改：纠错是新记录，死路保留，已达成的 goal 可以带理由
重开。每个 run 的 genesis 锚和哈希链让静默篡改可被发现。

**四、注意力是稀缺资源。**
指挥官不读全量时间线。它只看紧凑概览，需要时再拉 `frontier / get / search /
neighbors`。工具级细节进入独立的 **subtimeline**，给人看、给兜底模型按需查，而不是
灌进指挥官上下文。

**五、失败也是数据。**
超时、死路、被否掉的假设，都是一等公民。软预算到期时，worker 最近的工具观测会被
总结成一份 inventory，而不是被丢掉。

**六、按时间推进，不按步数。**
没有随意的步数上限。停下来是因为目标已达成、队列空了、墙钟到了或真的出错。流式调用
有首 token / 空闲看门狗和有限重试，连接挂掉不会烧穿整个预算。

**七、团队是协作，不是对抗。**
worker 是共享作战室的队友，不是互相提防的进程。私聊、广播、凭据、攻击向量、死路
都是协作信号。信任只决定注意力排序，永远不覆盖观测。我们不承诺 worker 之间的 OS 级
隔离，也不需要靠它来协作。

---

## 它是怎么跑的

```text
             ┌─────────────────────────────┐
             │  Web UI  ·  CLI  ·  HTTP    │
             └──────────────┬──────────────┘
                            │
                   ┌────────▼────────┐
                   │   Service.Run   │
                   │  planner 循环   │
                   └───┬─────────┬───┘
                       │         │
          有界读取      │         │  assignment
                       │         │
              ┌────────▼───┐  ┌──▼──────────────┐
              │  Planner   │  │  Worker（子进程）│
              │  timeline  │  │  shell/文件/     │
              │  工具      │  │  HTTP/MCP        │
              └────────┬───┘  └──┬───────────────┘
                       │         │
              ┌────────▼─────────▼───────────┐
              │  只追加时间线（SQLite）        │
              │  events · evidence · findings │
              │  goals · assignments          │
              │  subtimeline · 作战室          │
              └───────────────────────────────┘
```

- **时间线**：不可变事件，按哈希链相连。证据、finding、assignment、goal 决策和团队
  消息都在这里。
- **Planner**：读 run 的有界投影，输出 JSON 计划——下一步 assignment、临时 finding、
  goal 决策。它只有主时间线的只读工具，不能执行 shell。
- **Worker**：一个 assignment 一个子进程，拥有完整工具集（shell、文件、HTTP、MCP），
  回写证据和 finding，也能往作战室发协作消息。
- **Subtimeline**：每次工具调用都按 assignment 保存为紧凑、脱敏的观测（有保留上限），
  供人查看和兜底模型按需读取，不注入 planner prompt。
- **作战室**：团队消息（`credential`、`bridge`、`dead_end`、`finding_claim`、`ask`、
  `attack_vector`、`exploit_found`、`opponent_patched`、`flag_format`、`score`），
  支持 broadcast/private 和 AWD 的 objective 类型。

### 生命周期

1. 用 goal 和 scope 创建一个 run。
2. 第一轮是 bootstrap：要么直接解题，要么留下一份紧凑的 inventory。
3. planner 读有界视图，创建 assignment，必要时发出 lead。
4. worker 认领 assignment，行动，回写证据和 finding。
5. 出现已验证的 result 或 flag 时发出 **goal candidate**；由 planner 决定是否接受，
   不会自动判赢。
6. goal 达成后 run 停止，所有步骤留在时间线里。

---

## 特性

- **evidence-linked finding**：`verified` / `[unverified]` 两种状态，带 run 内证据归属
  校验。
- **哈希链审计**：每个 run 有 genesis 锚，事件链可校验。
- **planner 有界读取**：`overview`、`frontier`、`get`、`search`、`neighbors`，不拉全量。
- **subtimeline 工具台**：按 assignment 看工具调用、SSE 实时 tail、保留上限和截断信息。
- **流式稳定性**：首 token / 空闲 / attempt 看门狗、指数退避、累计重试预算，且不会重复
  执行 tool call。
- **软预算真的能留下东西**：到点后把最近的 subtimeline 观测交给无工具 conclude，写出
  inventory，而不是“无证据”。
- **团队与 AWD 模式**：作战室、private/broadcast、按信任排序的路由、`objective_kind`
  （attack / defend / recon），以及可被攻防两侧复用的攻击向量。
- **Web 控制台**：有界时间线、frontier、记录详情、作战室、subtimeline、设置页。
- **本地优先**：单二进制 + SQLite + 内嵌 React UI；支持 OpenAI 兼容和 Anthropic 协议，
  不依赖外部数据库。

---

## 快速开始

需要 Go 1.23+ 和 Node 20+。

```bash
git clone <repo>
cd nullbyte

# 构建 UI、嵌入，并产出无 CGO 的二进制
bash scripts/build.sh

# 运行
./bin/nullbyte-linux-amd64 -l 0.0.0.0:8787
```

打开 UI，在 **Settings** 里配置 provider（base URL、模型、API key），然后创建 run，
填 goal、scope，以及附件或目标 URL。

命令行模式（使用同一数据目录）：

```bash
./bin/nullbyte-linux-amd64 timeline -run <run-id> -worker cli-worker
```

开发：

```bash
go run ./cmd/nullbyte -l 127.0.0.1:8787
cd web && npm run dev   # 可选，前端开发服务器
```

发布构建仅支持 Linux：

```bash
GOOS=linux GOARCH=amd64 bash scripts/build.sh
```

> worker 子进程与服务器共用同一个 OS 用户，但每个 run 现在有独立工作区
> `workspace/<runID>/`。开跑前的附件放进这个目录即可；没有该目录的老 run 会回退到共享
> 工作区，保持兼容。

---

## 取证归档与双导出

数据库永远是核心：agent 的读写、调度、查询、证据链都在 SQLite。原始归档**只是给人看的、
可选的写入型产物**，agent 从不读它。

- **默认关闭。** 只有创建 run 时勾选 **完整会话归档（比赛 / 取证）**（API：
  `"sessionArchive": true`）才会写原始会话；普通 run 不建目录、没有额外开销。
- **per-run 工作区。** 新 run 都在 `workspace/<runID>/` 下执行，`ProcessWorker` 的 cwd
  和文件工具根目录都指向这里，两个 run 互相看不到对方文件。run 创建时会持久化
  isolated/legacy 标记：已隔离的 run 目录被删会直接报错，不会静默回退共享根；
  删除 run（或项目）只清理对应 run 的目录。
- **归档由服务器持有。** 原始归档在 `data/archives/<runID>/`，不在 worker 工作区。
  worker 拿不到这个路径：它通过继承的 stdout 管道（`cmd.Stdout`，不是 worker 可写的文件）
  上报记录，父进程才是权威归档的唯一写者。目录 `0700`、文件 `0600`，拒绝符号链接、
  硬链接和非普通文件；每次 append 前都会重新检查目录及其父目录。
- **归档内容**：
  - `planner.jsonl` —— planner 的完整请求（system、messages、tools）与响应，含 reasoning；
  - `<assignmentID>.jsonl` —— worker 的完整模型请求/响应、每次 tool 调用的完整参数，以及
    tool 结果的输出、exit、stdout/stderr 与耗时；`read_file` 窗口、`grep`/`list_dir`
    上限等工具级裁剪会记成 `truncations`；
  - 归档 run 的 shell 完整 stdout/stderr（截断前）会写成内容寻址的 `*.raw` 文件，与
    JSONL 同目录，行内引用 name/sha256/size（超过 32 MiB 采集上限时标记 truncated）。
    模型看到的仍是正常裁剪后的输出。
  每次模型调用是一条原子 `llm_exchange` 记录（request/response 一起）；JSONL 单次原子
  写入并 fsync；每行带 `prevHash`/`hash`（sha256 hash chain）。每个 run 的 manifest
  记录预期文件、记录数、最后 hash、大小，并在 DB 里再存一份，所以删除/截断可被发现。
  manifest anchor 只增不减：文件变长可以扫描后向上校正，文件变短/内容变化绝不改小，
  一律标 `partial`/`truncated`。child 流与父端排水都有上限（总 64 MiB、动态排水超时），
  超限标 incomplete。**不脱敏**；subtimeline 仍是摘要+脱敏。
- **0a 旧归档只保留、不迁移。** 从 `0a781a4` 升级的 run 保留原来的
  `workspace/<runID>/.nullbyte/sessions` 目录不动。full 导出单列
  `legacyArchive`（`legacy: true`、`verified: false`），只读展示，不重编码、不并入
  `sessions`，源目录永不删除；只要存在 legacy 区，顶层 `archiveVerified` 就是 false。
- **两种导出**（`GET /api/runs/{id}/export`）：
  - `scope=timeline`（默认，行为不变）：从 DB 导出 run/goal/events/findings/assignments，
    日常用。
  - `scope=full`（比赛 / 取证）：同样的 DB 主数据，外加 subtimeline、genesis/meta、
    team trust/deliveries、brief/checkpoint、`teamMessages`（含私聊）、`privateEvidence`、
    `sessions`（可读原始 JSONL + raw 文件元数据）。创建时启用了归档、且 run 已停止时
    返回 `200`：DB 主数据始终完整，归档部分通过 `archiveStatus: ok|partial|missing`、
    `archiveVerified`、`missingFiles`、`truncatedFiles`、`archiveError` 说明缺失/截断。
    运行中的 run 返回 `409`（无法同时取 DB 与归档的一致快照；默认 timeline 导出仍 200）。
    只有创建时从未启用归档也返回 `409`。**不含 workspace 文件、附件和生成物**。
- **完整导出的访问控制。** full 包含未脱敏交换和私有数据：默认必须启用登录并携带有效
  会话；`fullExportAllowLoopback` 是显式的本机模式开关，带转发头的请求不会被当作
  loopback。每次允许/拒绝都会写入该 run 的审计记录。

完整导出是取证产物，不是 agent 输入：`planner.jsonl` / `<assignmentID>.jsonl` 里的内容
永远不会进入 planner 或 worker 的上下文。

---

## 配置

`config.json` 位于二进制旁边（或用 `-data` 指定）。数据目录里有 `nullbyte.sqlite`、
工作区和 run 产物；这些本地文件默认不进 git。

运行时参数（除特别说明外，0 表示“不设置”）：

| 键 | 含义 |
|---|---|
| `timelineWorkers` | 并行 worker 数 |
| `timelineEvents` | 传给 planner 的事件窗口 |
| `maxOutputTokens` | 单次输出上限的 runtime fallback（0=默认 32,768）；provider 的 `maxTokens` 优先 |
| `contextWindow` | 上下文预算的 runtime fallback（0=默认 1,000,000）；provider 的 `contextWindow` 优先 |
| `timelineAssignmentSoftSeconds` | 单 assignment 软预算（0=不设） |
| `timelineAssignmentHardSeconds` | 单 assignment 硬超时（0=不设） |
| `timelineRunWallSeconds` | 整个 run 的墙钟（0=不设） |
| `timelineBootstrapSeconds` | bootstrap 预算（默认 300） |
| `plannerReadSeconds` | planner 读取循环预算（0=不设） |
| `streamFirstTokenSeconds` | 首 token 看门狗（默认 60） |
| `streamIdleSeconds` | 空闲看门狗（默认 90） |
| `streamMaxRetries` | 传输层重试次数（默认 3） |
| `streamRetryBudgetSeconds` | 累计重试预算（默认 900） |
| `streamAttemptMaxSeconds` | 单次 attempt 最长无进展（默认 300） |

provider 级模型设置：`providers[].contextWindow`、`providers[].maxTokens`、
`providers[].temperature`。上下文/输出为 0 时继承上面的 runtime fallback（再退到内置默认）；
显式值校验范围：context `4096–1,000,000`、maxTokens `256–200,000`。`temperature` 范围
0–2；`temperatureSet=true` 时显式 0 会真的发 0，否则省略该字段、使用模型默认。planner
与所有 worker 共用同一组解析值，不再有 worker 专属的上下文夹取。手改非法配置会在启动
（`config.Load`）直接报错，UI/API 保存返回 `400`。

---

## API（节选）

所有接口都走统一的鉴权/同源中间件。

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/api/runs/{id}/timeline/overview` | goal、计数、待办 |
| `GET` | `/api/runs/{id}/timeline/frontier` | 未完成 assignment 与最近 finding |
| `GET` | `/api/runs/{id}/timeline/get` | 单条事件/finding/assignment 及上下文 |
| `GET` | `/api/runs/{id}/timeline/search` | 有界文本/kind/actor 检索 |
| `GET` | `/api/runs/{id}/subtimeline/{assignmentId}` | 单 assignment 的工具台 |
| `GET` | `/api/runs/{id}/team/messages` | 作战室消息（scope/kinds/limit） |
| `POST` | `/api/runs/{id}/timeline/run` | 启动 planner/worker 循环 |
| `POST` | `/api/runs/{id}/timeline/cancel` | 停止 run / 释放认领 |
| `POST` | `/api/runs/{id}/timeline/reopen` | 带理由重开已达成的 goal |
| `POST` | `/api/runs/{id}/timeline/pause-batch` | 停止认领新任务，保留运行中的 worker |
| `GET` | `/api/runs/{id}/export` | 导出 run JSON（默认 `scope=timeline`，`full` 为取证包） |
| `DELETE` | `/api/runs/{id}` | 删除 run 及其全部数据 |

---

## 目录结构

```text
cmd/nullbyte/            入口、CLI、worker 子进程
internal/timeline/       时间线内核：store、planner、worker、service、
                         goal candidate、subtimeline、作战室、console
internal/llm/            OpenAI 兼容 / Anthropic 客户端，流式与重试
internal/tool/           shell、文件、HTTP、MCP
internal/server/         HTTP API、鉴权、内嵌 UI
internal/config/         配置结构、默认值、校验、迁移
web/                     React 控制台（时间线、作战室、subtimeline、设置）
scripts/build.sh         构建 UI + 嵌入 + 交叉编译
```

---

## 状态与限制

NullByte 仍在活跃开发中。它已经在真实 provider 和真实 CTF 目标上跑过，但仍应按研究
级工具对待：

- worker 不做容器隔离；威胁模型是协作团队，不是互相敌对的进程。
- `verified` 是 **evidence-linked**，不是自然语言断言的语义证明。
- 控制台和 API 还在演进，可能保留兼容字段。
- SQLite 单写者；特别大的 run 建议定期导出/轮转。
- 默认 prompt 面向进攻性安全；其他领域可能需要调整 prompt 和工具集。

---

## 贡献

欢迎 issue 和 pull request。提交贡献即表示你同意该贡献可按 AGPL-3.0 和项目的商业
许可同时授权。

---

## 致谢

- **coolmoon** —— 哲学灵感、关于“agent 应该是什么”的长谈、在很多项目里的支持，以及在
  这些东西还没跑通之前就相信它们。代码不是她写的，但这套东西的方向里有她。

---

## 许可

Copyright (C) 2026 **guaidao2**。

**“作者方”** 指原作者本人，以及原作者现在或将来拥有、控制、任职或所属的任何公司、
团队或其他实体，包括名称或结构发生变更的实体。作者方不需要被点名或穷举。

作者方之外的任何人，使用本项目均适用 **GNU Affero 通用公共许可证 v3.0
（AGPL-3.0）**。全文见 [LICENSE](LICENSE) 和 [NOTICE](NOTICE)。如果你修改、分发
本项目，或通过网络提供服务，必须遵守 AGPL-3.0，包括以同一许可证提供完整的对应
源代码。

作者方不受上述 AGPL-3.0 义务约束，保留全部权利，包括以其他条款（含闭源或商业条款）
使用、授权和分发本项目。作者方之外的闭源或商业使用，需要向作者单独取得商业许可。
