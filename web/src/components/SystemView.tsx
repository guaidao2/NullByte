import { Cpu, Database, FolderTree, Lock, LogOut, Moon, Sparkles, Sun } from "lucide-react";
import { useEffect, useState } from "react";
import type { AppConfig, AuthStatus, ProviderConfig } from "../types";
import { api } from "../lib/api";
import { Btn, Mono } from "./ui";

type Props = {
  health: { version: string; uptimeSeconds: number } | null;
  config: AppConfig | null;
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
  { method: "POST", path: "/api/runs/{id}/timeline/hint", note: "写入一条人工提示：只影响方向、不作为证据，立即唤醒 planner，并投递到运行中 worker 的下一轮 inbox" },
];

export default function SystemView({ health, config, auth, theme, onTheme, onLogout, onSave }: Props) {
  const provider = config?.providers.find((item) => item.id === config.activeProvider) ?? config?.providers[0] ?? null;
  const [draft, setDraft] = useState<ProviderConfig>(provider ?? {
    id: "default", kind: "openai", baseUrl: "", apiKey: "", model: "",
  });
  const [saving, setSaving] = useState(false);
  const [temperatureSet, setTemperatureSet] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [saved, setSaved] = useState(false);
  const [scheduler, setScheduler] = useState({
    workers: config?.runtime.timelineWorkers ?? 3,
    assignments: config?.runtime.timelineAssignments ?? 3,
    events: config?.runtime.timelineEvents ?? 120,
    softSeconds: config?.runtime.timelineAssignmentSoftSeconds ?? 0,
    hardSeconds: config?.runtime.timelineAssignmentHardSeconds ?? 0,
    wallSeconds: config?.runtime.timelineRunWallSeconds ?? 0,
    concludeSteps: config?.runtime.timelineConcludeSteps ?? 0,
    subEventRetention: config?.runtime.timelineSubEventRetention ?? 0,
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
  const [authUsername, setAuthUsername] = useState("");
  const [authCurrent, setAuthCurrent] = useState("");
  const [authNew, setAuthNew] = useState("");
  const [authConfirm, setAuthConfirm] = useState("");
  const [authBusy, setAuthBusy] = useState(false);
  const [authError, setAuthError] = useState("");
  const [authSaved, setAuthSaved] = useState("");

  useEffect(() => {
    setDraft(provider ?? { id: "default", kind: "openai", baseUrl: "", apiKey: "", model: "" });
    setTemperatureSet(Boolean(provider?.temperatureSet || (provider?.temperature ?? 0) !== 0));
  }, [provider?.id, provider?.baseUrl, provider?.apiKey, provider?.model, provider?.kind,
    provider?.contextWindow, provider?.maxTokens, provider?.temperature, provider?.temperatureSet]);

  useEffect(() => {
    if (!config) return;
    setScheduler({
      workers: config.runtime.timelineWorkers,
      assignments: config.runtime.timelineAssignments,
      events: config.runtime.timelineEvents,
      softSeconds: config.runtime.timelineAssignmentSoftSeconds ?? 0,
      hardSeconds: config.runtime.timelineAssignmentHardSeconds ?? 0,
      wallSeconds: config.runtime.timelineRunWallSeconds ?? 0,
      concludeSteps: config.runtime.timelineConcludeSteps ?? 0,
      subEventRetention: config.runtime.timelineSubEventRetention ?? 0,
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
    config?.runtime.timelineConcludeSteps, config?.runtime.timelineSubEventRetention,
    config?.runtime.streamFirstTokenSeconds, config?.runtime.streamIdleSeconds,
    config?.runtime.streamMaxRetries, config?.runtime.streamRetryBudgetSeconds,
    config?.runtime.streamAttemptMaxSeconds,
  ]);

  const modelLimitsError = (() => {
    const contextWindow = draft.contextWindow ?? 0;
    const maxTokens = draft.maxTokens ?? 0;
    const temperature = draft.temperature ?? 0;
    if (contextWindow !== 0 && (contextWindow < 4096 || contextWindow > 1000000)) {
      return "上下文窗口需为 0（继承）或 4096–1,000,000";
    }
    if (maxTokens !== 0 && (maxTokens < 256 || maxTokens > 200000)) {
      return "输出上限需为 0（继承）或 256–200,000";
    }
    if (temperatureSet && (temperature < 0 || temperature > 2)) {
      return "Temperature 需在 0–2";
    }
    return "";
  })();

  async function saveProvider() {
    if (!config) return;
    if (modelLimitsError) {
      setSaveError(modelLimitsError);
      return;
    }
    setSaving(true);
    setSaveError("");
    setSaved(false);
    try {
      const nextProvider = {
        ...draft,
        id: draft.id.trim() || "default",
        temperatureSet,
        temperature: temperatureSet ? (draft.temperature ?? 0) : 0,
      };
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
          timelineConcludeSteps: scheduler.concludeSteps,
          timelineSubEventRetention: scheduler.subEventRetention,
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

  async function saveAuth() {
    const authEnabled = Boolean(auth?.enabled);
    if (authNew.length < 8 || authNew !== authConfirm) return;
    if (authEnabled && !authCurrent) return;
    setAuthBusy(true);
    setAuthError("");
    setAuthSaved("");
    try {
      await api.setPassword(authEnabled
        ? { username: auth?.username ?? "", currentPassword: authCurrent, newPassword: authNew }
        : { username: authUsername.trim(), newPassword: authNew });
      setAuthSaved(authEnabled ? "密码已修改，正在重新登录…" : "登录已启用，正在重新加载…");
      window.location.reload();
    } catch (err) {
      setAuthError(err instanceof Error ? err.message : String(err));
      setAuthBusy(false);
    }
  }

  const authNewTooShort = authNew.length > 0 && authNew.length < 8;
  const authMismatch = authConfirm.length > 0 && authNew !== authConfirm;
  const authReady = authNew.length >= 8 && authNew === authConfirm && (!auth?.enabled || authCurrent.length > 0);

  return (
    <div className="page">
      <div className="page-inner">
        <header className="records-head">
          <div>
            <div className="eyebrow-row"><span className="eyebrow">SYSTEM</span></div>
            <h1>运行环境</h1>
            <p className="records-lede">
              这个界面只做一件事：把 kernel 的时间线呈现成可读的叙事。模型、调度和访问控制都在这里核对。
            </p>
          </div>
        </header>

        <div className="system-grid">
          <section className="system-card system-card-kernel">
            <header><Cpu size={14} aria-hidden /><h3>Kernel</h3></header>
            <dl>
              <div><dt>版本</dt><dd>{health ? <Mono>v{health.version}</Mono> : "—"}</dd></div>
              <div><dt>运行时长</dt><dd>{health ? uptime(health.uptimeSeconds) : "—"}</dd></div>
              <div><dt>监听</dt><dd><Mono>{config?.listen || "—"}</Mono></dd></div>
              <div><dt>数据目录</dt><dd className="path">{config?.dataDir || "—"}</dd></div>
              <div><dt>工作区</dt><dd className="path">{config?.workspace || "—"}</dd></div>
            </dl>
          </section>

          <section className="system-card system-card-model">
            <header><Database size={14} aria-hidden /><h3>模型</h3></header>
            <dl>
              <div><dt>当前 provider</dt><dd><Mono>{provider?.id || "未配置"}</Mono></dd></div>
              <div><dt>模型</dt><dd><Mono>{provider?.model || "—"}</Mono></dd></div>
              <div><dt>Base URL</dt><dd className="path">{provider?.baseUrl || "—"}</dd></div>
              <div><dt>凭据</dt><dd>{provider?.apiKey ? "已配置" : "缺失"}</dd></div>
              <div><dt>上下文窗口</dt><dd>{provider?.contextWindow ? provider.contextWindow.toLocaleString() : config?.runtime.contextWindow ? `继承 ${config.runtime.contextWindow.toLocaleString()}` : "默认 1,000,000"}</dd></div>
              <div><dt>输出上限</dt><dd>{provider?.maxTokens ? provider.maxTokens.toLocaleString() : config?.runtime.maxOutputTokens ? `继承 ${config.runtime.maxOutputTokens.toLocaleString()}` : "默认 32,768"}</dd></div>
              <div><dt>Temperature</dt><dd>{provider?.temperatureSet ? provider.temperature : "默认"}</dd></div>
            </dl>
          </section>

          <section className="system-card system-card-model">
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
                <label htmlFor="provider-context">上下文窗口（tokens）</label>
                <input id="provider-context" className="input" type="number" min={0} max={1000000} step={1024}
                  value={draft.contextWindow ?? 0}
                  onChange={(event) => setDraft({ ...draft, contextWindow: Number(event.target.value) })} />
                <p className="field-hint">0 = 继承 runtime；显式值 4096–1,000,000，不会被夹到更小。</p>
              </div>
              <div className="field">
                <label htmlFor="provider-maxtokens">单次输出上限（tokens）</label>
                <input id="provider-maxtokens" className="input" type="number" min={0} max={200000} step={256}
                  value={draft.maxTokens ?? 0}
                  onChange={(event) => setDraft({ ...draft, maxTokens: Number(event.target.value) })} />
                <p className="field-hint">0 = 继承 runtime；显式值 256–200,000。</p>
              </div>
              <div className="field">
                <label htmlFor="provider-temperature">Temperature</label>
                <label className="field-hint" style={{ display: "flex", gap: 8, alignItems: "center" }}>
                  <input type="checkbox" checked={temperatureSet}
                    onChange={(event) => {
                      setTemperatureSet(event.target.checked);
                      if (event.target.checked && draft.temperature === undefined) {
                        setDraft({ ...draft, temperature: 0 });
                      }
                    }} />
                  覆盖默认值（可显式设为 0）
                </label>
                <input id="provider-temperature" className="input" type="number" min={0} max={2} step={0.1}
                  disabled={!temperatureSet}
                  value={temperatureSet ? (draft.temperature ?? 0) : 0}
                  onChange={(event) => setDraft({ ...draft, temperature: Number(event.target.value) })} />
                <p className="field-hint">不勾选则省略该字段、使用模型默认；0–2，planner 与 worker 共用。</p>
              </div>
              <div className="field">
                <label htmlFor="planner-read">planner 读取窗口（秒）</label>
                <input id="planner-read" className="input" type="number" min={0}
                  value={scheduler.plannerReadSeconds}
                  onChange={(event) => setScheduler({ ...scheduler, plannerReadSeconds: Number(event.target.value) })} />
                <p className="field-hint">planner 按需读时间线的墙钟上限；0 = 不设，仍不设步数上限。</p>
              </div>
              <div className="system-form-actions">
                <Btn size="sm" onClick={() => void saveProvider()} busy={saving} disabled={!config || Boolean(modelLimitsError)}>
                  保存并启用
                </Btn>
                {modelLimitsError ? <span className="field-error">{modelLimitsError}</span> : null}
                {saved ? <span className="system-note">已保存</span> : null}
                {saveError ? <span className="field-error">{saveError}</span> : null}
              </div>
            </div>
          </section>

          <section className="system-card system-card-auth">
            <header><Lock size={14} aria-hidden /><h3>访问控制</h3></header>
            <dl>
              <div><dt>登录</dt><dd>{auth?.enabled ? "已启用" : "未启用"}</dd></div>
              <div><dt>用户名</dt><dd><Mono>{auth?.username || "bot"}</Mono></dd></div>
            </dl>
            <div className="system-form" style={{ marginTop: 12 }}>
              {auth?.enabled ? (
                <div className="field">
                  <label htmlFor="auth-current">当前密码</label>
                  <input id="auth-current" className="input" type="password" autoComplete="current-password"
                    value={authCurrent} onChange={(event) => setAuthCurrent(event.target.value)} />
                </div>
              ) : (
                <div className="field">
                  <label htmlFor="auth-username">用户名（可选）</label>
                  <input id="auth-username" className="input" value={authUsername}
                    placeholder="留空默认 bot" autoComplete="username"
                    onChange={(event) => setAuthUsername(event.target.value)} />
                </div>
              )}
              <div className="field">
                <label htmlFor="auth-new">新密码</label>
                <input id="auth-new" className="input" type="password" autoComplete="new-password"
                  value={authNew} onChange={(event) => setAuthNew(event.target.value)} />
                <p className="field-hint">至少 8 位。</p>
                {authNewTooShort ? <p className="field-error">新密码至少 8 位。</p> : null}
              </div>
              <div className="field">
                <label htmlFor="auth-confirm">确认密码</label>
                <input id="auth-confirm" className="input" type="password" autoComplete="new-password"
                  value={authConfirm} onChange={(event) => setAuthConfirm(event.target.value)} />
                {authMismatch ? <p className="field-error">两次输入的密码不一致。</p> : null}
              </div>
              <div className="system-form-actions">
                <Btn size="sm" onClick={() => void saveAuth()} busy={authBusy} disabled={!authReady}>
                  {auth?.enabled ? "修改密码" : "设置并启用登录"}
                </Btn>
                {authSaved ? <span className="system-note">{authSaved}</span> : null}
                {authError ? <span className="field-error">{authError}</span> : null}
              </div>
            </div>
          </section>

          <section className="system-card system-card-scheduler">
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
                <label htmlFor="timeline-conclude-steps">总结工具轮次</label>
                <input id="timeline-conclude-steps" className="input" type="number" min={0}
                  value={scheduler.concludeSteps}
                  onChange={(event) => setScheduler({ ...scheduler, concludeSteps: Number(event.target.value) })} />
                <p className="field-hint">conclude 的只读 timeline 工具最多跑几轮；0 = 不限制，仅受总结超时约束。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-sub-retention">subtimeline 保留条数</label>
                <input id="timeline-sub-retention" className="input" type="number" min={0}
                  value={scheduler.subEventRetention}
                  onChange={(event) => setScheduler({ ...scheduler, subEventRetention: Number(event.target.value) })} />
                <p className="field-hint">每个 assignment 保留的工具事件数；0 = 保留全部。</p>
              </div>
              <div className="field">
                <label htmlFor="timeline-bootstrap">初始探索</label>                <div className="hint-row">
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

          <section className="system-card system-card-appearance">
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
