import { ArrowRight } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { NewRunDialog, RenameRunDialog, ReopenDialog } from "./components/Dialogs";
import FindingsView from "./components/FindingsView";
import RecordSheet, { type Selection } from "./components/RecordSheet";
import { Palette, Rail, TopBar, type View } from "./components/Shell";
import type { SubtimelineView } from "./components/SubtimelinePanel";
import SystemView from "./components/SystemView";
import TimelineView from "./components/TimelineView";
import WarRoomView from "./components/WarRoomView";
import { Btn, EmptyState, Toast } from "./components/ui";
import { api, ApiError } from "./lib/api";
import { canCancelRun, cancelActionsLocked, goalState, runActionsLocked, runStartLocked } from "./lib/format";
import type {
  AppConfig, AuthStatus, MCPStatus, RunSummary, TimelineEvent, TimelineFinding, TimelineFrontier,
  TimelineOverview, TimelineRecordDetail, TimelineSubEvent, TimelineSubtimelineMeta, TeamMessageView,
} from "./types";

type ToastState = { tone: "error" | "info"; text: string };
type ConsoleData = { overview: TimelineOverview; frontier: TimelineFrontier };
type SubtimelineState = TimelineSubtimelineMeta & {
  events: TimelineSubEvent[];
  truncated: boolean;
  loading: boolean;
};

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

// ------------------------------------------------------------------- login

function Login({ onDone }: { onDone: () => void }) {
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    setBusy(true);
    setError("");
    try {
      await api.login(password);
      onDone();
    } catch (err) {
      setError(messageOf(err));
      setBusy(false);
    }
  }

  return (
    <div className="login">
      <form className="login-card" onSubmit={submit}>
        <div className="brand">
          <span className="brand-mark" aria-hidden><span /><span /><span /></span>
          <div className="brand-text"><strong>NullByte</strong><span>evidence-native agent</span></div>
        </div>
        <h1>进入时间线</h1>
        <p>这台 kernel 开启了访问口令。</p>
        <input
          className="input"
          type="password"
          autoFocus
          value={password}
          placeholder="口令"
          onChange={(event) => setPassword(event.target.value)}
        />
        {error ? <p className="form-error">{error}</p> : null}
        <Btn variant="primary" busy={busy} disabled={!password} type="submit" icon={<ArrowRight size={14} />}>
          登录
        </Btn>
      </form>
    </div>
  );
}

// ------------------------------------------------------------- onboarding

function Onboard({ onNewRun, error }: { onNewRun: () => void; error: string }) {
  return (
    <div className="page">
      <div className="page-inner">
        <section className="onboard">
          <span className="eyebrow">EVIDENCE-NATIVE</span>
          <h1>先给 kernel 一个目标</h1>
          <p>
            这里没有看板，也没有需要维护的图谱。每条 run 只有一条 append-only 时间线：
            目标（goal）、事件（events）、中间产物（findings）、工作队列（assignments）。
          </p>
          <ul className="onboard-list">
            <li><strong>Goal</strong> 你想达成的验收条件，可以被人工重开纠正。</li>
            <li><strong>Event</strong> 每次执行、每条证据都追加一条带哈希的记录。</li>
            <li><strong>Finding</strong> 缺陷、资产、线索、被排除的方向，都可追溯到证据。</li>
            <li><strong>Assignment</strong> 交给通用 worker 的具体工作单元。</li>
          </ul>
          <div className="onboard-actions">
            <Btn variant="primary" onClick={onNewRun}>新建第一个 Run</Btn>
            {error ? <span className="onboard-error">{error}</span> : null}
          </div>
        </section>
      </div>
    </div>
  );
}

// ------------------------------------------------------------------- app

