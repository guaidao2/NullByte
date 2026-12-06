import {
  Activity, Download, Ellipsis, FileText, History, Menu, Moon, Pencil, Play, Plus, Radio, RefreshCw,
  RotateCcw, Search, Settings2, Square, Sun, Trash2, X,
} from "lucide-react";
import type { KeyboardEvent as ReactKeyboardEvent } from "react";
import { useEffect, useMemo, useRef, useState } from "react";
import type { RunSummary, TimelineFinding, TimelineGoal, TimelineOverviewCounts } from "../types";
import {
  factKind, findingHeadline, findingKind, findingSearchText, findingStatus, goalState, goalStateMeta,
  relativeTime, runStatus, truncate,
} from "../lib/format";
import { Btn, IconBtn, Pill, Spinner } from "./ui";

export type View = "timeline" | "warroom" | "findings" | "system";

export const viewLabels: Record<View, string> = {
  timeline: "时间线",
  warroom: "作战室",
  findings: "Findings",
  system: "系统",
};

// ---------------------------------------------------------------------- rail

export function Rail({
  view, runs, activeRunId, goal, counts, version, health,
  collapsed, onNavigate, onSelectRun, onNewRun, onToggleTheme, theme, onClose, onPalette,
}: {
  view: View;
  runs: RunSummary[];
  activeRunId: string | null;
  goal: TimelineGoal | null;
  counts: TimelineOverviewCounts | null;
  version?: string;
  health: "ok" | "down" | "unknown";
  collapsed: boolean;
  onNavigate: (view: View) => void;
  onSelectRun: (id: string) => void;
  onNewRun: () => void;
  onToggleTheme: () => void;
  theme: "light" | "dark";
  onClose: () => void;
  onPalette: () => void;
}) {
  return (
    <aside className={`rail ${collapsed ? "is-collapsed" : ""}`}>
      <header className="rail-head">
        <div className="brand">
          <span className="brand-mark" aria-hidden>
            <span />
            <span />
            <span />
          </span>
          <div className="brand-text">
            <strong>NullByte</strong>
            <span>evidence-native agent</span>
          </div>
        </div>
        <IconBtn label="收起侧栏" className="rail-close" onClick={onClose}><X size={15} /></IconBtn>
      </header>

      <div className="rail-actions">
        <Btn variant="primary" icon={<Plus size={15} />} onClick={onNewRun}>新建 Run</Btn>
        <IconBtn label="搜索（⌘K）" onClick={onPalette}><Search size={15} /></IconBtn>
      </div>

      <nav className="rail-nav">
        <button className={`nav-link ${view === "timeline" ? "is-active" : ""}`} onClick={() => onNavigate("timeline")}>
          <History size={15} /><span>{viewLabels.timeline}</span>
          {counts ? <em className="nav-count">{counts.events}</em> : null}
        </button>
        <button className={`nav-link ${view === "warroom" ? "is-active" : ""}`} onClick={() => onNavigate("warroom")}>
          <Radio size={15} /><span>{viewLabels.warroom}</span>
        </button>
        <button className={`nav-link ${view === "findings" ? "is-active" : ""}`} onClick={() => onNavigate("findings")}>
          <FileText size={15} /><span>{viewLabels.findings}</span>
          {counts ? <em className="nav-count">{counts.findings}</em> : null}
        </button>
        <button className={`nav-link ${view === "system" ? "is-active" : ""}`} onClick={() => onNavigate("system")}>
          <Settings2 size={15} /><span>{viewLabels.system}</span>
        </button>
      </nav>

      <div className="rail-runs">
        <div className="rail-label">
          <span>Runs</span>
          <em>{runs.length}</em>
        </div>
        <div className="run-list">
          {runs.map((run) => {
            const tone = run.running ? "accent" : runStatus(run.status).tone;
            const active = run.id === activeRunId;
            return (
              <button
                key={run.id}
                className={`run-item ${active ? "is-active" : ""}`}
                onClick={() => onSelectRun(run.id)}
                title={run.target || run.title}
              >
                <span className={`run-dot dot-${tone}`} aria-hidden />
                <span className="run-item-text">
                  <span className="run-item-title">{truncate(run.title || run.objective || run.target || run.id, 46)}</span>
                  <span className="run-item-meta">
                    {run.running ? "运行中" : runStatus(run.status).label}
                    <i>·</i>
                    {run.findings} findings
                    <i>·</i>
                    {relativeTime(run.updatedAt)}
                  </span>
                </span>
              </button>
            );
          })}
          {runs.length === 0 ? <p className="rail-empty">还没有 run。</p> : null}
        </div>
      </div>

      <footer className="rail-foot">
        <span className={`health health-${health}`}>
          <span className="health-dot" aria-hidden />
          {health === "ok" ? "NullByte online" : health === "down" ? "NullByte offline" : "连接中"}
          {version ? <em>v{version}</em> : null}
        </span>
        <IconBtn label={theme === "light" ? "切换到深色" : "切换到浅色"} onClick={onToggleTheme}>
          {theme === "light" ? <Moon size={15} /> : <Sun size={15} />}
        </IconBtn>
      </footer>
    </aside>
  );
}

