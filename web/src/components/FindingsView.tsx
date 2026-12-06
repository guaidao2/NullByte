import { ArrowUpRight, FileSearch, Link2, Search, SlidersHorizontal } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import type { TimelineFinding, TimelineOverview } from "../types";
import {
  factData, factKind, findingDetail, findingHeadline, findingKind, findingStatus,
  hasHeadline, relativeTime, shortTime, truncate,
} from "../lib/format";
import { api } from "../lib/api";
import { Btn, EmptyState, Mono, Skeleton, Spinner } from "./ui";

type Props = {
  runId: string | null;
  overview: TimelineOverview | null;
  onSelect: (finding: TimelineFinding) => void;
  onBack: () => void;
};

const kindOrder = ["result", "asset", "lead", "negative", "correction", "hint"];

// Findings are listed through the bounded search endpoint, not by loading the
// whole timeline: one capped page, an explicit truncation note, and exact
// totals in the header.
export default function FindingsView({ runId, overview, onSelect, onBack }: Props) {
  const [kind, setKind] = useState<string>("all");
  const [status, setStatus] = useState<string>("all");
  const [sort, setSort] = useState<"newest" | "oldest" | "evidence">("newest");
  const [query, setQuery] = useState("");
  const [findings, setFindings] = useState<TimelineFinding[]>([]);
  const [total, setTotal] = useState(0);
  const [truncated, setTruncated] = useState(false);
  const [searching, setSearching] = useState(false);
  const [error, setError] = useState("");
  const seq = useRef(0);

  useEffect(() => {
    if (!runId) return;
    const current = ++seq.current;
    const timer = window.setTimeout(() => {
      setSearching(true);
      setError("");
      void api.search(runId, {
        type: "finding",
        q: query,
        kind: kind === "all" ? "" : kind,
        status: status === "all" ? "" : status,
        limit: 100,
      }).then((result) => {
        if (current !== seq.current) return;
        setFindings(
          result.items
            .filter((item) => item.type === "finding" && item.finding)
            .map((item) => item.finding!),
        );
        setTotal(result.totals.findings);
        setTruncated(result.truncated);
      }).catch((err) => {
        if (current === seq.current) setError(err instanceof Error ? err.message : String(err));
      }).finally(() => {
        if (current === seq.current) setSearching(false);
      });
    }, 240);
    return () => window.clearTimeout(timer);
  }, [runId, query, kind, status]);

  const kindCounts = overview?.counts.findingsByKind ?? {};
  const statusCounts = overview?.counts.findingsByStatus ?? {};
  const totalFindings = overview?.counts.findings ?? 0;

  const rows = useMemo(() => {
    return findings.slice().sort((a, b) => {
      if (sort === "evidence") return (b.evidenceIds?.length ?? 0) - (a.evidenceIds?.length ?? 0);
      if (sort === "oldest") return a.ts < b.ts ? -1 : 1;
      return a.ts < b.ts ? 1 : -1;
    });
  }, [findings, sort]);

  const usedKinds = kindOrder
    .filter((value) => (kindCounts[value] ?? 0) > 0)
    .concat(Object.keys(kindCounts).filter((value) => !kindOrder.includes(value)));

  const latestTs = useMemo(
    () => findings.reduce((max, finding) => (finding.ts > max ? finding.ts : max), ""),
    [findings],
  );

  const filtersActive = kind !== "all" || status !== "all" || query.trim() !== "";
  const clearFilters = () => { setKind("all"); setStatus("all"); setQuery(""); };

  if (!runId || !overview) {
    return (
      <div className="page">
        <div className="page-inner">
          <EmptyState
            title="还没有选择 run"
            hint="Findings 属于某一条时间线，先在左侧选一个 run。"
            action={<Btn onClick={onBack}>回到时间线</Btn>}
          />
        </div>
      </div>
    );
  }

  return (
    <div className="page">
      <div className="page-inner">
        <header className="records-head">
          <div>
            <div className="eyebrow-row">
              <span className="eyebrow">RECORDS</span>
              <Mono title={overview.goal.id}>{overview.goal.id.slice(0, 12)}</Mono>
            </div>
            <h1>Findings</h1>
            <p className="records-lede">
              Finding 是时间线上的结构化中间产物 —— 缺陷、资产、线索、被排除的方向、以及对既有结论的纠错。
              这里只显示有界的一页（最多 100 条）；超出时用筛选或搜索收窄，而不是把全量记录塞进页面。
            </p>
          </div>
          <div className="records-summary">
            {kindOrder.map((value) => {
              const meta = findingKind(value);
              return (
                <div key={value} className="summary-cell">
                  <span className={`kind-tag kind-${meta.tone}`}>{meta.label}</span>
                  <strong>{kindCounts[value] ?? 0}</strong>
                </div>
              );
            })}
          </div>
        </header>

        <div className="records-toolbar">
          <div className="filter-row" role="group" aria-label="按记录类型筛选">
            <button
              className={`chip ${kind === "all" ? "is-on" : ""}`}
              aria-pressed={kind === "all"}
              onClick={() => setKind("all")}
            >
              全部类型 <em>{totalFindings}</em>
            </button>
            {usedKinds.map((value) => {
              const meta = findingKind(value);
              return (
                <button
                  key={value}
                  className={`chip ${kind === value ? "is-on" : ""}`}
                  aria-pressed={kind === value}
                  onClick={() => setKind(value)}
                >
                  {meta.label} <em>{kindCounts[value]}</em>
                </button>
              );
            })}
          </div>
          <div className="records-tools">
            <div className="filter-row filter-row-status" role="group" aria-label="按记录状态筛选">
              {[
                { id: "all", label: "全部状态" },
                { id: "open", label: "待定" },
                { id: "confirmed", label: "已确认" },
                { id: "rejected", label: "已否决" },
              ].map((item) => (
                <button
                  key={item.id}
                  className={`chip chip-ghost ${status === item.id ? "is-on" : ""}`}
                  aria-pressed={status === item.id}
                  onClick={() => setStatus(item.id)}
                >
                  {item.label}
                  {item.id !== "all" && statusCounts[item.id]
                    ? <em>{statusCounts[item.id]}</em>
                    : null}
                </button>
              ))}
            </div>
            <label className="search-field">
              <Search size={13} aria-hidden />
              <input
                value={query}
                onChange={(event) => setQuery(event.target.value)}
                placeholder="搜索结论、标签、事实、对象…"
                aria-label="搜索 findings"
              />
            </label>
            <label className="sort-field">
              <SlidersHorizontal size={13} aria-hidden />
              <select value={sort} onChange={(event) => setSort(event.target.value as typeof sort)} aria-label="排序 findings">
                <option value="newest">最新写入</option>
                <option value="oldest">最早写入</option>
                <option value="evidence">证据最多</option>
              </select>
            </label>
          </div>
        </div>

        {error ? <p className="field-error">{error}</p> : null}

        {searching && rows.length === 0 ? (
          <Skeleton lines={5} />
        ) : rows.length === 0 ? (
          <EmptyState
            icon={<FileSearch size={18} />}
            title={totalFindings === 0 ? "这条时间线上还没有 finding" : "没有匹配的 finding"}
            hint={totalFindings === 0
              ? "worker 每完成一次验证都会写一条记录；先点 Run 看看。"
              : "调整筛选或搜索条件。"}
            action={totalFindings === 0
              ? <Btn size="sm" onClick={onBack}>回到时间线</Btn>
              : <Btn size="sm" onClick={clearFilters}>清空筛选</Btn>}
          />
        ) : (
          <ol className="record-list">
            {rows.map((finding) => {
              const meta = findingKind(finding.kind);
              const state = findingStatus(finding.status);
              const fact = factKind(finding.factKind, finding.kind);
              const data = factData(finding.data);
              const detail = findingDetail(finding);
              return (
                <li key={finding.id}>
                  <button className="record" onClick={() => onSelect(finding)}>
                    <span className={`record-kind kind-${meta.tone}`}>{meta.label}</span>
                    <span className="record-main">
                      <strong title={findingHeadline(finding)}>{truncate(findingHeadline(finding), 120)}</strong>
                      <span className="record-chips">
                        {finding.unverified ? <span className="tag-unverified">未验证</span> : null}
                        {fact ? (
                          <span className={`kind-tag kind-${fact.tone}`} title={fact.hint}>{fact.label}</span>
                        ) : null}
                        {hasHeadline(finding) ? (
                          <span className="fact-chip" title={finding.title}>
                            <b>title</b>{truncate(finding.title, 48)}
                          </span>
                        ) : null}
                        {data.slice(0, 3).map(([key, value]) => (
                          <span key={key} className="fact-chip" title={`${key}: ${value}`}>
                            <b>{key}</b>{truncate(value, 28)}
                          </span>
                        ))}
                        {data.length > 3 ? (
                          <span className="fact-chip is-more" title={data.slice(3).map(([k, v]) => `${k}: ${v}`).join("\n")}>
                            +{data.length - 3}
                          </span>
                        ) : null}
                      </span>
                      <span className="record-sub">
                        {finding.target ? <em className="record-target">{truncate(finding.target, 56)}</em> : null}
                        {detail ? <span className="record-body">{truncate(detail, 160)}</span> : null}
                      </span>
                    </span>
                    <span className="record-side">
                      <span className={`record-status status-${state.tone}`}>{state.label}</span>
                      <span className="record-ev" title={`${finding.evidenceIds?.length ?? 0} 条证据引用`}>
                        <Link2 size={11} aria-hidden />
                        {finding.evidenceIds?.length ?? 0}
                      </span>
                      <time title={finding.ts}>{shortTime(finding.ts)}</time>
                      <span className="record-actor" title={finding.actor || "kernel"}>{finding.actor || "kernel"}</span>
                      <ArrowUpRight size={13} className="record-open" aria-hidden />
                    </span>
                  </button>
                </li>
              );
            })}
          </ol>
        )}

        <p className="records-foot" role="status">
          显示 {rows.length} / {total} 条匹配记录
          {truncated ? <> · <strong>已截断：只返回上限内最新的一页，请收窄条件</strong></> : null}
          {latestTs ? <> · 窗口内最近写入 {relativeTime(latestTs)}</> : null}
          {searching ? <> · <Spinner label="检索中" /></> : null}
          {filtersActive ? <> · <button className="link-btn" onClick={clearFilters}>清空筛选</button></> : null}
        </p>
      </div>
    </div>
  );
}
