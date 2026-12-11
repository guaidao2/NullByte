// Presentation helpers for the evidence-native UI.
// Everything here is pure formatting: no data fetching, no state.

/** A live run can always be canceled, even when it currently has no open
 * assignment and no worker call is busy (planner-only phase). Paused/achieved/
 * stalled runs are terminal from the UI's point of view. Unknown/loading status
 * falls back to the historical open-work/busy conditions. */
/** One operation lock for Run/Reopen/Delete/Rename/Export. Cancel has its own
 * lock so it can interrupt a running run without being blocked by busy="run". */
export function runActionsLocked(
  busy: string | null | undefined,
  deleting: boolean,
  cancelBusy = false,
): boolean {
  return (busy !== null && busy !== undefined) || deleting || cancelBusy;
}

/** Start gate for Run. `force` exists only for the continue-after-reopen path:
 * it skips the stale state lock left by `busy === "reopen"`, never the cancel
 * or delete locks. The synchronous action ref is checked by the caller. */
export function runStartLocked(
  busy: string | null | undefined,
  deleting: boolean,
  cancelBusy = false,
  force = false,
): boolean {
  if (deleting || cancelBusy) return true;
  if (busy === null || busy === undefined) return false;
  return !(force && busy === "reopen");
}

/** Cancel competes with another cancel, a delete, or a reopen (continuing a
 * reopened run is the reopen's job); a running run is exactly when the
 * operator is allowed to cancel it. */
export function cancelActionsLocked(
  busy: string | null | undefined,
  deleting: boolean,
  cancelBusy = false,
): boolean {
  return cancelBusy || busy === "cancel" || busy === "delete" || busy === "reopen" || deleting;
}

export function canCancelRun(
  status: string | undefined,
  openAssignments: number,
  busy: string | null | undefined,
  deleting = false,
  cancelBusy = false,
): boolean {
  if (cancelActionsLocked(busy, deleting, cancelBusy)) return false;
  if (status === "active") return true;
  if (status === "paused" || status === "achieved" || status === "stalled") return false;
  return openAssignments > 0;
}

export function shortTime(value: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" });
}

export function clockTime(value: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

export function dateTime(value: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit",
  });
}

export function fullTime(value: string): string {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit",
  });
}

/** "刚刚" / "12 秒前" / "3 分钟前" / "2 小时前" / "3 天前" */
export function relativeTime(value: string, now = Date.now()): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  const delta = Math.max(0, now - date.getTime()) / 1000;
  if (delta < 5) return "刚刚";
  if (delta < 60) return `${Math.floor(delta)} 秒前`;
  if (delta < 3600) return `${Math.floor(delta / 60)} 分钟前`;
  if (delta < 86400) return `${Math.floor(delta / 3600)} 小时前`;
  if (delta < 86400 * 30) return `${Math.floor(delta / 86400)} 天前`;
  return dateTime(value);
}

/** Day bucket key (local), used to group the chronology into chapters. */
export function dayKey(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "unknown";
  return `${date.getFullYear()}-${date.getMonth() + 1}-${date.getDate()}`;
}

export function dayLabel(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "未知日期";
  const today = new Date();
  const same = (a: Date, b: Date) =>
    a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate();
  if (same(date, today)) return "今天";
  const yesterday = new Date(today.getTime() - 86400_000);
  if (same(date, yesterday)) return "昨天";
  return date.toLocaleDateString("zh-CN", { month: "long", day: "numeric", weekday: "short" });
}

export function truncate(value: string, n = 120): string {
  const text = (value ?? "").trim();
  if (text.length <= n) return text;
  return text.slice(0, n) + "…";
}

