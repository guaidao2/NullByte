import { Filter, Radio, Terminal } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import type { TimelineSubEvent } from "../types";
import { Mono, Pill, Spinner } from "./ui";

export type SubtimelineView = {
  assignmentId: string;
  events: TimelineSubEvent[];
  total: number;
  retention: number;
  truncated: boolean;
  /** True while the assignment is running: the panel is tailing SSE live. */
  live: boolean;
  loading: boolean;
};

type ToolKind = "shell" | "file" | "http" | "mcp" | "other";

/** Coarse tool class for the console filter. Sub-events do not carry a kind. */
export function toolKind(tool: string): ToolKind {
  const name = (tool || "").toLowerCase();
  if (name.startsWith("mcp__") || name.startsWith("mcp_")) return "mcp";
  if (name.includes("shell") || name === "bash" || name === "cmd" || name.includes("run_shell")) return "shell";
  if (name.includes("http") || name.includes("curl") || name.includes("request") || name.includes("fetch")) return "http";
  if (/(read|write|edit|list|grep|file|dir)/.test(name)) return "file";
  return "other";
}

const kindLabels: Record<ToolKind, string> = {
  shell: "shell",
  file: "file",
  http: "http",
  mcp: "mcp",
  other: "other",
};

/** Display order is newest first; the API returns chronological order. */
export default function SubtimelinePanel({ state }: { state: SubtimelineView | null }) {
  const [tool, setTool] = useState("all");
  const [exit, setExit] = useState<"all" | "ok" | "fail" | "none">("all");
  const [kind, setKind] = useState<"all" | ToolKind>("all");

  const assignmentId = state?.assignmentId ?? "";

  useEffect(() => {
    setTool("all");
    setExit("all");
    setKind("all");
  }, [assignmentId]);

  const tools = useMemo(() => {
    const set = new Set<string>();
    for (const event of state?.events ?? []) if (event.tool) set.add(event.tool);
    return [...set].sort();
  }, [state?.events]);

  const rows = useMemo(() => {
    const filtered = (state?.events ?? []).filter((event) => {
      if (tool !== "all" && event.tool !== tool) return false;
      if (kind !== "all" && toolKind(event.tool) !== kind) return false;
      if (exit === "ok" && (!event.hasExit || event.exitCode !== 0)) return false;
      if (exit === "fail" && (!event.hasExit || event.exitCode === 0)) return false;
      if (exit === "none" && event.hasExit) return false;
      return true;
    });
    // The API returns chronological order; reversing is the reliable
    // newest-first view even when several tool calls share a timestamp.
    return filtered.slice().reverse();
  }, [state?.events, tool, exit, kind]);

  if (!state) {
    return <p className="sheet-muted">正在读取工具控制台…</p>;
  }

  const unlimited = state.retention <= 0;
  const retained = !unlimited && state.total >= state.retention;

  return (
    <div className="subtimeline">
      <div className="sub-toolbar">
        <span className="sub-toolbar-title">
          <Terminal size={13} aria-hidden />
          {state.live ? <><span className="live-dot" aria-hidden />实时 tail</> : "历史记录"}
        </span>
        <span className="sub-toolbar-meta">
          {state.events.length} / {state.total} 条 · {unlimited ? "保留上限 不限（全部保留）" : `保留上限 ${state.retention} 条/assignment`}
        </span>
        {state.loading ? <Spinner label="同步" /> : null}
      </div>

      {!unlimited && state.truncated ? (
        <p className="truncation-note">
          已截断：该 assignment 只保留最近 {state.retention} 条工具记录，更早的已被保留策略删除。
        </p>
      ) : retained ? (
        <p className="truncation-note">
          已到保留上限 {state.retention} 条；继续产生工具事件时会删除最早的一条。
        </p>
      ) : null}

      <div className="sub-filters">
        <label className="console-select">
          <span><Filter size={11} aria-hidden /> 工具</span>
          <select value={tool} onChange={(event) => setTool(event.target.value)}>
            <option value="all">全部工具</option>
            {tools.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
        </label>
        <label className="console-select">
          <span>exit</span>
          <select value={exit} onChange={(event) => setExit(event.target.value as typeof exit)}>
            <option value="all">全部</option>
            <option value="ok">exit 0</option>
            <option value="fail">非 0</option>
            <option value="none">无 exit</option>
          </select>
        </label>
        <label className="console-select">
          <span>kind</span>
          <select value={kind} onChange={(event) => setKind(event.target.value as typeof kind)}>
            <option value="all">全部类型</option>
            {(Object.keys(kindLabels) as ToolKind[]).map((value) => (
              <option key={value} value={value}>{kindLabels[value]}</option>
            ))}
          </select>
        </label>
        <span className="sub-filter-count">
          <Radio size={11} aria-hidden />
          {rows.length} / {state.events.length} 条可见
        </span>
      </div>

      {state.events.length === 0 ? (
        <p className="sheet-muted">还没有工具事件。worker 运行时这里会实时追加。</p>
      ) : rows.length === 0 ? (
        <p className="sheet-muted">没有匹配当前过滤条件的工具记录。</p>
      ) : (
        <ul className="sub-list">
          {rows.map((event) => {
            const k = toolKind(event.tool);
            return (
              <li key={event.id} className="sub-event">
                <div className="sub-event-head">
                  <Mono>{event.tool || "tool"}</Mono>
                  <span className={`kind-tag kind-${k === "shell" ? "accent" : k === "http" ? "warn" : "muted"}`}>{kindLabels[k]}</span>
                  {event.hasExit ? (
                    <Pill tone={event.exitCode === 0 ? "good" : "bad"}>exit {event.exitCode}</Pill>
                  ) : null}
                  <span className="kv-note">{new Date(event.ts).toLocaleTimeString("zh-CN")}</span>
                  {typeof event.durationMs === "number" ? <span className="kv-note">{event.durationMs} ms</span> : null}
                  <span className="kv-note">out {event.stdoutBytes ?? 0}B / err {event.stderrBytes ?? 0}B</span>
                  {event.rawSha256 ? <span className="kv-note" title={event.rawSha256}><Mono>{event.rawSha256.slice(0, 12)}…</Mono></span> : null}
                </div>
                {event.argsSummary ? <p className="sub-event-text"><b>args</b>{event.argsSummary}</p> : null}
                {event.resultSummary ? <p className="sub-event-text"><b>result</b>{event.resultSummary}</p> : null}
                {event.error ? <p className="field-error">{event.error}</p> : null}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}
