import { Cpu, Database, FolderTree, LogOut, Moon, Plug, Sparkles, Sun } from "lucide-react";
import { useEffect, useState } from "react";
import type { AppConfig, AuthStatus, MCPStatus, ProviderConfig } from "../types";
import { Btn, Mono } from "./ui";

type Props = {
  health: { version: string; uptimeSeconds: number } | null;
  config: AppConfig | null;
  mcp: MCPStatus[];
  auth: AuthStatus | null;
  theme: "light" | "dark";
  onTheme: (theme: "light" | "dark") => void;
  onLogout: () => void;
  onSave: (config: AppConfig) => Promise<void>;
};

function uptime(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return "—";
  const days = Math.floor(seconds / 86400);
  const hours = Math.floor((seconds % 86400) / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  if (days > 0) return `${days} 天 ${hours} 小时`;
  if (hours > 0) return `${hours} 小时 ${minutes} 分`;
  return `${minutes} 分`;
}

const endpoints = [
  { method: "GET", path: "/api/runs/{id}/timeline/overview", note: "有界顶部概览：goal 状态、计数、活跃 assignment、最近 goal_candidate、事件尾部（上限 200）" },
  { method: "GET", path: "/api/runs/{id}/timeline/frontier", note: "有界工作前沿：pending/running assignment 与最近 finding（各列表有上限，返回截断标记）" },
  { method: "GET", path: "/api/runs/{id}/timeline/get", note: "按 type+id 取单条事件/finding/assignment 及其有界关联（证据、反向引用、依赖、来源分派）" },
  { method: "GET", path: "/api/runs/{id}/timeline/search", note: "有界搜索：kind/actor/文本/type 过滤，单页上限 100，返回精确总数与截断标记" },
  { method: "GET", path: "/api/runs/{id}/timeline", note: "旧的全量快照（events/findings 各 500 + assignments）；控制台默认不再使用" },
  { method: "POST", path: "/api/runs/{id}/timeline/run", note: "持续运行：编排 → 认领 → 写事件与证据，直到 goal/无可做工作/取消" },
  { method: "POST", path: "/api/runs/{id}/timeline/cancel", note: "停止当前 run，取消未完成 assignment，并记录 run_canceled" },
  { method: "POST", path: "/api/runs/{id}/timeline/pause-batch", note: "指挥官暂停批次：停止认领新 assignment，不杀正在跑的 worker" },
  { method: "GET", path: "/api/runs/{id}/subtimeline/{assignmentId}", note: "按 assignment 拉取独立工具控制台；每 assignment 保留 200 条，返回 total/truncated" },
  { method: "POST", path: "/api/runs/{id}/timeline/reopen", note: "把已达成的目标退回进行中，并把理由作为纠错记录追加进时间线" },
  { method: "POST", path: "/api/runs/{id}/timeline/hint", note: "写入一条人工提示：只影响方向、不作为证据，planner/worker 下一轮读取" },
];

export default function SystemView({ health, config, mcp, auth, theme, onTheme, onLogout, onSave }: Props) {
  const provider = config?.providers.find((item) => item.id === config.activeProvider) ?? config?.providers[0] ?? null;
  const online = mcp.filter((server) => server.state === "ready" || server.state === "online").length;
  const [draft, setDraft] = useState<ProviderConfig>(provider ?? {
    id: "default", kind: "openai", baseUrl: "", apiKey: "", model: "",
  });
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [saved, setSaved] = useState(false);
  const [scheduler, setScheduler] = useState({
    workers: config?.runtime.timelineWorkers ?? 3,
    assignments: config?.runtime.timelineAssignments ?? 3,
    events: config?.runtime.timelineEvents ?? 120,
    softSeconds: config?.runtime.timelineAssignmentSoftSeconds ?? 0,
    hardSeconds: config?.runtime.timelineAssignmentHardSeconds ?? 0,
    wallSeconds: config?.runtime.timelineRunWallSeconds ?? 0,
    bootstrapSeconds: config?.runtime.timelineBootstrapSeconds ?? 300,
    plannerReadSeconds: config?.runtime.plannerReadSeconds ?? 120,
    streamFirstTokenSeconds: config?.runtime.streamFirstTokenSeconds ?? 60,
    streamIdleSeconds: config?.runtime.streamIdleSeconds ?? 90,
    streamMaxRetries: config?.runtime.streamMaxRetries ?? 3,
    streamRetryBudgetSeconds: config?.runtime.streamRetryBudgetSeconds ?? 900,
    streamAttemptMaxSeconds: config?.runtime.streamAttemptMaxSeconds ?? 300,
  });
  const [savingScheduler, setSavingScheduler] = useState(false);
  const [schedulerError, setSchedulerError] = useState("");
  const [schedulerSaved, setSchedulerSaved] = useState(false);

  useEffect(() => {
    setDraft(provider ?? { id: "default", kind: "openai", baseUrl: "", apiKey: "", model: "" });
  }, [provider?.id, provider?.baseUrl, provider?.apiKey, provider?.model, provider?.kind]);

  useEffect(() => {
    if (!config) return;
    setScheduler({
      workers: config.runtime.timelineWorkers,
      assignments: config.runtime.timelineAssignments,
      events: config.runtime.timelineEvents,
      softSeconds: config.runtime.timelineAssignmentSoftSeconds ?? 0,
      hardSeconds: config.runtime.timelineAssignmentHardSeconds ?? 0,
      wallSeconds: config.runtime.timelineRunWallSeconds ?? 0,
      bootstrapSeconds: config.runtime.timelineBootstrapSeconds ?? 300,
      plannerReadSeconds: config.runtime.plannerReadSeconds ?? 120,
      streamFirstTokenSeconds: config.runtime.streamFirstTokenSeconds ?? 60,
      streamIdleSeconds: config.runtime.streamIdleSeconds ?? 90,
      streamMaxRetries: config.runtime.streamMaxRetries ?? 3,
      streamRetryBudgetSeconds: config.runtime.streamRetryBudgetSeconds ?? 900,
      streamAttemptMaxSeconds: config.runtime.streamAttemptMaxSeconds ?? 300,
    });
  }, [
    config?.runtime.timelineWorkers, config?.runtime.timelineAssignments,
    config?.runtime.timelineEvents, config?.runtime.timelineAssignmentSoftSeconds,
    config?.runtime.timelineAssignmentHardSeconds, config?.runtime.timelineRunWallSeconds,
    config?.runtime.timelineBootstrapSeconds, config?.runtime.plannerReadSeconds,
    config?.runtime.streamFirstTokenSeconds, config?.runtime.streamIdleSeconds,
    config?.runtime.streamMaxRetries, config?.runtime.streamRetryBudgetSeconds,
    config?.runtime.streamAttemptMaxSeconds,
  ]);

  async function saveProvider() {
    if (!config) return;
    setSaving(true);
    setSaveError("");
    setSaved(false);
    try {
      const nextProvider = { ...draft, id: draft.id.trim() || "default" };
      const originalID = provider?.id;
      const replacesOriginal = originalID && config.providers.some((item) => item.id === originalID);
      const exists = config.providers.some((item) => item.id === nextProvider.id);
      const providers = replacesOriginal
        ? config.providers.map((item) => item.id === originalID ? nextProvider : item)
        : exists
          ? config.providers.map((item) => item.id === nextProvider.id ? nextProvider : item)
          : [...config.providers, nextProvider];
      await onSave({ ...config, providers, activeProvider: nextProvider.id });
      setSaved(true);
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  async function saveScheduler() {
    if (!config) return;
    setSavingScheduler(true);
    setSchedulerError("");
    setSchedulerSaved(false);
    try {
      await onSave({
        ...config,
        runtime: {
          ...config.runtime,
          timelineWorkers: scheduler.workers,
          timelineAssignments: scheduler.assignments,
          timelineEvents: scheduler.events,
          timelineAssignmentSoftSeconds: scheduler.softSeconds,
          timelineAssignmentHardSeconds: scheduler.hardSeconds,
          timelineRunWallSeconds: scheduler.wallSeconds,
          timelineBootstrapSeconds: scheduler.bootstrapSeconds,
          plannerReadSeconds: scheduler.plannerReadSeconds,
          streamFirstTokenSeconds: scheduler.streamFirstTokenSeconds,
          streamIdleSeconds: scheduler.streamIdleSeconds,
          streamMaxRetries: scheduler.streamMaxRetries,
          streamRetryBudgetSeconds: scheduler.streamRetryBudgetSeconds,
          streamAttemptMaxSeconds: scheduler.streamAttemptMaxSeconds,
        },
      });
      setSchedulerSaved(true);
    } catch (err) {
      setSchedulerError(err instanceof Error ? err.message : String(err));
    } finally {
      setSavingScheduler(false);
    }
  }

  return (
    <div className="page">
      <div className="page-inner">
        <header className="records-head">
          <div>
            <div className="eyebrow-row"><span className="eyebrow">SYSTEM</span></div>
            <h1>运行环境</h1>
            <p className="records-lede">
              这个界面只做一件事：把 kernel 的时间线呈现成可读的叙事。模型、MCP、调度都在这里核对。
            </p>
          </div>
        </header>

        <div className="system-grid">
          <section className="system-card">
            <header><Cpu size={14} aria-hidden /><h3>Kernel</h3></header>
            <dl>
              <div><dt>版本</dt><dd>{health ? <Mono>v{health.version}</Mono> : "—"}</dd></div>
              <div><dt>运行时长</dt><dd>{health ? uptime(health.uptimeSeconds) : "—"}</dd></div>
              <div><dt>监听</dt><dd><Mono>{config?.listen || "—"}</Mono></dd></div>
              <div><dt>数据目录</dt><dd className="path">{config?.dataDir || "—"}</dd></div>
              <div><dt>工作区</dt><dd className="path">{config?.workspace || "—"}</dd></div>
            </dl>
          </section>

          <section className="system-card">
            <header><Database size={14} aria-hidden /><h3>模型</h3></header>
            <dl>
              <div><dt>当前 provider</dt><dd><Mono>{provider?.id || "未配置"}</Mono></dd></div>
              <div><dt>模型</dt><dd><Mono>{provider?.model || "—"}</Mono></dd></div>
              <div><dt>Base URL</dt><dd className="path">{provider?.baseUrl || "—"}</dd></div>
              <div><dt>凭据</dt><dd>{provider?.apiKey ? "已配置" : "缺失"}</dd></div>
              <div><dt>上下文窗口</dt><dd>{provider?.contextWindow ? provider.contextWindow.toLocaleString() : "—"}</dd></div>
            </dl>
          </section>

          <section className="system-card">
            <header><Database size={14} aria-hidden /><h3>模型配置</h3></header>
            <div className="system-form">
              <div className="field">
                <label htmlFor="provider-id">Provider ID</label>
                <input id="provider-id" className="input" value={draft.id}
                  onChange={(event) => setDraft({ ...draft, id: event.target.value })} placeholder="default" />
              </div>
              <div className="field">
                <label htmlFor="provider-kind">协议</label>
                <select id="provider-kind" className="select" value={draft.kind}
                  onChange={(event) => setDraft({ ...draft, kind: event.target.value })}>
                  <option value="openai">OpenAI 兼容</option>
                  <option value="anthropic">Anthropic</option>
                </select>
              </div>
              <div className="field">
                <label htmlFor="provider-base">Base URL</label>
                <input id="provider-base" className="input" value={draft.baseUrl}
                  onChange={(event) => setDraft({ ...draft, baseUrl: event.target.value })} placeholder="https://api.example.com/v1" />
              </div>
              <div className="field">
                <label htmlFor="provider-key">API Key</label>
                <input id="provider-key" className="input" type="password" value={draft.apiKey}
                  onChange={(event) => setDraft({ ...draft, apiKey: event.target.value })} placeholder="留空则保留已保存的 key" autoComplete="off" />
              </div>
              <div className="field">
                <label htmlFor="provider-model">Model</label>
                <input id="provider-model" className="input" value={draft.model}
                  onChange={(event) => setDraft({ ...draft, model: event.target.value })} placeholder="model-id" />
              </div>
              <div className="field">
                <label htmlFor="planner-read">planner 读取窗口（秒）</label>
                <input id="planner-read" className="input" type="number" min={0}
                  value={scheduler.plannerReadSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, plannerReadSeconds: Number(event.target.value) })} />
                <p className="field-hint">planner 按需读时间线的墙钟上限；0 = 不设，仍不设步数上限。</p>
              </div>
              <div className="system-form-actions">
                <Btn size="sm" onClick={() => void saveProvider()} busy={saving} disabled={!config}>
                  保存并启用
                </Btn>
                {saved ? <span className="system-note">已保存</span> : null}
                {saveError ? <span className="field-error">{saveError}</span> : null}
              </div>
            </div>
          </section>

          <section className="system-card">
            <header><Cpu size={14} aria-hidden /><h3>调度</h3></header>
            <div className="system-form">
              <div className="field">
                <label htmlFor="timeline-workers">并发 worker 数</label>
                <input id="timeline-workers" className="input" type="number" min={1} max={32}
                  value={scheduler.workers}
                  onChange={(event) => setScheduler({ ...scheduler, workers: Number(event.target.value) })} />
                <p className="field-hint">每个 Run 同时运行的 assignment worker 数。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-assignments">planner 批量</label>
                <input id="timeline-assignments" className="input" type="number" min={1} max={20}
                  value={scheduler.assignments}
                  onChange={(event) => setScheduler({ ...scheduler, assignments: Number(event.target.value) })} />
                <p className="field-hint">单次规划最多派发多少个 assignment。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-events">上下文事件数</label>
                <input id="timeline-events" className="input" type="number" min={20} max={2000}
                  value={scheduler.events}
                  onChange={(event) => setScheduler({ ...scheduler, events: Number(event.target.value) })} />
                <p className="field-hint">planner/worker 每次读取的最近事件数。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-soft">assignment 软预算（秒）</label>
                <input id="timeline-soft" className="input" type="number" min={0}
                  value={scheduler.softSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, softSeconds: Number(event.target.value) })} />
                <p className="field-hint">到点后停止当前工具循环，进入一次无工具总结；0 = 不设。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-hard">assignment 硬超时（秒）</label>
                <input id="timeline-hard" className="input" type="number" min={0}
                  value={scheduler.hardSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, hardSeconds: Number(event.target.value) })} />
                <p className="field-hint">子进程墙钟上限；0 = 不设（不再有隐藏的 30 分钟兜底）。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-wall">run 总墙钟（秒）</label>
                <input id="timeline-wall" className="input" type="number" min={0}
                  value={scheduler.wallSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, wallSeconds: Number(event.target.value) })} />
                <p className="field-hint">整条 run 的上限；到点会暂停并记录，0 = 不设。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-bootstrap">初始探索</label>
                <div className="hint-row">
                  <label className="kv-note" style={{ display: "flex", gap: 6, alignItems: "center" }}>
                    <input type="checkbox" checked={scheduler.bootstrapSeconds > 0}
                      onChange={(event) => setScheduler({ ...scheduler, bootstrapSeconds: event.target.checked ? 300 : 0 })} />
                    开启
                  </label>
                  <input id="timeline-bootstrap" className="input" type="number" min={0}
                    value={scheduler.bootstrapSeconds}
                    onChange={(event) => setScheduler({ ...scheduler, bootstrapSeconds: Number(event.target.value) })} />
                </div>
                <p className="field-hint">开启后先跑一次有软预算的侦察；0 = 直接进 planner。</p>
              </div>
              <div className="field">
                <label htmlFor="stream-first-token">流式首 token 截止（秒）</label>
                <input id="stream-first-token" className="input" type="number" min={0}
                  value={scheduler.streamFirstTokenSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, streamFirstTokenSeconds: Number(event.target.value) })} />
                <p className="field-hint">连接建立后这么久没有首个内容/推理/工具增量就中止并重试；0 = 不设截止。</p>
              </div>
              <div className="field">
                <label htmlFor="stream-idle">流式空闲截止（秒）</label>
                <input id="stream-idle" className="input" type="number" min={0}
                  value={scheduler.streamIdleSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, streamIdleSeconds: Number(event.target.value) })} />
                <p className="field-hint">流已开始后连续这么久没有新增量就中止并重试；0 = 不设截止。</p>
              </div>
              <div className="field">
                <label htmlFor="stream-retries">流式重试次数</label>
                <input id="stream-retries" className="input" type="number" min={0}
                  value={scheduler.streamMaxRetries}
                  onChange={(event) => setScheduler({ ...scheduler, streamMaxRetries: Number(event.target.value) })} />
                <p className="field-hint">超时/429/5xx/连接错误时在同一请求上额外重试几次；0 = 不重试。重试不消耗 agent 轮次。</p>
              </div>
              <div className="field">
                <label htmlFor="stream-retry-budget">流式重试总预算（秒）</label>
                <input id="stream-retry-budget" className="input" type="number" min={0}
                  value={scheduler.streamRetryBudgetSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, streamRetryBudgetSeconds: Number(event.target.value) })} />
                <p className="field-hint">一次逻辑流调用（含全部尝试与退避）最多花多久。单次 attempt 不能超过剩余预算；0 = 不设累计预算。</p>
              </div>
              <div className="field">
                <label htmlFor="stream-attempt-max">单次尝试总上限（秒）</label>
                <input id="stream-attempt-max" className="input" type="number" min={0}
                  value={scheduler.streamAttemptMaxSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, streamAttemptMaxSeconds: Number(event.target.value) })} />
                <p className="field-hint">单次 attempt 允许多久完全没有新数据帧；每收到一帧就重置，所以健康长流不会被砍，静默卡死会被中止。首 token/空闲/本项都为 0 才真正无上限；0 = 不设。</p>
              </div>
              <div className="system-form-actions">
                <Btn size="sm" onClick={() => void saveScheduler()} busy={savingScheduler} disabled={!config}>
                  保存调度
                </Btn>
                {schedulerSaved ? <span className="system-note">已保存</span> : null}
                {schedulerError ? <span className="field-error">{schedulerError}</span> : null}
              </div>
            </div>
          </section>

          <section className="system-card">
            <header><Plug size={14} aria-hidden /><h3>能力</h3></header>
            <dl>
              <div><dt>MCP 在线</dt><dd>{mcp.length ? `${online} / ${mcp.length}` : "未接入"}</dd></div>
            </dl>
            {mcp.length > 0 ? (
              <ul className="system-mcp">
                {mcp.slice(0, 6).map((server) => (
                  <li key={server.id}>
                    <span className={`status-dot status-${server.state === "ready" || server.state === "online" ? "good" : "muted"}`} aria-hidden />
                    <span>{server.id}</span>
                    <em>{server.tools} tools</em>
                  </li>
                ))}
              </ul>
            ) : null}
          </section>

          <section className="system-card">
            <header><Sparkles size={14} aria-hidden /><h3>外观</h3></header>
            <div className="theme-row">
              <button className={`theme-choice ${theme === "light" ? "is-on" : ""}`} onClick={() => onTheme("light")}>
                <Sun size={14} />浅色
              </button>
              <button className={`theme-choice ${theme === "dark" ? "is-on" : ""}`} onClick={() => onTheme("dark")}>
                <Moon size={14} />深色
              </button>
            </div>
            <p className="system-note">主题偏好保存在本地，与 kernel 状态无关。</p>
            {auth?.enabled ? (
              <div className="system-session">
                <span><FolderTree size={12} aria-hidden />{auth.username || "user"}</span>
                <Btn size="sm" icon={<LogOut size={13} />} onClick={onLogout}>退出登录</Btn>
              </div>
            ) : null}
          </section>
        </div>

        <section className="system-contract">
          <h3>时间线契约</h3>
          <p>界面上的时间线数据都来自这些只读端点；没有隐藏的本地状态。</p>
          <ul>
            {endpoints.map((endpoint) => (
              <li key={endpoint.path}>
                <span className={`verb verb-${endpoint.method.toLowerCase()}`}>{endpoint.method}</span>
                <Mono>{endpoint.path}</Mono>
                <em>{endpoint.note}</em>
              </li>
            ))}
          </ul>
        </section>
      </div>
    </div>
  );
}