export function pretty(value: unknown): string {
  if (value === null || value === undefined) return "";
  if (typeof value === "string") {
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

export function shortHash(value?: string): string {
  const text = (value ?? "").trim();
  if (!text) return "";
  return text.length <= 12 ? text : `${text.slice(0, 8)}…${text.slice(-4)}`;
}

export function plural(count: number, unit: string): string {
  return `${count} ${unit}`;
}

// ---------------------------------------------------------------- vocabulary

export type Tone = "good" | "warn" | "bad" | "muted" | "accent";

/** Goal state: the backend keeps status open|achieved and records reopenedAt. */
export function goalState(goal: { status: string; reopenedAt?: string } | null | undefined): "achieved" | "reopened" | "open" {
  if (!goal) return "open";
  if (goal.status === "achieved") return "achieved";
  if (goal.reopenedAt) return "reopened";
  return "open";
}

export const goalStateMeta: Record<"achieved" | "reopened" | "open", { label: string; tone: Tone; note: string }> = {
  achieved: { label: "已达成", tone: "good", note: "验收条件已被证据满足" },
  reopened: { label: "已重开", tone: "bad", note: "曾判定达成，被人工纠错后重开" },
  open: { label: "进行中", tone: "warn", note: "等待更多证据推进验收" },
};

export const findingKindMeta: Record<string, { label: string; tone: Tone; hint: string }> = {
  result: { label: "RESULT", tone: "bad", hint: "可复现、可验证的结果" },
  asset: { label: "ASSET", tone: "accent", hint: "产物 / 资产" },
  lead: { label: "LEAD", tone: "warn", hint: "待验证的线索" },
  negative: { label: "NEGATIVE", tone: "muted", hint: "验证后排除的方向" },
  correction: { label: "CORRECTION", tone: "bad", hint: "对既有结论的纠错" },
  hint: { label: "HINT", tone: "accent", hint: "人工提示：只影响方向，不作为证据" },
};

export function findingKind(kind: string) {
  return findingKindMeta[kind] ?? { label: kind.toUpperCase() || "RECORD", tone: "muted" as Tone, hint: "自定义记录类型" };
}

export const findingStatusMeta: Record<string, { label: string; tone: Tone }> = {
  open: { label: "待定", tone: "warn" },
  confirmed: { label: "已确认", tone: "good" },
  rejected: { label: "已否决", tone: "muted" },
};

export function findingStatus(status: string) {
  return findingStatusMeta[status] ?? { label: status || "未知", tone: "muted" as Tone };
}

// ----------------------------------------------------------- findings & facts
// A finding carries two registers: `summary` is the one-sentence face the graph
// and the list use, `detail` is the long evidence only the drawer shows.
// Older rows only have title/body, so every reader goes through these helpers.

// After a goal is achieved, the main timeline only shows events up to and
// including the latest goal_achieved marker. Data after it stays in the backend
// and in exports; this is a display-only filter. An open/reopened goal keeps
// the full timeline, and a goal_reopened after the latest achievement wins over
// truncation. If the marker is absent (old API or a window that starts after
// it), return the input unchanged.
export function eventsUpToGoalAchieved<T extends { kind: string }>(events: T[], achieved: boolean): T[] {
  if (!achieved) return events;
  let lastGoal = -1;
  let lastReopen = -1;
  for (let i = 0; i < events.length; i++) {
    if (events[i].kind === "goal_achieved") lastGoal = i;
    else if (events[i].kind === "goal_reopened") lastReopen = i;
  }
  if (lastGoal < 0 || lastReopen > lastGoal) return events;
  return events.slice(0, lastGoal + 1);
}

export function findingHeadline(finding: { summary?: string; title?: string; body?: string; unverified?: boolean }): string {
  const clean = (value: string) => finding.unverified ? stripUnverifiedPrefix(value) : value.trim();
  const summary = clean(finding.summary ?? "");
  if (summary) return summary;
  const title = clean(finding.title ?? "");
  if (title) return title;
  const body = clean(finding.body ?? "");
  return body || "未命名记录";
}

/** The backend persists a leading marker on unverified text. The badge carries
 * that meaning in the UI, so strip the literal prefix to avoid double display. */
export function stripUnverifiedPrefix(text: string): string {
  return text.replace(/^\[unverified\]\s*/i, "").trim();
}

/** True only when the record really has a summary separate from its title. */
export function hasHeadline(finding: { summary?: string; title?: string }): boolean {
  return Boolean((finding.summary ?? "").trim() && (finding.title ?? "").trim());
}

export function findingDetail(finding: { detail?: string; body?: string; unverified?: boolean }): string {
  const clean = (value: string) => finding.unverified ? stripUnverifiedPrefix(value) : value.trim();
  const detail = clean(finding.detail ?? "");
  if (detail) return detail;
  return clean(finding.body ?? "");
}

export const factKindMeta: Record<string, { label: string; tone: Tone; hint: string }> = {
  host: { label: "host", tone: "accent", hint: "主机 / 域名" },
  service: { label: "service", tone: "accent", hint: "服务 / 端口" },
  cred: { label: "cred", tone: "warn", hint: "凭据" },
  vuln: { label: "vuln", tone: "bad", hint: "可复现缺陷" },
  loot: { label: "loot", tone: "good", hint: "从目标上拿到的数据" },
  flag: { label: "flag", tone: "good", hint: "目标 flag" },
  observation: { label: "observation", tone: "muted", hint: "观察到的现象" },
  negative: { label: "negative", tone: "muted", hint: "已排除的方向" },
};

export function factKind(value?: string, kind?: string): { label: string; tone: Tone; hint: string } | null {
  const name = (value ?? "").trim();
  // Migrated rows carry fact_kind = kind; showing both chips just repeats the
  // same word and pretends the fact has a richer type than it does.
  if (!name || name === (kind ?? "").trim()) return null;
  return factKindMeta[name] ?? { label: name, tone: "muted", hint: "自定义事实类型" };
}

/** Sorted, non-empty key/value pairs of a fact's `data` object. */
export function factData(data?: Record<string, string> | null): [string, string][] {
  if (!data) return [];
  return Object.entries(data)
    .map(([key, value]) => [key, String(value ?? "").trim()] as [string, string])
    .filter(([key, value]) => key.trim() !== "" && value !== "")
    .sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
}

export const assignmentRoleMeta: Record<string, { label: string; tone: Tone }> = {
  solver: { label: "solver", tone: "muted" },
  scout: { label: "scout", tone: "accent" },
  verifier: { label: "verifier", tone: "good" },
};

export function assignmentRole(role?: string): { label: string; tone: Tone } | null {
  const value = (role ?? "").trim();
  if (!value) return null;
  return assignmentRoleMeta[value] ?? { label: value, tone: "muted" };
}

/** "2 个依赖 → 已产出" / "无依赖 → 未产出", used in the assignment queue. */
export function assignmentFlowMeta(assignment: { fromFindings?: string[]; toFinding?: string }): {
  from: number;
  to: boolean;
  label: string;
} {
  const from = assignment.fromFindings?.length ?? 0;
  const to = Boolean((assignment.toFinding ?? "").trim());
  const left = from === 0 ? "无依赖" : `${from} 依赖`;
  return { from, to, label: `${left} → ${to ? "已产出" : "未产出"}` };
}

/** Short, stable reference for a fact / assignment id inside dense rows. The
 * ids are UUID-ish, so the prefix is constant; the suffix is what differs. */
export function factRef(id?: string): string {
  const text = (id ?? "").trim();
  if (!text) return "";
  return text.length <= 10 ? text : `…${text.slice(-6)}`;
}

/** Lowercased haystack so search can reach summary, detail and fact data. */
export function findingSearchText(finding: {
  title?: string; summary?: string; detail?: string; body?: string; factKind?: string;
  data?: Record<string, string>; target?: string; actor?: string; id?: string;
  status?: string; kind?: string;
}): string {
  const data = factData(finding.data).map(([key, value]) => `${key} ${value}`).join(" ");
  return [
    finding.title, finding.summary, finding.detail, finding.body, finding.factKind, data,
    finding.target, finding.actor, finding.id, finding.status, finding.kind,
  ]
    .filter(Boolean)
    .join(" ")
    .toLowerCase();
}

export const assignmentStatusMeta: Record<string, { label: string; tone: Tone }> = {
  pending: { label: "排队", tone: "muted" },
  running: { label: "执行中", tone: "accent" },
  done: { label: "已完成", tone: "good" },
  failed: { label: "失败", tone: "bad" },
};

export function assignmentStatus(status: string) {
  return assignmentStatusMeta[status] ?? { label: status || "未知", tone: "muted" as Tone };
}

/** Only non-default phases deserve a badge; ordinary solve work stays clean. */
export function assignmentPhase(phase?: string): { label: string; tone: Tone } | null {
  if (!phase || phase === "solve") return null;
  if (phase === "bootstrap") return { label: "bootstrap · 侦查", tone: "warn" };
  return { label: phase, tone: "muted" };
}

export const runStatusMeta: Record<string, { label: string; tone: Tone }> = {
  active: { label: "进行中", tone: "accent" },
  paused: { label: "已暂停", tone: "warn" },
  achieved: { label: "已达成", tone: "good" },
  stalled: { label: "待决定", tone: "warn" },
  blocked: { label: "被阻断", tone: "bad" },
  done: { label: "完成", tone: "good" },
};

export function runStatus(status: string) {
  return runStatusMeta[status] ?? { label: status || "未知", tone: "muted" as Tone };
}

export const eventKindMeta: Record<string, { label: string; tone: Tone }> = {
  message: { label: "消息", tone: "muted" },
  tool: { label: "工具", tone: "accent" },
  evidence: { label: "证据", tone: "good" },
  finding: { label: "Finding", tone: "warn" },
  asset: { label: "资产", tone: "accent" },
  goal: { label: "目标", tone: "muted" },
  assignment: { label: "分派", tone: "accent" },
  assignment_done: { label: "分派完成", tone: "good" },
  assignment_failed: { label: "分派失败", tone: "bad" },
  goal_achieved: { label: "目标达成", tone: "good" },
  goal_reopened: { label: "目标重开", tone: "bad" },
  run_started: { label: "起点", tone: "muted" },
  run_canceled: { label: "运行取消", tone: "bad" },
  bootstrap_seeded: { label: "侦查开始", tone: "warn" },
  bootstrap_completed: { label: "侦查完成", tone: "good" },
  bootstrap_failed: { label: "侦查失败", tone: "bad" },
  planner_noop: { label: "无需规划", tone: "muted" },
  planner_failed: { label: "规划失败", tone: "bad" },
  assignment_concluded: { label: "失败后收尾", tone: "warn" },
  assignment_released: { label: "重新排队", tone: "warn" },
  run_stalled: { label: "运行停滞", tone: "warn" },
  goal_candidate: { label: "目标候选", tone: "good" },
};

export function eventKind(kind: string) {
  return eventKindMeta[kind] ?? { label: kind || "事件", tone: "muted" as Tone };
}

/** Actors are free-form strings from the kernel: human, api-worker, worker-x, a tool name… */
export function actorMeta(actor: string): { label: string; initials: string; tone: Tone } {
  const value = (actor ?? "").trim();
  if (!value) return { label: "未知", initials: "?", tone: "muted" };
  if (value === "human") return { label: "人工", initials: "人", tone: "bad" };
  if (value.startsWith("api-worker")) return { label: value, initials: "API", tone: "accent" };
  if (value.startsWith("worker")) return { label: value, initials: "W", tone: "good" };
  return {
    label: value,
    initials: value.slice(0, 2).toUpperCase(),
    tone: "muted",
  };
}
