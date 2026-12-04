import {
  AlertTriangle, ChevronDown, ChevronRight, Crosshair, Flag, HelpCircle, KeyRound,
  Lock, Megaphone, Radio, ShieldCheck, Unlock,
} from "lucide-react";
import type { ReactNode } from "react";
import { useEffect, useRef, useState } from "react";
import { api } from "../lib/api";
import { relativeTime, truncate } from "../lib/format";
import type {
  TeamIntelKind, TeamMessageResponse, TeamMessageScope, TeamMessageView,
} from "../types";
import { EmptyState, Spinner } from "./ui";

const INTEL_FILTERS: { value: "" | TeamIntelKind; label: string }[] = [
  { value: "", label: "全部情报" },
  { value: "attack_vector", label: "攻击面" },
  { value: "patch", label: "补丁" },
  { value: "credential", label: "凭据" },
  { value: "dead_end", label: "死路" },
  { value: "flag", label: "Flag" },
  { value: "ask", label: "求助" },
];

const SCOPE_FILTERS: { value: TeamMessageScope; label: string }[] = [
  { value: "all", label: "全部" },
  { value: "broadcast", label: "广播" },
  { value: "private", label: "私聊" },
];

const INTEL_META: Record<string, { label: string; icon: ReactNode }> = {
  attack_vector: { label: "攻击面", icon: <Crosshair size={12} /> },
  patch: { label: "补丁", icon: <ShieldCheck size={12} /> },
  credential: { label: "凭据", icon: <KeyRound size={12} /> },
  dead_end: { label: "死路", icon: <AlertTriangle size={12} /> },
  flag: { label: "Flag", icon: <Flag size={12} /> },
  ask: { label: "求助", icon: <HelpCircle size={12} /> },
};

function IntelBadge({ kind }: { kind?: string }) {
  if (!kind) return null;
  const meta = INTEL_META[kind];
  return (
    <span className={`team-badge intel-${kind}`}>
      {meta?.icon}
      {meta?.label ?? kind}
    </span>
  );
}

function MessageCard({
  message, onSelectAssignment,
}: { message: TeamMessageView; onSelectAssignment: (id: string) => void }) {
  return (
    <article className={`team-msg team-msg-${message.scope} intel-${message.intelKind || "none"}`}>
      <header className="team-msg-head">
        <div className="team-msg-badges">
          <IntelBadge kind={message.intelKind} />
          <span className={`team-badge scope-${message.scope}`}>
            {message.scope === "private" ? <Lock size={11} /> : <Megaphone size={11} />}
            {message.scope === "private" ? "私聊" : "广播"}
          </span>
          {message.objectiveKind ? (
            <span className="team-badge objective">{message.objectiveKind}</span>
          ) : null}
          {message.exploitableOnPeer ? (
            <span className="team-badge peer"><Unlock size={11} />对等可复用</span>
          ) : null}
        </div>
        <time className="team-msg-time" title={message.createdAt}>{relativeTime(message.createdAt)}</time>
      </header>
      <p className="team-msg-text">{message.text}</p>
      <footer className="team-msg-foot">
        <span className="team-msg-source">
          来源 <code>{message.source || "unknown"}</code>
        </span>
        {message.assignmentId ? (
          <button className="team-assignment" onClick={() => onSelectAssignment(message.assignmentId!)}>
            分派 {truncate(message.assignmentId, 24)} <ChevronRight size={12} />
          </button>
        ) : null}
        <span className="team-msg-kind">{message.kind}</span>
        {message.recipient ? <span className="team-msg-recipient">→ {message.recipient}</span> : null}
        {message.evidenceIds?.length ? (
          <span className="team-msg-evidence">{message.evidenceIds.length} 条证据</span>
        ) : null}
      </footer>
    </article>
  );
}

/**
 * War Room is a read-only human view of the append-only team message table.
 * Private messages are collapsed by default; they are shown here for the
 * operator and are deliberately absent from the planner's war room prompt.
 */