// -------------------------------------------------------------------- topbar

export function TopBar({
  run, goalLabel, goalTone, running, busy, busyElsewhere, locked, cancelLocked, elapsedSeconds, onRun, onCancel, onReopen, onRefresh,
  onOpenRail, showRailButton, canReopen, canCancel, onRename, onExportTimeline, onExportFull, onDelete,
}: {
  run: RunSummary | null;
  goalLabel: string;
  goalTone: "achieved" | "reopened" | "open";
  running: boolean;
  busy: "run" | "cancel" | "reopen" | "rename" | "export" | null;
  busyElsewhere: boolean;
  locked: boolean;
  cancelLocked: boolean;
  elapsedSeconds: number;
  onRun: () => void;
  onCancel: () => void;
  onReopen: () => void;
  onRefresh: () => void;
  onOpenRail: () => void;
  showRailButton: boolean;
  canReopen: boolean;
  canCancel: boolean;
  onRename: () => void;
  onExportTimeline: () => void;
  onExportFull: () => void;
  onDelete: () => void;
}) {
  const tone = goalStateMeta[goalTone].tone;
  const [menuOpen, setMenuOpen] = useState(false);
  return (
    <header className="topbar">
      <div className="topbar-left">
        {showRailButton ? <IconBtn label="打开侧栏" onClick={onOpenRail}><Menu size={16} /></IconBtn> : null}
        <div className="topbar-heading">
          <div className="topbar-crumbs">
            <span className="topbar-title">{run ? truncate(run.title || goalLabel || run.objective || run.id, 64) : "未选择 run"}</span>
            {run ? <i>/</i> : null}
            {run ? <span className="topbar-target">{truncate(run.target || "—", 40)}</span> : null}
          </div>
          <div className="topbar-meta">
            <Pill tone={tone} dot>{goalStateMeta[goalTone].label}</Pill>
            {busy === "run" ? <Spinner label={`kernel 正在推进 · ${elapsedSeconds}s`} /> : null}
            {busyElsewhere ? <Spinner label="另一个 run 正在运行" /> : null}
            {busy !== "run" && !busyElsewhere && (run?.running || running) ? <Spinner label="kernel 正在推演" /> : null}
            {run ? <span className="topbar-stamp">更新于 {relativeTime(run.updatedAt)}</span> : null}
            {run?.model ? <code className="mono topbar-model">{run.model}</code> : null}
          </div>
        </div>
      </div>
      <div className="topbar-actions">
        <div className="run-menu">
          <IconBtn label="更多 run 操作" disabled={locked} onClick={() => setMenuOpen((value) => !value)}><Ellipsis size={15} /></IconBtn>
          {menuOpen ? (
            <div className="run-menu-panel">
              <button disabled={!run || locked} onClick={() => { setMenuOpen(false); onRename(); }}>
                <Pencil size={14} /> 重命名
              </button>
              <button disabled={!run || locked} onClick={() => { setMenuOpen(false); onExportTimeline(); }}>
                <Download size={14} /> 导出主时间线
              </button>
              <button
                disabled={!run || locked || !run.sessionArchive}
                title={run?.sessionArchive
                  ? "DB 主数据 + 原始会话 + 作战室消息（含私聊）+ 私有证据；不含其他 workspace 文件。运行中的 run 需先停止再导出完整归档"
                  : "该 run 未启用完整会话归档"}
                onClick={() => { setMenuOpen(false); onExportFull(); }}
              >
                <Download size={14} /> 导出完整会话（比赛）
              </button>
              <button className="danger" disabled={!run || locked} onClick={() => { setMenuOpen(false); onDelete(); }}>
                <Trash2 size={14} /> 删除 run
              </button>
            </div>
          ) : null}
        </div>
        <IconBtn label="刷新时间线" onClick={onRefresh}><RefreshCw size={15} /></IconBtn>
        <Btn
          icon={<Square size={13} />}
          onClick={onCancel}
          disabled={cancelLocked || !canCancel}
          title="停止当前 run，取消所有 pending / running assignment"
        >
          取消
        </Btn>
        <Btn
          variant="primary"
          icon={<Play size={14} />}
          busy={busy === "run"}
          onClick={onRun}
          disabled={locked || !run || busy !== null || busyElsewhere}
          title="让 kernel 持续运行，直到目标完成、没有可做工作或你停止"
        >
          {busy === "run" ? "推进中" : "Run"}
        </Btn>
        <Btn
          icon={<RotateCcw size={14} />}
          busy={busy === "reopen"}
          onClick={onReopen}
          disabled={locked || !canReopen}
          title={canReopen ? "对已达成的目标做一次纠错重开" : "只有已达成且未被重开的目标可以重开"}
        >
          重开
        </Btn>
      </div>
    </header>
  );
}