export default function App() {
  const [auth, setAuth] = useState<AuthStatus | null>(null);
  const [booting, setBooting] = useState(true);
  const [health, setHealth] = useState<{ version: string; uptimeSeconds: number } | null>(null);
  const [runs, setRuns] = useState<RunSummary[]>([]);
  const [config, setConfig] = useState<AppConfig | null>(null);
  const [mcp, setMcp] = useState<MCPStatus[]>([]);

  const [activeRunId, setActiveRunId] = useState<string | null>(null);
  // Bounded chronology payload: overview + frontier only. The full timeline is
  // never fetched by the console; older records come from search or /timeline/get.
  const [consoleData, setConsoleData] = useState<ConsoleData | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [actionError, setActionError] = useState("");
  const [busy, setBusy] = useState<"run" | "cancel" | "reopen" | "rename" | "export" | null>(null);
  const [cancelBusy, setCancelBusy] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [elapsed, setElapsed] = useState(0);

  const [view, setView] = useState<View>("timeline");
  const [selection, setSelection] = useState<Selection | null>(null);
  const [detail, setDetail] = useState<TimelineRecordDetail | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState("");
  const [subtimeline, setSubtimeline] = useState<SubtimelineState | null>(null);
  // Team-ops live frame. Kept together with its run id so a switch cannot
  // prepend the previous run's message into the new room.
  const [teamPulse, setTeamPulse] = useState<{ runId: string; message: TeamMessageView } | null>(null);

  const [theme, setTheme] = useState<"light" | "dark">(
    () => (localStorage.getItem("nullbyte-theme-v2") === "dark" ? "dark" : "light"),
  );
  const [railOpen, setRailOpen] = useState(() => window.innerWidth >= 1024);
  const [narrow, setNarrow] = useState(() => window.innerWidth < 1024);
  const [newRunOpen, setNewRunOpen] = useState(false);
  const [reopenOpen, setReopenOpen] = useState(false);
  const [renameOpen, setRenameOpen] = useState(false);
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [toast, setToast] = useState<ToastState | null>(null);

  const activeRef = useRef<string | null>(null);
  activeRef.current = activeRunId;
  // Synchronous gate for the four run-level actions: React state updates are
  // async, so two clicks in the same tick could otherwise both pass the guard.
  const actionLockRef = useRef(false);
  const cancelLockRef = useRef(false);
  // Monotonic cancel generation. A reopen captures it before its awaits and
  // refuses to auto-continue if any cancel happened meanwhile: a finished
  // cancel leaves no lock behind, so the transient cancelBusy state cannot
  // express "the operator canceled after this reopen".
  const cancelEpochRef = useRef(0);
  const loadSeq = useRef(0);
  const detailSeq = useRef(0);
  const [healthDown, setHealthDown] = useState(false);
  const [busyRunId, setBusyRunId] = useState<string | null>(null);
  const consoleRefreshTimer = useRef<number | null>(null);
  const selectedAssignmentRef = useRef<string | null>(null);
  selectedAssignmentRef.current = selection?.type === "assignment" ? selection.id : null;

  const notify = useCallback((tone: ToastState["tone"], text: string) => setToast({ tone, text }), []);

  // throwOnError is used by the reopen flow: it needs to abort before closing
  // the dialog or starting a run when the post-reopen refresh failed.
  const loadConsole = useCallback(async (id: string, throwOnError = false) => {
    const seq = ++loadSeq.current;
    setLoading(true);
    setError("");
    try {
      const [overview, frontier] = await Promise.all([
        api.overview(id, 60),
        api.frontier(id, 40, 60),
      ]);
      if (seq === loadSeq.current && activeRef.current === id) setConsoleData({ overview, frontier });
    } catch (err) {
      const message = messageOf(err);
      if (seq === loadSeq.current && activeRef.current === id && err instanceof ApiError && err.status === 404) {
        let list: RunSummary[];
        try {
          list = await api.runs();
        } catch {
          if (seq === loadSeq.current && activeRef.current === id) setError(message);
          if (throwOnError) throw err;
          return;
        }
        if (seq !== loadSeq.current || activeRef.current !== id) return;
        if (!list.some((run) => run.id === id)) {
          setRuns(list);
          activeRef.current = null;
          setActiveRunId(null);
          setConsoleData(null);
          setSelection(null);
          if (throwOnError) throw err;
          return;
        }
      }
      if (seq === loadSeq.current && activeRef.current === id) setError(message);
      if (throwOnError) throw err;
    } finally {
      if (seq === loadSeq.current) setLoading(false);
    }
  }, []);

  const refreshRuns = useCallback(async (throwOnError = false) => {
    try {
      const list = await api.runs();
      setRuns(list);
      return list;
    } catch (err) {
      if (throwOnError) throw err;
      return [] as RunSummary[];
    }
  }, []);

  const scheduleConsoleRefresh = useCallback(() => {
    if (consoleRefreshTimer.current !== null) return;
    consoleRefreshTimer.current = window.setTimeout(() => {
      consoleRefreshTimer.current = null;
      const id = activeRef.current;
      if (id) void loadConsole(id);
    }, 1500);
  }, [loadConsole]);

  const boot = useCallback(async () => {
    const [h, list] = await Promise.all([
      api.health().catch(() => null),
      api.runs().catch(() => [] as RunSummary[]),
    ]);
    if (h) {
      setHealth({ version: h.version, uptimeSeconds: h.uptimeSeconds });
      setHealthDown(false);
    } else {
      setHealthDown(true);
    }
    setRuns(list);
    void api.config().then(setConfig).catch(() => undefined);
    void api.mcp().then(setMcp).catch(() => undefined);
    const first = activeRef.current ?? list[0]?.id ?? null;
    if (first) {
      activeRef.current = first;
      setActiveRunId(first);
      await loadConsole(first);
    }
    setBooting(false);
  }, [loadConsole]);

  useEffect(() => {
    void (async () => {
      try {
        const status = await api.authStatus();
        setAuth(status);
        if (status.enabled && !status.authenticated) {
          setBooting(false);
          return;
        }
        await boot();
      } catch (err) {
        setError(messageOf(err));
        setBooting(false);
      }
    })();
  }, [boot]);

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    localStorage.setItem("nullbyte-theme-v2", theme);
  }, [theme]);

  useEffect(() => {
    function onResize() {
      const isNarrow = window.innerWidth < 1024;
      setNarrow(isNarrow);
      if (!isNarrow) setRailOpen(true);
    }
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);

  useEffect(() => {
    function onKey(event: KeyboardEvent) {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setPaletteOpen((open) => !open);
      }
      if (event.key === "Escape") setPaletteOpen(false);
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  useEffect(() => {
    if (!activeRunId) return;
    const timer = window.setInterval(() => {
      if (document.hidden) return;
      void loadConsole(activeRunId);
      void api.runs().then(setRuns).catch(() => undefined);
    }, 15000);
    return () => window.clearInterval(timer);
  }, [activeRunId, loadConsole]);

  useEffect(() => {
    if (busy !== "run") {
      setElapsed(0);
      return;
    }
    const timer = window.setInterval(() => setElapsed((value) => value + 1), 1000);
    return () => window.clearInterval(timer);
  }, [busy]);

  // A running agent keeps appending; follow the bounded window live instead of
  // waiting for the POST to return.
  useEffect(() => {
    if (busy !== "run" || busyRunId !== activeRunId || !activeRunId) return;
    const timer = window.setInterval(() => {
      void loadConsole(activeRunId);
    }, 3200);
    return () => window.clearInterval(timer);
  }, [busy, busyRunId, activeRunId, loadConsole]);

  useEffect(() => () => {
    if (consoleRefreshTimer.current !== null) window.clearTimeout(consoleRefreshTimer.current);
  }, []);

  // Live stream: decision events patch the bounded window; tool events land in
  // the currently selected assignment's console only. Non-selected assignments
  // are silent on purpose — they are backfilled on open.
  useEffect(() => {
    if (!activeRunId) return;
    const source = new EventSource(`/api/runs/${activeRunId}/events/stream`);
    source.onmessage = (message) => {
      let frame: any;
      try {
        frame = JSON.parse(message.data);
      } catch {
        return;
      }
      if (frame?.type === "subtimeline.event" && frame.event?.assignmentId) {
        const event = frame.event as TimelineSubEvent;
        if (selectedAssignmentRef.current !== event.assignmentId) return;
        setSubtimeline((previous) => {
          if (!previous || previous.assignmentId !== event.assignmentId) return previous;
          if (previous.events.some((item) => item.id === event.id)) return previous;
          const retention = previous.retention || 200;
          const merged = [...previous.events, event];
          const capped = merged.length > retention ? merged.slice(-retention) : merged;
          return {
            ...previous,
            events: capped,
            total: Math.min(previous.total + 1, retention),
            truncated: previous.truncated || capped.length >= retention,
          };
        });
        return;
      }
      if (frame?.type === "team.message" && frame.message?.id) {
        setTeamPulse({ runId: activeRunId, message: frame.message as TeamMessageView });
        return;
      }
      if (frame?.type === "timeline.event" && frame.event?.id) {
        const event = frame.event as TimelineEvent;
        setConsoleData((previous) => {
          if (!previous || previous.overview.goal.runId !== activeRunId) return previous;
          if (previous.overview.recentEvents.some((item) => item.id === event.id)) return previous;
          const limit = previous.overview.bounds.eventLimit;
          const events = [...previous.overview.recentEvents, event];
          const capped = events.length > limit ? events.slice(-limit) : events;
          return {
            ...previous,
            overview: {
              ...previous.overview,
              recentEvents: capped,
              counts: { ...previous.overview.counts, events: previous.overview.counts.events + 1 },
              bounds: { ...previous.overview.bounds, eventsTruncated: true },
            },
          };
        });
        scheduleConsoleRefresh();
        return;
      }
      if (frame?.type === "timeline.batch_paused" || frame?.type === "timeline.canceled") {
        void loadConsole(activeRunId);
      }
    };
    return () => source.close();
  }, [activeRunId, loadConsole, scheduleConsoleRefresh]);

  // Fetch one record with its bounded neighbourhood on demand.
  useEffect(() => {
    if (!activeRunId || !selection) {
      setDetail(null);
      setDetailError("");
      setDetailLoading(false);
      return;
    }
    const id = activeRunId;
    const current = ++detailSeq.current;
    setDetail(null);
    setDetailError("");
    setDetailLoading(true);
    void api.record(id, selection.type, selection.id)
      .then((next) => {
        if (current === detailSeq.current) setDetail(next);
      })
      .catch((err) => {
        if (current === detailSeq.current) setDetailError(messageOf(err));
      })
      .finally(() => {
        if (current === detailSeq.current) setDetailLoading(false);
      });
  }, [activeRunId, selection]);

  // Opening an assignment backfills its retained tool console. The live SSE
  // feed only appends while this assignment stays selected.
  useEffect(() => {
    if (!activeRunId || selection?.type !== "assignment") {
      setSubtimeline(null);
      return;
    }
    const id = activeRunId;
    const assignmentId = selection.id;
    let cancelled = false;
    setSubtimeline({
      assignmentId, events: [], total: 0, retention: 200, truncated: false, loading: true,
    });
    void api.subtimeline(id, assignmentId, 200)
      .then((response) => {
        if (cancelled) return;
        setSubtimeline({
          assignmentId,
          events: response.events,
          total: response.total,
          retention: response.retention,
          truncated: response.truncated,
          loading: false,
        });
      })
      .catch((err) => {
        if (!cancelled) {
          setSubtimeline({
            assignmentId, events: [], total: 0, retention: 200, truncated: false, loading: false,
          });
          setDetailError(messageOf(err));
        }
      });
    return () => { cancelled = true; };
  }, [activeRunId, selection]);

  useEffect(() => {
    if (!toast) return;
    const timer = window.setTimeout(() => setToast(null), 4200);
    return () => window.clearTimeout(timer);
  }, [toast]);

  const activeRun = useMemo(
    () => runs.find((run) => run.id === activeRunId) ?? null,
    [runs, activeRunId],
  );

  const goalTone = goalState(consoleData?.overview.goal);

  const openRecord = useCallback((type: Selection["type"], id: string) => {
    setSelection({ type, id });
  }, []);

  const openFinding = useCallback((finding: TimelineFinding) => openRecord("finding", finding.id), [openRecord]);
  const openEvent = useCallback((event: TimelineEvent) => openRecord("event", event.id), [openRecord]);
  const openAssignment = useCallback((assignment: { id: string }) => openRecord("assignment", assignment.id), [openRecord]);
  const retryDetail = useCallback(() => {
    if (!selection) return;
    setSelection({ ...selection });
  }, [selection]);

  const selectRun = useCallback((id: string) => {
    activeRef.current = id;
    setActiveRunId(id);
    setConsoleData(null);
    setSelection(null);
    setDetail(null);
    setSubtimeline(null);
    setActionError("");
    setView("timeline");
    // Always reload: clicking the already-active run used to be a no-op
    // because the state did not change.
    void loadConsole(id);
    if (window.innerWidth < 1024) setRailOpen(false);
  }, [loadConsole]);

  const navigate = useCallback((next: View) => {
    setView(next);
    if (window.innerWidth < 1024) setRailOpen(false);
  }, []);

  async function runAgent() {
    if (!activeRunId) return;
    await runAgentFor(activeRunId, false);
  }

  // Starts the run identified by `id`, never whatever is selected now. `force`
  // only skips the stale busy="reopen" state lock: the synchronous ref lock and
  // the cancel/delete locks still apply. Returns false when nothing started.
  async function runAgentFor(id: string, force = false) {
    if (!id) return false;
    if (activeRef.current !== id) {
      if (force) notify("info", "目标已重开，请切回该 run 继续");
      return false;
    }
    if (actionLockRef.current || cancelLockRef.current || runStartLocked(busy, deleting, cancelBusy, force)) {
      if (force) notify("info", "目标已重开，但当前有其他操作在进行，未自动继续 Run");
      return false;
    }
    actionLockRef.current = true;
    setBusy("run");
    setBusyRunId(id);
    setActionError("");
    if (force) notify("info", "目标已重开，正在继续 Run");
    try {
      const result = await api.timelineRun(id);
      if (activeRef.current === id) await loadConsole(id);
      await refreshRuns();
      notify("info", result.canceled
        ? "Run 已停止"
        : result.timedOut
          ? "Run 达到总墙钟上限，已暂停"
          : result.paused
            ? "批次已暂停，正在跑的 worker 未被杀死"
            : `Run 完成：执行了 ${result.ran} 个 worker 步骤`);
      return true;
    } catch (err) {
      const message = messageOf(err);
      if (activeRef.current === id) setActionError(message);
      else notify("error", message);
      return false;
    } finally {
      actionLockRef.current = false;
      setBusy(null);
      setBusyRunId(null);
    }
  }

  async function cancelRun() {
    if (!activeRunId || cancelLockRef.current || cancelActionsLocked(busy, deleting, cancelBusy)) return;
    cancelLockRef.current = true;
    // Any accepted cancel invalidates a reopen continuation, even if it
    // finishes quickly and its transient cancelBusy lock is already gone.
    cancelEpochRef.current += 1;
    const id = activeRunId;
    setActionError("");
    setCancelBusy(true);
    try {
      const result = await api.timelineCancel(id);
      cancelEpochRef.current += 1;
      if (activeRef.current === id) await loadConsole(id);
      await refreshRuns();
      notify("info", `已停止 ${result.canceled} 个未完成 assignment`);
    } catch (err) {
      setActionError(messageOf(err));
    } finally {
      cancelLockRef.current = false;
      setCancelBusy(false);
    }
  }

  async function addHint(text: string) {
    if (!activeRunId) return;
    const id = activeRunId;
    await api.timelineHint(id, text);
    await loadConsole(id);
    notify("info", "提示已写入时间线，并唤醒 planner；运行中的 worker 下一轮读取");
  }

  async function reopenGoal(reason: string) {
    if (!activeRunId || actionLockRef.current || actionLocked) return;
    actionLockRef.current = true;
    const id = activeRunId;
    const cancelEpoch = cancelEpochRef.current;
    setBusy("reopen");
    setBusyRunId(id);
    try {
      await api.timelineReopen(id, reason);
      // Refresh before closing the dialog. If either read fails the error
      // propagates to ReopenDialog, which stays open and visible; no run is
      // started, so an open goal can never hide behind an achieved run with no
      // notice. Only after both reads succeed do we close and release the lock.
      await loadConsole(id, true);
      await refreshRuns(true);
      setReopenOpen(false);
    } finally {
      actionLockRef.current = false;
      setBusy(null);
      setBusyRunId(null);
    }
    // A cancel accepted while the reopen was in flight wins even when it has
    // already finished and released its lock. Only the generation counter can
    // tell us that; do not auto-continue over the operator's cancel.
    if (cancelEpochRef.current !== cancelEpoch) {
      notify("info", "目标已重开，但取消操作已发生，未自动继续");
      return;
    }
    // Continue the exact run this reopen belonged to. runAgentFor re-checks
    // activeRef, so switching runs during the refresh never starts the newly
    // selected run; force only ignores this render's stale busy="reopen".
    await runAgentFor(id, true);
  }

  async function renameRun(title: string) {
    if (!activeRunId || actionLockRef.current || actionLocked) return;
    const id = activeRunId;
    actionLockRef.current = true;
    setBusy("rename");
    setBusyRunId(id);
    try {
      await api.renameRun(id, title);
      await refreshRuns();
      setRenameOpen(false);
      notify("info", "Run 已重命名");
    } catch (err) {
      setActionError(messageOf(err));
    } finally {
      actionLockRef.current = false;
      setBusy(null);
      setBusyRunId(null);
    }
  }

  async function deleteRun() {
    if (!activeRunId || actionLockRef.current || actionLocked) return;
    if (!window.confirm("删除这个 run？时间线、findings、assignments 都会一起删除。")) return;
    actionLockRef.current = true;
    const id = activeRunId;
    setActionError("");
    setDeleting(true);
    try {
      await api.deleteRun(id);
      const list = await refreshRuns();
      const next = list.find((run) => run.id !== id)?.id ?? null;
      activeRef.current = next;
      setActiveRunId(next);
      setConsoleData(null);
      setSelection(null);
      setDetail(null);
      setSubtimeline(null);
      setRenameOpen(false);
      if (next) void loadConsole(next);
      notify("info", "Run 已删除");
    } catch (err) {
      setActionError(messageOf(err));
    } finally {
      actionLockRef.current = false;
      setDeleting(false);
    }
  }

  async function exportRun(scope: "timeline" | "full" = "timeline") {
    if (!activeRunId || actionLockRef.current || actionLocked) return;
    const id = activeRunId;
    actionLockRef.current = true;
    setBusy("export");
    setBusyRunId(id);
    setActionError("");
    try {
      const blob = await api.exportRun(id, scope);
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = `nullbyte-${id}${scope === "full" ? "-full" : ""}.json`;
      anchor.style.display = "none";
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 0);
      notify("info", scope === "full" ? "已导出完整会话归档" : "已导出主时间线");
    } catch (err) {
      setActionError(messageOf(err));
    } finally {
      actionLockRef.current = false;
      setBusy(null);
      setBusyRunId(null);
    }
  }

  async function createRun(payload: Record<string, unknown>) {
    const created = await api.createRun(payload);
    setNewRunOpen(false);
    const list = await refreshRuns();
    activeRef.current = created.run.id;
    setActiveRunId(created.run.id);
    setView("timeline");
    if (!list.some((run) => run.id === created.run.id)) {
      setRuns((prev) => [
        { ...created.run, goals: 1, openGoals: 1, intents: 0, facts: 0, findings: 0, running: false },
        ...prev,
      ]);
    }
    await loadConsole(created.run.id);
    notify("info", "Run 已创建，时间线已开篇");
  }

  async function logout() {
    try {
      await api.logout();
    } finally {
      window.location.reload();
    }
  }

  if (auth?.enabled && !auth.authenticated) {
    return <Login onDone={() => window.location.reload()} />;
  }

  if (booting) {
    return (
      <div className="boot">
        <div className="boot-mark" aria-hidden><span /><span /><span /></div>
        <p>正在读取 kernel 状态…</p>
      </div>
    );
  }

  const railHealth: "ok" | "down" | "unknown" = healthDown ? "down" : health ? "ok" : "unknown";
  const activeBusy = busy && busyRunId === activeRunId ? busy : null;
  const busyElsewhere = Boolean(busy && busyRunId !== activeRunId);
  const actionLocked = runActionsLocked(busy, deleting, cancelBusy);
  const cancelLocked = cancelActionsLocked(busy, deleting, cancelBusy);

  const subtimelineView: SubtimelineView | null = subtimeline
    ? { ...subtimeline, live: detail?.assignment?.status === "running" }
    : null;

  return (
    <div className={`app ${railOpen ? "rail-open" : ""} ${narrow ? "is-narrow" : ""}`}>
      {railOpen && narrow ? (
        <div className="rail-backdrop" onClick={() => setRailOpen(false)} aria-hidden />
      ) : null}

      {railOpen ? (
        <Rail
          view={view}
          runs={runs}
          activeRunId={activeRunId}
          goal={consoleData?.overview.goal ?? null}
          counts={consoleData?.overview.counts ?? null}
          version={health?.version}
          health={railHealth}
          collapsed={narrow}
          onNavigate={navigate}
          onSelectRun={selectRun}
          onNewRun={() => setNewRunOpen(true)}
          onToggleTheme={() => setTheme(theme === "light" ? "dark" : "light")}
          theme={theme}
          onClose={() => setRailOpen(false)}
          onPalette={() => setPaletteOpen(true)}
        />
      ) : null}

      <main className="main">
        <TopBar
          run={activeRun}
          goalLabel={consoleData?.overview.goal.description ?? ""}
          goalTone={goalTone}
          running={Boolean(activeRun?.running)}
          busy={activeBusy}
          busyElsewhere={busyElsewhere}
          locked={actionLocked}
          elapsedSeconds={elapsed}
          onRun={() => void runAgent()}
          onCancel={() => void cancelRun()}
          onReopen={() => setReopenOpen(true)}
          onRename={() => setRenameOpen(true)}
          onExportTimeline={() => void exportRun("timeline")}
          onExportFull={() => void exportRun("full")}
          onDelete={() => void deleteRun()}
          onRefresh={() => { if (activeRunId) void loadConsole(activeRunId); void refreshRuns(); }}
          onOpenRail={() => setRailOpen(true)}
          showRailButton={!railOpen}
          canReopen={Boolean(consoleData && consoleData.overview.goal.status === "achieved")}
          canCancel={canCancelRun(
            activeRun?.status,
            consoleData?.overview.counts.openAssignments ?? 0,
            activeBusy,
            deleting,
            cancelBusy,
          )}
          cancelLocked={cancelLocked}
        />

        {view === "timeline" ? (
          runs.length === 0 && !activeRunId ? (
            <Onboard onNewRun={() => setNewRunOpen(true)} error={error} />
          ) : (
            <TimelineView
              runId={activeRunId ?? ""}
              overview={consoleData?.overview ?? null}
              frontier={consoleData?.frontier ?? null}
              loading={loading}
              error={error}
              actionError={actionError}
              onRetry={() => { if (activeRunId) void loadConsole(activeRunId); }}
              onSelectFinding={openFinding}
              onSelectEvent={openEvent}
              onSelectAssignment={openAssignment}
              onOpenFindings={() => setView("findings")}
              onAddHint={addHint}
            />
          )
        ) : null}

        {view === "warroom" ? (
          activeRunId ? (
            <WarRoomView
              runId={activeRunId}
              pulse={teamPulse?.runId === activeRunId ? teamPulse.message : null}
              onSelectAssignment={(id) => openRecord("assignment", id)}
            />
          ) : (
            <Onboard onNewRun={() => setNewRunOpen(true)} error="先选一个 run 才能进入作战室。" />
          )
        ) : null}

        {view === "findings" ? (
          <FindingsView
            runId={activeRunId}
            overview={consoleData?.overview ?? null}
            onSelect={openFinding}
            onBack={() => setView("timeline")}
          />
        ) : null}

        {view === "system" ? (
          <SystemView
            health={health}
            config={config}
            auth={auth}
            theme={theme}
            onTheme={setTheme}
            onLogout={() => void logout()}
            onSave={async (next) => {
              const saved = await api.saveConfig(next);
              setConfig(saved);
            }}
          />
        ) : null}
      </main>

      {selection ? (
        <RecordSheet
          selection={selection}
          detail={detail}
          loading={detailLoading}
          error={detailError}
          subtimeline={subtimelineView}
          onClose={() => setSelection(null)}
          onOpen={openRecord}
          onRetry={retryDetail}
        />
      ) : null}

      {newRunOpen ? (
        <NewRunDialog onClose={() => setNewRunOpen(false)} onCreate={createRun} />
      ) : null}

      {reopenOpen && consoleData ? (
        <ReopenDialog goal={consoleData.overview.goal} onClose={() => setReopenOpen(false)} onReopen={reopenGoal} />
      ) : null}

      {renameOpen ? (
        <RenameRunDialog run={activeRun} onClose={() => setRenameOpen(false)} onRename={renameRun} />
      ) : null}

      {paletteOpen ? (
        <Palette
          runs={runs}
          findings={consoleData?.frontier.findings ?? []}
          onPickRun={selectRun}
          onPickFinding={openFinding}
          onClose={() => setPaletteOpen(false)}
        />
      ) : null}

      {toast ? <Toast tone={toast.tone} text={toast.text} onDismiss={() => setToast(null)} /> : null}
    </div>
  );
}
