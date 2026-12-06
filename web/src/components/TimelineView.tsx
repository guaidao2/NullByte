import {
  ArrowRight, ArrowUpRight, CheckCircle2, CircleDashed, CornerDownRight, Link2, Minus,
  Quote, Search, Terminal, Undo2, Waves,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import type {
  TimelineAssignment, TimelineEvent, TimelineFinding, TimelineFrontier, TimelineOverview,
  TimelineOverviewCounts, TimelineSearchResult,
} from "../types";
import {
  assignmentPhase, assignmentRole, assignmentStatus, dayKey, dayLabel, eventKind, eventsUpToGoalAchieved, factKind, factRef,
  findingHeadline, findingKind, findingStatus, goalState, goalStateMeta, relativeTime, shortHash,
  shortTime, fullTime, truncate,
} from "../lib/format";
import { api } from "../lib/api";
import { Btn, EmptyState, HashChip, Mono, Pill, Skeleton } from "./ui";

// The chronology is a bounded view. It renders exactly what the bounded console
// endpoints return: an overview strip, a frontier window, one capped search
// page, and the newest event tail. Older records are reached through search and
// the single-record detail sheet, never by paging the whole timeline in.

type Props = {
  runId: string;
  overview: TimelineOverview | null;
  frontier: TimelineFrontier | null;
  loading: boolean;
  error: string;
  actionError: string;
  onRetry: () => void;
  onSelectFinding: (finding: TimelineFinding) => void;
  onSelectEvent: (event: TimelineEvent) => void;
  onSelectAssignment: (assignment: TimelineAssignment) => void;
  onOpenFindings: () => void;
  onAddHint: (text: string) => Promise<void>;
};

// ------------------------------------------------------------------- goal

function GoalSeal({ state }: { state: "achieved" | "reopened" | "open" }) {
  const meta = goalStateMeta[state];
  return (
    <div className={`seal seal-${state}`}>
      <span className="seal-mark" aria-hidden>
        {state === "achieved" ? <CheckCircle2 size={17} /> : state === "reopened" ? <Undo2 size={17} /> : <CircleDashed size={17} />}
      </span>
      <div className="seal-text">
        <strong>{meta.label}</strong>
        <span>{meta.note}</span>
      </div>
    </div>
  );
}

function OverviewHeader({
  overview, onSelectAssignment, onSelectEvent,
}: {
  overview: TimelineOverview;
  onSelectAssignment: (assignment: TimelineAssignment) => void;
  onSelectEvent: (event: TimelineEvent) => void;
}) {
  const { goal, counts, activeAssignments, recentGoalCandidate } = overview;
  const state = goalState(goal);
  const achieved = state === "achieved";
  const assignmentsByStatus = counts.assignmentsByStatus ?? {};
  const runningCount = assignmentsByStatus.running ?? activeAssignments.length;
  const pendingCount = assignmentsByStatus.pending ?? Math.max(counts.openAssignments - runningCount, 0);
  return (
    <section className={`goal goal-${state}`}>
      <div className="goal-main">
        <div className="goal-eyebrow">
          <span>GOAL</span>
          <Mono title={goal.id}>{shortHash(goal.id)}</Mono>
          {goal.reopenedAt ? <span className="goal-eyebrow-flag">重开于 {relativeTime(goal.reopenedAt)}</span> : null}
        </div>
        <h1 className="goal-desc">{goal.description || "未命名的目标"}</h1>
        <div className="goal-acceptance">
          <span className="goal-acceptance-label">验收条件 · acceptance</span>
          <p>{goal.acceptance?.trim() ? goal.acceptance : "还没有显式验收条件，kernel 会依据目标描述判断是否达成。"}</p>
        </div>
        {goal.reopenReason ? (
          <div className="goal-reopen">
            <Quote size={13} aria-hidden />
            <p>{goal.reopenReason}</p>
          </div>
        ) : null}

        <div className="overview-active">
          <span className="overview-label">
            活跃 assignment · {runningCount}{achieved ? "（收尾中）" : ""}
          </span>
          {runningCount === 0 ? (
            <p className="overview-empty">
              {achieved
                ? "目标已达成，没有正在收尾的 assignment。"
                : "当前没有运行中的 assignment。pending 队列见右侧 Frontier。"}
            </p>
          ) : (
            <ul className="overview-active-list">
              {activeAssignments.map((assignment) => (
                <li key={assignment.id}>
                  <button onClick={() => onSelectAssignment(assignment)} title={assignment.objective}>
                    <span className="status-dot status-accent" aria-hidden />
                    <span>{truncate(assignment.objective, 52)}</span>
                    {assignment.worker ? <em>{assignment.worker}</em> : null}
                    <Terminal size={11} aria-hidden />
                  </button>
                </li>
              ))}
            </ul>
          )}
          {achieved && pendingCount > 0 ? (
            <p className="overview-empty">
              目标已达成，{pendingCount} 个未执行 pending assignment 已收起。
            </p>
          ) : null}
        </div>

        {recentGoalCandidate ? (
          <div className="goal-candidate">
            <span className="goal-candidate-label">GOAL CANDIDATE</span>
            <button onClick={() => onSelectEvent(recentGoalCandidate)} title={recentGoalCandidate.body}>
              <span className="status-dot status-good" aria-hidden />
              <span>{truncate(recentGoalCandidate.summary || recentGoalCandidate.body || "候选结果", 90)}</span>
              <em>{relativeTime(recentGoalCandidate.ts)}</em>
              <ArrowUpRight size={12} aria-hidden />
            </button>
            <p>候选只唤醒 planner，不会自动判定目标达成。</p>
          </div>
        ) : null}
      </div>
      <div className="goal-side">
        <GoalSeal state={state} />
        <dl className="goal-stats">
          <div><dt>events</dt><dd>{counts.events}</dd></div>
          <div><dt>evidence</dt><dd>{counts.evidence}</dd></div>
          <div>
            <dt>findings</dt>
            <dd>{counts.findings}<em>{counts.findingsByStatus.confirmed ?? 0} confirmed</em></dd>
          </div>
          <div>
            <dt>queue</dt>
            <dd>
              {achieved ? <span className="kv-note">已结束</span> : (
                <>{counts.openAssignments}<em>open / {counts.assignments} total</em></>
              )}
            </dd>
          </div>
        </dl>
        <div className="goal-times">
          <span><i>开始</i>{relativeTime(goal.createdAt)}</span>
          {goal.achievedAt ? <span><i>达成</i>{relativeTime(goal.achievedAt)}</span> : null}
          {goal.reopenedAt ? <span><i>重开</i>{relativeTime(goal.reopenedAt)}</span> : null}
        </div>
      </div>
    </section>
  );
}

// ------------------------------------------------------------------ hint

function HintComposer({ onAddHint }: { onAddHint: (text: string) => Promise<void> }) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    const value = text.trim();
    if (!value || busy) return;
    setBusy(true);
    setError("");
    try {
      await onAddHint(value);
      setText("");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="hint-composer">
      <div className="hint-copy">
        <strong>人工提示</strong>
        <span>只影响方向，不作为证据；会唤醒 planner，并投递到运行中 worker 的下一轮 inbox。</span>
      </div>
      <div className="hint-row">
        <input
          className="input"
          value={text}
          placeholder="例如：优先检查 login.php 的 passwd 参数；这是人工判断，不是证据"
          onChange={(event) => setText(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter") {
              event.preventDefault();
              void submit();
            }
          }}
        />
        <Btn variant="primary" busy={busy} disabled={!text.trim()} onClick={() => void submit()}>
          添加提示
        </Btn>
      </div>
      {error ? <p className="field-error">{error}</p> : null}
    </section>
  );
}