// ------------------------------------------------------------------- palette

type PaletteItem = {
  key: string;
  label: string;
  hint: string;
  group: string;
  run?: () => void;
  finding?: TimelineFinding;
};

export function Palette({
  runs, findings, onPickRun, onPickFinding, onClose,
}: {
  runs: RunSummary[];
  /** Bounded finding window (frontier). Full-text search lives in the chronology. */
  findings: TimelineFinding[];
  onPickRun: (id: string) => void;
  onPickFinding: (finding: TimelineFinding) => void;
  onClose: () => void;
}) {
  const [query, setQuery] = useState("");
  const [cursor, setCursor] = useState(0);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    inputRef.current?.focus();
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape") onClose();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const items = useMemo<PaletteItem[]>(() => {
    const needle = query.trim().toLowerCase();
    const match = (text: string) => !needle || text.toLowerCase().includes(needle);
    const runItems: PaletteItem[] = runs
      .filter((run) => match(`${run.title} ${run.objective} ${run.target} ${run.id}`))
      .slice(0, 6)
      .map((run) => ({
        key: `run-${run.id}`,
        label: truncate(run.title || run.objective || run.id, 56),
        hint: `${runStatus(run.status).label} · ${run.findings} findings`,
        group: "Runs",
        run: () => onPickRun(run.id),
      }));
    const findingItems: PaletteItem[] = findings
      .filter((finding) => match(findingSearchText(finding)))
      .slice(0, 8)
      .map((finding) => {
        const fact = factKind(finding.factKind, finding.kind);
        return {
          key: `finding-${finding.id}`,
          label: truncate(findingHeadline(finding), 64),
          hint: [findingKind(finding.kind).label, findingStatus(finding.status).label, fact?.label]
            .filter(Boolean)
            .join(" · "),
          group: "Findings",
          finding,
        };
      });
    return [...runItems, ...findingItems];
  }, [query, runs, findings, onPickRun, onPickFinding]);

  useEffect(() => setCursor(0), [query]);

  function activate(item: PaletteItem | undefined) {
    if (!item) return;
    if (item.run) item.run();
    if (item.finding) onPickFinding(item.finding);
    onClose();
  }

  function onKey(event: ReactKeyboardEvent<HTMLInputElement>) {
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setCursor((value) => Math.min(value + 1, items.length - 1));
    }
    if (event.key === "ArrowUp") {
      event.preventDefault();
      setCursor((value) => Math.max(value - 1, 0));
    }
    if (event.key === "Enter") {
      event.preventDefault();
      activate(items[cursor]);
    }
  }

  let lastGroup = "";
  return (
    <div className="overlay overlay-top" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose(); }}>
      <div className="palette" role="dialog" aria-modal="true" aria-label="搜索">
        <div className="palette-field">
          <Search size={15} />
          <input
            ref={inputRef}
            value={query}
            placeholder="搜索 run、finding…"
            aria-label="搜索 run 和 finding"
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={onKey}
          />
          <kbd>ESC</kbd>
        </div>
        <div className="palette-list">
          {items.map((item, index) => {
            const header = item.group !== lastGroup ? item.group : null;
            lastGroup = item.group;
            return (
              <div key={item.key}>
                {header ? <div className="palette-group">{header}</div> : null}
                <button
                  className={`palette-item ${index === cursor ? "is-cursor" : ""}`}
                  onMouseEnter={() => setCursor(index)}
                  onClick={() => activate(item)}
                >
                  <span className="palette-label">{item.label}</span>
                  <span className="palette-hint">{item.hint}</span>
                </button>
              </div>
            );
          })}
          {items.length === 0 ? <p className="palette-empty">没有匹配项。</p> : null}
        </div>
        <div className="palette-foot">
          <span><Activity size={11} /> ↑↓ 选择 · ↵ 打开</span>
          <span><Ellipsis size={11} /> 只索引当前 run 最近的 findings；完整检索在时间线页</span>
        </div>
      </div>
    </div>
  );
}
