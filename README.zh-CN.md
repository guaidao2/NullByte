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

交叉编译：

```bash
GOOS=windows GOARCH=amd64 bash scripts/build.sh
```

> worker 子进程与服务器共用同一个 OS 用户和工作区。做评测前，先重置工作区（只保留
> 附件），再开新 run，避免上一轮产物被复用。

---

## 配置

`config.json` 位于二进制旁边（或用 `-data` 指定）。数据目录里有 `nullbyte.sqlite`、
工作区和 run 产物；这些本地文件默认不进 git。

运行时参数（除特别说明外，0 表示“不设置”）：

| 键 | 含义 |
|---|---|
| `timelineWorkers` | 并行 worker 数 |
| `timelineEvents` | 传给 planner 的事件窗口 |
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
| `GET` | `/api/runs/{id}/export` | 导出 run JSON |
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