// ------------------------------------------------------------------ search

const kindOptions: { group: string; value: string; label: string }[] = [
  { group: "事件", value: "evidence", label: "证据 evidence" },
  { group: "事件", value: "finding", label: "Finding 事件" },
  { group: "事件", value: "assignment", label: "分派 assignment" },
  { group: "事件", value: "assignment_done", label: "分派完成" },
  { group: "事件", value: "assignment_failed", label: "分派失败" },
  { group: "事件", value: "goal_candidate", label: "goal candidate" },
  { group: "事件", value: "planner_noop", label: "planner noop" },
  { group: "事件", value: "planner_failed", label: "planner failed" },
  { group: "事件", value: "run_stalled", label: "run stalled" },
  { group: "事件", value: "message", label: "消息 message" },
  { group: "Finding", value: "result", label: "结果 result" },
  { group: "Finding", value: "lead", label: "线索 lead" },
  { group: "Finding", value: "asset", label: "资产 asset" },
  { group: "Finding", value: "negative", label: "排除 negative" },
  { group: "Finding", value: "correction", label: "纠错 correction" },
  { group: "Finding", value: "hint", label: "人工提示 hint" },
];

function SearchPanel({
  runId, onSelectFinding, onSelectEvent,
}: {
  runId: string;
  onSelectFinding: (finding: TimelineFinding) => void;
  onSelectEvent: (event: TimelineEvent) => void;
}) {
  const [query, setQuery] = useState("");
  const [type, setType] = useState<"all" | "event" | "finding">("all");
  const [kind, setKind] = useState("");
  const [actor, setActor] = useState("");
  const [result, setResult] = useState<TimelineSearchResult | null>(null);
  const [searching, setSearching] = useState(false);
  const [error, setError] = useState("");
  const seq = useRef(0);

  const active = Boolean(query.trim() || kind || actor || type !== "all");

  useEffect(() => {
    if (!active) {
      seq.current += 1;
      setResult(null);
      setSearching(false);
      setError("");
      return;
    }
    const current = ++seq.current;
    const timer = window.setTimeout(() => {
      setSearching(true);
      setError("");
      void api.search(runId, { q: query, type, kind, actor, limit: 40 })
        .then((next) => {
          if (current === seq.current) setResult(next);
        })
        .catch((err) => {
          if (current === seq.current) setError(err instanceof Error ? err.message : String(err));
        })
        .finally(() => {
          if (current === seq.current) setSearching(false);
        });
    }, 260);
    return () => window.clearTimeout(timer);
  }, [runId, active, query, type, kind, actor]);

  const totalMatches = (result?.totals.events ?? 0) + (result?.totals.findings ?? 0);

  return (
    <section className="console-search">
      <div className="console-search-head">
        <div>
          <h2>Search · 有界检索</h2>
          <p>按 kind / actor / 文本检索事件与 finding；单次最多 40 条，超出会明确提示截断。</p>
        </div>
        {active ? (
          <button
            className="link-btn"
            onClick={() => { setQuery(""); setType("all"); setKind(""); setActor(""); }}
          >
            清空条件
          </button>
        ) : null}
      </div>
      <div className="console-search-fields">
        <label className="search-field console-search-text">
          <Search size={13} aria-hidden />
          <input
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            placeholder="搜索 summary / body / target / detail / 事实数据…"
            aria-label="搜索时间线"
          />
        </label>
        <label className="console-select">
          <span>类型</span>
          <select value={type} onChange={(event) => setType(event.target.value as typeof type)}>
            <option value="all">全部</option>
            <option value="event">事件</option>
            <option value="finding">Finding</option>
          </select>
        </label>
        <label className="console-select">
          <span>kind</span>
          <select value={kind} onChange={(event) => setKind(event.target.value)}>
            <option value="">不限</option>
            {kindOptions.map((option) => (
              <option key={`${option.group}-${option.value}`} value={option.value}>
                {option.group} · {option.label}
              </option>
            ))}
          </select>
        </label>
        <label className="console-select console-actor">
          <span>actor</span>
          <input
            value={actor}
            onChange={(event) => setActor(event.target.value)}
            placeholder="human / worker-a…"
          />
        </label>
      </div>

      {!active ? (
        <p className="console-search-hint">输入关键词或选择筛选条件后，这里返回最近匹配的一页记录。</p>
      ) : error ? (
        <p className="field-error">{error}</p>
      ) : searching && !result ? (
        <Skeleton lines={3} />
      ) : result ? (
        <div className="console-search-result">
          <p className="console-search-meta">
            {result.returned === 0
              ? "没有匹配记录。"
              : `显示 ${result.returned} 条 · 匹配事件 ${result.totals.events} / finding ${result.totals.findings}`}
            {result.truncated ? <strong> · 已截断，只返回上限内最新的一页，请收窄条件</strong> : null}
            {searching ? <span> · 检索中…</span> : null}
          </p>
          {result.items.length > 0 ? (
            <ul className="search-hit-list">
              {result.items.map((item) => {
                if (item.type === "event" && item.event) {
                  const event = item.event;
                  const meta = eventKind(event.kind);
                  return (
                    <li key={`event-${event.id}`}>
                      <button className="search-hit" onClick={() => onSelectEvent(event)}>
                        <Pill tone={meta.tone}>{meta.label}</Pill>
                        <span className="search-hit-main">
                          <strong>{truncate(event.summary || event.body || event.target || "事件", 96)}</strong>
                          <em>{event.actor || "kernel"} · {event.kind}{event.target ? ` · ${truncate(event.target, 36)}` : ""}</em>
                        </span>
                        <span className="search-hit-side">{shortTime(event.ts)}<ArrowRight size={11} /></span>
                      </button>
                    </li>
                  );
                }
                if (item.finding) {
                  const finding = item.finding;
                  const meta = findingKind(finding.kind);
                  const status = findingStatus(finding.status);
                  return (
                    <li key={`finding-${finding.id}`}>
                      <button className="search-hit" onClick={() => onSelectFinding(finding)}>
                        <Pill tone={meta.tone}>{meta.label}</Pill>
                        <span className="search-hit-main">
                          <strong>{truncate(findingHeadline(finding), 96)}</strong>
                          {finding.unverified ? <span className="tag-unverified">未验证</span> : null}
                          <em>
                            {finding.actor || "kernel"} · {status.label}
                            {finding.target ? ` · ${truncate(finding.target, 36)}` : ""}
                            {finding.evidenceIds?.length ? ` · ${finding.evidenceIds.length} 证据` : ""}
                          </em>
                        </span>
                        <span className="search-hit-side">{shortTime(finding.ts)}<ArrowRight size={11} /></span>
                      </button>
                    </li>
                  );
                }
                return null;
              })}
            </ul>
          ) : null}
          {totalMatches > result.returned && !result.truncated ? (
            <p className="console-search-meta">还有 {totalMatches - result.returned} 条未显示。</p>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}

// ------------------------------------------------------------------ story

function Entry({
  event, finding, onSelectFinding, onSelectEvent,
}: {
  event: TimelineEvent;
  finding?: TimelineFinding;
  onSelectFinding: (finding: TimelineFinding) => void;
  onSelectEvent: (event: TimelineEvent) => void;
}) {
  const kind = eventKind(event.kind);
  const isFinding = event.kind === "finding" || event.kind === "asset";
  const isGoalBeat = event.kind.startsWith("goal");
  const evidenceCount = event.evidenceIds?.length ?? 0;

  return (
    <article className={`entry entry-${kind.tone} ${isFinding ? "entry-is-finding" : ""} ${isGoalBeat ? "entry-is-goal" : ""}`}>
      <div className="entry-gutter">
        <time title={fullTime(event.ts)}>{shortTime(event.ts)}</time>
        <span className="entry-dot" aria-hidden />
      </div>
      <div className="entry-card">
        <header className="entry-head">
          <span className="entry-kind">{kind.label}</span>
          <span className="entry-actor">{event.actor || "kernel"}</span>
          {event.target ? <span className="entry-target"><CornerDownRight size={11} />{truncate(event.target, 60)}</span> : null}
          <Span />
          <HashChip value={event.hash} />
          <button className="entry-open" onClick={() => onSelectEvent(event)} aria-label="查看事件详情">详情</button>
        </header>
        {event.summary ? <p className="entry-summary">{event.summary}</p> : null}
        {event.body ? <p className="entry-text">{truncate(event.body, 460)}</p> : null}
        {(evidenceCount > 0 || finding) ? (
          <footer className="entry-foot">
            {evidenceCount > 0 ? (
              <span className="entry-evidence"><Link2 size={11} />{evidenceCount} 条证据</span>
            ) : null}
            {finding ? (
              <button className="entry-finding" onClick={() => onSelectFinding(finding)} title={findingHeadline(finding)}>
                <span className={`kind-dot kind-${findingKind(finding.kind).tone}`} aria-hidden />
                {truncate(findingHeadline(finding), 58)}
                <ArrowUpRight size={12} />
              </button>
            ) : null}
          </footer>
        ) : null}
      </div>
    </article>
  );
}

/** Filler that pushes the following header to the right inside a flex row. */
function Span() {
  return <span className="entry-span" aria-hidden><Minus size={10} /></span>;
}

// ------------------------------------------------------------------- rails

function AssignmentRow({
  assignment, onSelectAssignment,
}: { assignment: TimelineAssignment; onSelectAssignment: (assignment: TimelineAssignment) => void }) {
  const status = assignmentStatus(assignment.status);
  const phase = assignmentPhase(assignment.phase);
  const role = assignmentRole(assignment.role);
  return (
    <li className="frontier-assign-row">
      <button className="frontier-assign" onClick={() => onSelectAssignment(assignment)} title={assignment.objective}>
        <span className="frontier-assign-title">{truncate(assignment.objective, 68)}</span>
        <span className="frontier-assign-meta">
          <Pill tone={status.tone}>{status.label}</Pill>
          {role ? <span className={`kind-tag kind-${role.tone}`}>{role.label}</span> : null}
          {phase ? <Pill tone={phase.tone}>{phase.label}</Pill> : null}
          {assignment.target ? <em>{truncate(assignment.target, 26)}</em> : null}
        </span>
      </button>
      <button
        className="frontier-console"
        title="打开工具控制台 · subtimeline"
        aria-label="打开工具控制台"
        onClick={() => onSelectAssignment(assignment)}
      >
        <Terminal size={13} />
      </button>
    </li>
  );
}

function FrontierRail({
  frontier, counts, goalAchieved, onSelectAssignment, onSelectFinding,
}: {
  frontier: TimelineFrontier;
  counts: TimelineOverviewCounts;
  goalAchieved: boolean;
  onSelectAssignment: (assignment: TimelineAssignment) => void;
  onSelectFinding: (finding: TimelineFinding) => void;
}) {
  const assignmentGroups = useMemo(
    () => ["running", "pending"]
      .filter((status) => !(goalAchieved && status === "pending"))
      .map((status) => ({
        status,
        rows: frontier.assignments.filter((item) => item.status === status),
      })).filter((group) => group.rows.length > 0),
    [frontier.assignments, goalAchieved],
  );
  const runningVisible = frontier.assignments.filter((item) => item.status === "running").length;
  const assignmentsByStatus = counts.assignmentsByStatus ?? {};
  const runningTotal = assignmentsByStatus.running ?? runningVisible;
  const pendingTotal = assignmentsByStatus.pending ?? Math.max(counts.openAssignments - runningTotal, 0);
  const findingGroups = useMemo(
    () => ["open", "confirmed", "rejected"].map((status) => ({
      status,
      rows: frontier.findings.filter((item) => item.status === status),
    })).filter((group) => group.rows.length > 0),
    [frontier.findings],
  );

  return (
    <>
      <section className="aside-block">
        <header className="aside-head">
          <h3>Frontier · 待处理</h3>
          <span className="aside-count">
            {goalAchieved
              ? `${runningTotal} 个正在收尾`
              : `${frontier.assignments.length}/${frontier.counts.openAssignments} open`}
          </span>
        </header>
        {frontier.bounds.assignmentsTruncated ? (
          <p className="truncation-note">只显示最新 {frontier.bounds.assignmentLimit} 条 open assignment，队列已截断。</p>
        ) : null}
        {assignmentGroups.length === 0 ? (
          <p className="aside-empty">
            {goalAchieved && runningTotal > 0
              ? `列表已截断，仍有 ${runningTotal} 个正在收尾。`
              : goalAchieved
                ? "目标已达成，没有正在收尾的 assignment。"
                : "没有 pending / running assignment。点顶部 Run 让 kernel 继续规划。"}
          </p>
        ) : (
          assignmentGroups.map((group) => (
            <div key={group.status} className="frontier-group">
              <div className="frontier-group-head">
                <span className={`status-dot status-${assignmentStatus(group.status).tone}`} aria-hidden />
                <span>{assignmentStatus(group.status).label}{goalAchieved && group.status === "running" ? "（收尾中）" : ""}</span>
                <em>{group.rows.length}</em>
              </div>
              <ul className="assign-list">
                {group.rows.map((assignment) => (
                  <AssignmentRow key={assignment.id} assignment={assignment} onSelectAssignment={onSelectAssignment} />
                ))}
              </ul>
            </div>
          ))
        )}
        {goalAchieved && pendingTotal > 0 ? (
          <p className="aside-empty">
            目标已达成，{pendingTotal} 个未执行 pending assignment 已收起。
          </p>
        ) : null}
      </section>

      <section className="aside-block">
        <header className="aside-head">
          <h3>Findings · 按状态</h3>
          <span className="aside-count">{frontier.findings.length}/{frontier.counts.findings}</span>
        </header>
        {frontier.bounds.findingsTruncated ? (
          <p className="truncation-note">只显示最近 {frontier.bounds.findingLimit} 条 finding，共 {frontier.counts.findings} 条。</p>
        ) : null}
        {findingGroups.length === 0 ? (
          <p className="aside-empty">还没有 finding。worker 会在执行中写下中间产物。</p>
        ) : (
          findingGroups.map((group) => {
            const status = findingStatus(group.status);
            return (
              <div key={group.status} className="frontier-group">
                <div className="frontier-group-head">
                  <span className={`status-dot status-${status.tone}`} aria-hidden />
                  <span>{status.label}</span>
                  <em>{group.rows.length}</em>
                </div>
                <ul className="finding-mini-list">
                  {group.rows.map((finding) => {
                    const kind = findingKind(finding.kind);
                    const fact = factKind(finding.factKind, finding.kind);
                    return (
                      <li key={finding.id}>
                        <button className="finding-mini" onClick={() => onSelectFinding(finding)} title={findingHeadline(finding)}>
                          <span className="finding-mini-top">
                            <span className={`kind-tag kind-${kind.tone}`}>{kind.label}</span>
                            {finding.unverified ? <span className="tag-unverified">未验证</span> : null}
                            {fact ? <em className="finding-mini-fact" title={fact.hint}>{fact.label}</em> : null}
                            <span className="finding-mini-status">{shortTime(finding.ts)}</span>
                          </span>
                          <strong>{truncate(findingHeadline(finding), 72)}</strong>
                          <span className="finding-mini-meta">
                            {finding.target ? <em>{truncate(finding.target, 32)}</em> : null}
                            {finding.evidenceIds?.length ? <em>{finding.evidenceIds.length} 证据</em> : null}
                            {finding.sourceAssignmentId ? <em>{factRef(finding.sourceAssignmentId)}</em> : null}
                          </span>
                        </button>
                      </li>
                    );
                  })}
                </ul>
              </div>
            );
          })
        )}
      </section>
    </>
  );
}

function RecentEvidence({ events, onSelectEvent }: { events: TimelineEvent[]; onSelectEvent: (event: TimelineEvent) => void }) {
  if (events.length === 0) {
    return <p className="aside-empty">当前窗口没有证据事件；更早的证据可以用搜索查看。</p>;
  }
  return (
    <ul className="evidence-list">
      {events.map((event) => (
        <li key={event.id}>
          <button className="evidence-row" onClick={() => onSelectEvent(event)}>
            <Waves size={12} aria-hidden />
            <span>{truncate(event.summary || event.target || event.body || "证据", 44)}</span>
            <em>{shortTime(event.ts)}</em>
          </button>
        </li>
      ))}
    </ul>
  );
}

// -------------------------------------------------------------------- view

export default function TimelineView({
  runId, overview, frontier, loading, error, actionError, onRetry, onSelectFinding, onSelectEvent,
  onSelectAssignment, onOpenFindings, onAddHint,
}: Props) {
  const findingsById = useMemo(() => {
    const map = new Map<string, TimelineFinding>();
    for (const finding of frontier?.findings ?? []) map.set(finding.id, finding);
    return map;
  }, [frontier]);

  const visibleEvents = useMemo(
    () => eventsUpToGoalAchieved(overview?.recentEvents ?? [], overview?.goal.status === "achieved"),
    [overview],
  );

  const chapters = useMemo(() => {
    const groups: { key: string; label: string; events: TimelineEvent[] }[] = [];
    for (const event of visibleEvents) {
      const key = dayKey(event.ts);
      const last = groups[groups.length - 1];
      if (last && last.key === key) last.events.push(event);
      else groups.push({ key, label: dayLabel(event.ts), events: [event] });
    }
    return groups;
  }, [visibleEvents]);

  const recentEvidence = useMemo(
    () => visibleEvents.filter((event) => event.kind === "evidence").slice(-5).reverse(),
    [visibleEvents],
  );

  if (loading && !overview) {
    return (
      <div className="page">
        <div className="page-inner">
          <Skeleton lines={2} />
          <div className="stack-gap" />
          <Skeleton lines={6} />
        </div>
      </div>
    );
  }

  if (error && !overview) {
    return (
      <div className="page">
        <div className="page-inner">
          <EmptyState title="时间线加载失败" hint={error} action={<Btn onClick={onRetry}>重试</Btn>} />
        </div>
      </div>
    );
  }

  if (!overview || !frontier) {
    return (
      <div className="page">
        <div className="page-inner">
          <EmptyState
            title="还没有选择 run"
            hint="从左侧选择一个 run，或新建一个 run 来开始一条新的时间线。"
          />
        </div>
      </div>
    );
  }

  const totalEvents = overview.counts.events;

  return (
    <div className="page">
      <div className="page-inner">
        <OverviewHeader overview={overview} onSelectAssignment={onSelectAssignment} onSelectEvent={onSelectEvent} />
        <HintComposer onAddHint={onAddHint} />

        {actionError ? <div className="action-error">{actionError}</div> : null}

        <SearchPanel runId={runId} onSelectFinding={onSelectFinding} onSelectEvent={onSelectEvent} />

        <div className="workspace">
          <section className="story">
            <header className="story-head">
              <div className="story-title">
                <h2>Chronology · 有界视图</h2>
                <p>
                  只显示最近 {overview.bounds.eventLimit} 条事件
                  {overview.bounds.eventsTruncated
                    ? `（共 ${totalEvents} 条，已截断；更早记录用上方检索）`
                    : `（共 ${totalEvents} 条，已全部显示）`}
                </p>
              </div>
              <div className="story-tools">
                <button className="chip" onClick={onOpenFindings}>全部 Findings{frontier.counts.findings ? ` ${frontier.counts.findings}` : ""}</button>
              </div>
            </header>

            {visibleEvents.length === 0 ? (
              <EmptyState
                title="时间线还是空的"
                hint="点顶部 Run 让 kernel 规划第一个 assignment，事件会逐条追加在这里。"
              />
            ) : (
              <div className="chapters">
                {overview.bounds.eventsTruncated ? (
                  <p className="truncation-note">
                    窗口截断：页面只拉取最新 {overview.bounds.eventLimit} 条事件，不把全量 timeline 塞进浏览器。
                  </p>
                ) : null}
                {chapters.map((chapter) => (
                  <div key={chapter.key} className="chapter">
                    <div className="chapter-head">
                      <span className="chapter-label">{chapter.label}</span>
                      <span className="chapter-count">{chapter.events.length} 条</span>
                    </div>
                    <div className="chapter-rule" />
                    {chapter.events.map((event) => (
                      <Entry
                        key={event.id}
                        event={event}
                        finding={event.findingId ? findingsById.get(event.findingId) : undefined}
                        onSelectFinding={onSelectFinding}
                        onSelectEvent={onSelectEvent}
                      />
                    ))}
                  </div>
                ))}
                <div className="story-end">
                  <span />
                  <em>窗口末尾 · {visibleEvents.length} 条</em>
                  <span />
                </div>
              </div>
            )}
          </section>

          <aside className="aside">
            <FrontierRail
              frontier={frontier}
              counts={overview.counts}
              goalAchieved={overview.goal.status === "achieved"}
              onSelectAssignment={onSelectAssignment}
              onSelectFinding={onSelectFinding}
            />
            <section className="aside-block">
              <header className="aside-head">
                <h3>最近证据</h3>
                <span className="aside-count">窗口内 {recentEvidence.length}</span>
              </header>
              <RecentEvidence events={recentEvidence} onSelectEvent={onSelectEvent} />
            </section>
          </aside>
        </div>
      </div>
    </div>
  );
}