export default function WarRoomView({
  runId, pulse, onSelectAssignment,
}: {
  runId: string;
  pulse: TeamMessageView | null;
  onSelectAssignment: (id: string) => void;
}) {
  const [scope, setScope] = useState<TeamMessageScope>("all");
  const [intel, setIntel] = useState<"" | TeamIntelKind>("");
  const [data, setData] = useState<TeamMessageResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [privateOpen, setPrivateOpen] = useState(false);
  const loadSeq = useRef(0);

  useEffect(() => {
    if (!runId) {
      setData(null);
      return;
    }
    const current = ++loadSeq.current;
    setLoading(true);
    setError("");
    void api.teamMessages(runId, { scope, kinds: intel ? [intel] : [], limit: 50 })
      .then((response) => {
        if (current === loadSeq.current) setData(response);
      })
      .catch((err) => {
        if (current === loadSeq.current) setError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (current === loadSeq.current) setLoading(false);
      });
  }, [runId, scope, intel]);

  // Live append: the API page stays bounded, so an incoming message is merged
  // at the top and the oldest row falls off once the limit is reached.
  useEffect(() => {
    if (!pulse || !runId) return;
    if (scope !== "all" && pulse.scope !== scope) return;
    if (intel && pulse.intelKind !== intel) return;
    setData((previous) => {
      if (!previous) return previous;
      if (previous.messages.some((message) => message.id === pulse.id)) return previous;
      const messages = [pulse, ...previous.messages].slice(0, previous.limit);
      const total = previous.total + 1;
      return {
        ...previous,
        messages,
        returned: messages.length,
        total,
        truncated: total > messages.length,
      };
    });
  }, [pulse, runId, scope, intel]);

  const messages = data?.messages ?? [];
  const broadcasts = messages.filter((message) => message.scope === "broadcast");
  const privates = messages.filter((message) => message.scope === "private");
  const privateExpanded = scope === "private" || privateOpen;

  return (
    <div className="page">
      <div className="page-inner warroom">
      <header className="warroom-head">
        <div>
          <span className="eyebrow">WAR ROOM</span>
          <h1>作战室</h1>
          <p>
            队员发布的广播与私聊。消息只是协作信号，不写 findings、不唤醒调度；
            私聊给人看，planner 的 war room 永远读不到。
          </p>
        </div>
        <div className="warroom-stat">
          <Radio size={16} />
          <strong>{data?.total ?? 0}</strong>
          <span>条消息</span>
          {data?.truncated ? <em>仅显示最新 {data.returned} 条</em> : null}
        </div>
      </header>

      <div className="warroom-filters">
        <div className="team-filter-group" role="group" aria-label="消息范围">
          {SCOPE_FILTERS.map((item) => (
            <button
              key={item.value}
              className={`team-filter ${scope === item.value ? "is-active" : ""}`}
              onClick={() => setScope(item.value)}
            >
              {item.value === "private" ? <Lock size={12} /> : null}
              {item.label}
            </button>
          ))}
        </div>
        <div className="team-filter-group" role="group" aria-label="情报类型">
          {INTEL_FILTERS.map((item) => (
            <button
              key={item.value || "all"}
              className={`team-filter ${intel === item.value ? "is-active" : ""}`}
              onClick={() => setIntel(item.value)}
            >
              {item.label}
            </button>
          ))}
        </div>
      </div>

      {scope === "private" ? (
        <p className="warroom-private-note">
          <Lock size={13} /> 私聊只投递给指定 worker，且不会进入 planner / 主时间线；这里仅供人工查看。
        </p>
      ) : null}

      {error ? <p className="warroom-error">{error}</p> : null}
      {loading && !data ? <Spinner label="读取作战室…" /> : null}

      {!loading && !error && messages.length === 0 ? (
        <EmptyState
          icon={<Radio size={22} />}
          title="作战室还没有消息"
          hint="worker 通过 team_post 发布凭据、桥、死路或攻击情报后会出现在这里。"
        />
      ) : null}

      {scope !== "private" ? (
        <section className="warroom-list">
          {broadcasts.map((message) => (
            <MessageCard key={message.id} message={message} onSelectAssignment={onSelectAssignment} />
          ))}
          {broadcasts.length === 0 && messages.length > 0 ? (
            <p className="warroom-hint">当前没有广播消息。</p>
          ) : null}
        </section>
      ) : null}

      {scope === "all" && privates.length > 0 ? (
        <section className="warroom-private">
          <button className="warroom-private-toggle" onClick={() => setPrivateOpen((open) => !open)}>
            {privateOpen ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
            <Lock size={13} />
            私聊 {privates.length} 条
            <span>{privateOpen ? "收起" : "展开（不进 planner）"}</span>
          </button>
          {privateExpanded ? (
            <div className="warroom-list">
              {privates.map((message) => (
                <MessageCard key={message.id} message={message} onSelectAssignment={onSelectAssignment} />
              ))}
            </div>
          ) : null}
        </section>
      ) : null}

      {scope === "private" ? (
        <section className="warroom-list">
          {privates.map((message) => (
            <MessageCard key={message.id} message={message} onSelectAssignment={onSelectAssignment} />
          ))}
        </section>
      ) : null}
      </div>
    </div>
  );
}
