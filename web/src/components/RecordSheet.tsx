import { ArrowRight, Fingerprint, Link2, Quote, Terminal, UserRound } from "lucide-react";
import type {
  TimelineAssignment, TimelineEvent, TimelineFinding, TimelineRecordDetail,
} from "../types";
import {
  assignmentFlowMeta, assignmentPhase, assignmentRole, assignmentStatus, eventKind, factData, factKind,
  factRef, findingDetail, findingHeadline, findingKind, findingStatus, fullTime, shortTime, stripUnverifiedPrefix, truncate,
} from "../lib/format";
import SubtimelinePanel, { type SubtimelineView } from "./SubtimelinePanel";
import { Btn, KV, Mono, Pill, Sheet, Skeleton } from "./ui";

export type Selection =
  | { type: "finding"; id: string }
  | { type: "event"; id: string }
  | { type: "assignment"; id: string };

type Props = {
  selection: Selection | null;
  detail: TimelineRecordDetail | null;
  loading: boolean;
  error: string;
  subtimeline: SubtimelineView | null;
  onClose: () => void;
  onOpen: (type: "event" | "finding" | "assignment", id: string) => void;
  onRetry: () => void;
};

function EventLinks({
  events, onOpen, empty,
}: {
  events: TimelineEvent[];
  onOpen: (type: "event" | "finding" | "assignment", id: string) => void;
  empty: string;
}) {
  if (events.length === 0) return <p className="sheet-muted">{empty}</p>;
  return (
    <ul className="sheet-links">
      {events.map((event) => (
        <li key={event.id}>
          <button onClick={() => onOpen("event", event.id)}>
            <Fingerprint size={12} aria-hidden />
            <span>{truncate(event.summary || event.target || event.body || "证据事件", 70)}</span>
            <em>{shortTime(event.ts)}</em>
            <ArrowRight size={12} aria-hidden />
          </button>
        </li>
      ))}
    </ul>
  );
}

function FindingLink({
  finding, onOpen,
}: { finding: TimelineFinding; onOpen: (type: "event" | "finding" | "assignment", id: string) => void }) {
  const kind = findingKind(finding.kind);
  return (
    <ul className="sheet-links">
      <li>
        <button onClick={() => onOpen("finding", finding.id)}>
          <span className={`kind-dot kind-${kind.tone}`} aria-hidden />
          <span>{truncate(findingHeadline(finding), 70)}</span>
          <em>{shortTime(finding.ts)}</em>
          <ArrowRight size={12} aria-hidden />
        </button>
      </li>
    </ul>
  );
}

function EventBody({
  detail, onOpen,
}: {
  detail: TimelineRecordDetail;
  onOpen: (type: "event" | "finding" | "assignment", id: string) => void;
}) {
  const event = detail.event!;
  const finding = detail.finding;
  const evidence = detail.evidence ?? [];
  const related = detail.related ?? [];
  const sourceAssignment = detail.sourceAssignment;
  const truncatedEvidence = detail.bounds?.evidenceTruncated;

  return (
    <>
      <dl className="sheet-kv">
        <KV label="时间">{fullTime(event.ts)}</KV>
        <KV label="Actor"><span className="kv-actor"><UserRound size={12} />{event.actor || "kernel"}</span></KV>
        <KV label="事件类型">{eventKind(event.kind).label}<span className="kv-note"> {event.kind}</span></KV>
        {event.target ? <KV label="对象">{event.target}</KV> : null}
        <KV label="事件 ID"><Mono title={event.id}>{event.id}</Mono></KV>
        {event.hash ? <KV label="链哈希"><Mono title={event.hash}>{event.hash}</Mono></KV> : null}
      </dl>

      {event.body ? (
        <section className="sheet-section">
          <h3>正文</h3>
          <p className="sheet-prose">{event.body}</p>
        </section>
      ) : (
        <p className="sheet-muted">这条事件只有摘要，没有正文。</p>
      )}

      <section className="sheet-section">
        <h3>引用的证据 · {event.evidenceIds?.length ?? 0}</h3>
        <EventLinks
          events={evidence}
          onOpen={onOpen}
          empty={event.evidenceIds?.length ? "引用的证据不在当前 run 或已被移出窗口。" : "这条事件没有引用证据。"}
        />
        {truncatedEvidence ? <p className="sheet-muted">证据链接超过展示上限，只列前 {detail.bounds?.linkLimit ?? 20} 条。</p> : null}
      </section>

      <section className="sheet-section">
        <h3>以它为证据的事件</h3>
        <EventLinks
          events={related}
          onOpen={onOpen}
          empty="还没有其他事件引用这条证据。"
        />
        {detail.bounds?.relatedCapped ? <p className="sheet-muted">反向引用超过 {detail.bounds.linkLimit ?? 20} 条，只显示最近的一页。</p> : null}
      </section>

      {finding ? (
        <section className="sheet-section">
          <h3>关联记录</h3>
          <button className="sheet-record-link" onClick={() => onOpen("finding", finding.id)}>
            <span className={`kind-tag kind-${findingKind(finding.kind).tone}`}>{findingKind(finding.kind).label}</span>
            <span>{truncate(findingHeadline(finding), 60)}</span>
            <Link2 size={12} aria-hidden />
          </button>
        </section>
      ) : null}

      {sourceAssignment ? (
        <section className="sheet-section">
          <h3>同 assignment 的事件</h3>
          <EventLinks
            events={detail.assignmentEvents ?? []}
            onOpen={onOpen}
            empty="这个 assignment 还没有可归属的事件。"
          />
        </section>
      ) : null}

      {sourceAssignment ? (
        <section className="sheet-section">
          <h3>来源 assignment · 工具控制台</h3>
          <button className="sheet-record-link" onClick={() => onOpen("assignment", sourceAssignment.id)}>
            <Terminal size={13} aria-hidden />
            <span>{truncate(sourceAssignment.objective, 60)}</span>
            <ArrowRight size={12} aria-hidden />
          </button>
        </section>
      ) : null}
    </>
  );
}

function FindingBody({
  detail, onOpen,
}: {
  detail: TimelineRecordDetail;
  onOpen: (type: "event" | "finding" | "assignment", id: string) => void;
}) {
  const finding = detail.finding!;
  const provenance = detail.provenance ?? [];
  const evidence = detail.evidence ?? [];
  const dependents = detail.dependents ?? [];
  const sourceAssignment = detail.sourceAssignment;
  const fact = factKind(finding.factKind, finding.kind);
  const data = factData(finding.data);
  const long = findingDetail(finding);
  const summary = finding.unverified
    ? stripUnverifiedPrefix(finding.summary ?? "")
    : (finding.summary ?? "").trim();
  const hasOwnTitle = Boolean(summary && (finding.title ?? "").trim());

  return (
    <>
      <dl className="sheet-kv">
        <KV label="写入者"><span className="kv-actor"><UserRound size={12} />{finding.actor || "kernel"}</span></KV>
        <KV label="写入时间">{fullTime(finding.ts)}</KV>
        <KV label="状态">{findingStatus(finding.status).label}</KV>
        {finding.unverified ? <KV label="验证"><span className="tag-unverified">未验证</span></KV> : null}
        {fact ? <KV label="事实类型"><span className={`kind-tag kind-${fact.tone}`}>{fact.label}</span> <span className="kv-note">{fact.hint}</span></KV> : null}
        <KV label="作用对象">{finding.target || "—"}</KV>
        {sourceAssignment ? (
          <KV label="来源分派">
            <button className="sheet-inline-link" onClick={() => onOpen("assignment", sourceAssignment.id)}>
              {truncate(sourceAssignment.objective, 46)}
              <ArrowRight size={11} aria-hidden />
            </button>
          </KV>
        ) : finding.sourceAssignmentId ? (
          <KV label="来源分派"><Mono title={finding.sourceAssignmentId}>{factRef(finding.sourceAssignmentId)}</Mono> <span className="kv-note">不在当前 run</span></KV>
        ) : null}
        <KV label="证据">{finding.evidenceIds?.length ?? 0} 条</KV>
        <KV label="记录 ID"><Mono title={finding.id}>{finding.id}</Mono></KV>
      </dl>

      {summary ? (
        <section className="sheet-section">
          <h3>一句话结论</h3>
          <p className="sheet-prose">{summary}</p>
        </section>
      ) : null}

      {hasOwnTitle ? (
        <section className="sheet-section">
          <h3>标签</h3>
          <p className="sheet-prose">{finding.title}</p>
        </section>
      ) : null}

      {data.length > 0 ? (
        <section className="sheet-section">
          <h3>事实数据</h3>
          <ul className="sheet-data">
            {data.map(([key, value]) => (
              <li key={key}>
                <b>{key}</b>
                <span>{value}</span>
              </li>
            ))}
          </ul>
        </section>
      ) : null}

      <section className="sheet-section">
        <h3>详情</h3>
        {long ? <p className="sheet-prose">{long}</p> : <p className="sheet-muted">这条记录只写了结论，没有更长的证据正文。</p>}
      </section>

      <section className="sheet-section">
        <h3>证据链</h3>
        <EventLinks
          events={evidence}
          onOpen={onOpen}
          empty={finding.evidenceIds?.length ? "引用的证据不在当前 run 或已被移出窗口。" : "这条记录没有引用证据，因此它只是一个线索级别的主张。"}
        />
      </section>

      {dependents.length > 0 ? (
        <section className="sheet-section">
          <h3>以这条事实为前提的分派</h3>
          <ul className="sheet-links">
            {dependents.map((assignment) => {
              const status = assignmentStatus(assignment.status);
              return (
                <li key={assignment.id}>
                  <button onClick={() => onOpen("assignment", assignment.id)}>
                    <Pill tone={status.tone}>{status.label}</Pill>
                    <span>{truncate(assignment.objective, 56)}</span>
                    <em>{factRef(assignment.id)}</em>
                    <ArrowRight size={12} aria-hidden />
                  </button>
                </li>
              );
            })}
          </ul>
        </section>
      ) : null}

      {provenance.length > 0 ? (
        <section className="sheet-section">
          <h3>写入它的时间线事件</h3>
          <EventLinks events={provenance} onOpen={onOpen} empty="" />
        </section>
      ) : null}

      {sourceAssignment ? (
        <section className="sheet-section">
          <h3>同 assignment 的事件</h3>
          <EventLinks
            events={detail.assignmentEvents ?? []}
            onOpen={onOpen}
            empty="这个 assignment 还没有可归属的事件。"
          />
        </section>
      ) : null}

      {sourceAssignment ? (
        <section className="sheet-section">
          <h3>工具控制台 · subtimeline</h3>
          <p className="sheet-muted">
            这是产出该事实的 assignment 的独立工具记录。它不进入主时间线，也不会自动注入 planner 上下文。
          </p>
          <button className="sheet-record-link" onClick={() => onOpen("assignment", sourceAssignment.id)}>
            <Terminal size={13} aria-hidden />
            <span>打开 {truncate(sourceAssignment.objective, 52)} 的工具控制台</span>
            <em className="kv-note">{detail.subtimeline ? `${detail.subtimeline.total} 条` : ""}</em>
            <ArrowRight size={12} aria-hidden />
          </button>
        </section>
      ) : null}
    </>
  );
}

function AssignmentBody({
  detail, subtimeline, onOpen,
}: {
  detail: TimelineRecordDetail;
  subtimeline: SubtimelineView | null;
  onOpen: (type: "event" | "finding" | "assignment", id: string) => void;
}) {
  const assignment = detail.assignment!;
  const role = assignmentRole(assignment.role);
  const status = assignmentStatus(assignment.status);
  const phase = assignmentPhase(assignment.phase);
  const from = detail.fromFindingsData ?? [];
  const to = detail.toFindingData;
  const flowMeta = assignmentFlowMeta(assignment);

  return (
    <>
      <dl className="sheet-kv">
        <KV label="状态"><span className={`record-status status-${status.tone}`}>{status.label}</span></KV>
        <KV label="角色">
          {role
            ? <span className={`kind-tag kind-${role.tone}`}>{role.label}</span>
            : <span className="kv-note">未声明角色，按默认通用 worker 执行</span>}
        </KV>
        <KV label="阶段">{phase ? phase.label : "solve · 常规解题"}</KV>
        <KV label="对象">{assignment.target || "—"}</KV>
        <KV label="执行者">{assignment.worker || "未认领"}</KV>
        <KV label="认领时间">{assignment.claimedAt ? fullTime(assignment.claimedAt) : "—"}</KV>
        <KV label="创建时间">{fullTime(assignment.createdAt)}</KV>
        <KV label="更新时间">{fullTime(assignment.updatedAt)}</KV>
        <KV label="ID"><Mono title={assignment.id}>{assignment.id}</Mono></KV>
      </dl>

      <section className="sheet-section">
        <h3>事实流</h3>
        <p className="flow-summary">{flowMeta.label}</p>
        <div className="flow">
          <div className="flow-block">
            <span className="flow-label">依赖的事实 · {assignment.fromFindings?.length ?? 0}</span>
            {from.length === 0 ? (
              <p className="sheet-muted">
                {(assignment.fromFindings?.length ?? 0) === 0
                  ? "没有声明依赖 —— 这是一个起点分派，只能靠目标描述推进。"
                  : "依赖的事实不在当前 run。"}
              </p>
            ) : (
              <ul className="sheet-links">
                {from.map((finding) => {
                  const kind = findingKind(finding.kind);
                  return (
                    <li key={finding.id}>
                      <button onClick={() => onOpen("finding", finding.id)}>
                        <span className={`kind-dot kind-${kind.tone}`} aria-hidden />
                        <span>{truncate(findingHeadline(finding), 66)}</span>
                        <em>{factRef(finding.id)}</em>
                        <ArrowRight size={12} aria-hidden />
                      </button>
                    </li>
                  );
                })}
              </ul>
            )}
            {detail.bounds?.fromTruncated ? <p className="sheet-muted">依赖列表超过展示上限。</p> : null}
          </div>

          <div className="flow-arrow" aria-hidden><ArrowRight size={12} /></div>

          <div className="flow-block">
            <span className="flow-label">产出的事实</span>
            {to ? (
              <FindingLink finding={to} onOpen={onOpen} />
            ) : (
              <p className="sheet-muted">
                {assignment.status === "done"
                  ? "这次分派已完成，但没有记录产出的事实。"
                  : assignment.status === "failed"
                    ? "这次分派失败了，没有产出事实。"
                    : "还没有产出事实 —— 它仍在队列中或正在执行。"}
              </p>
            )}
          </div>
        </div>
      </section>

      <section className="sheet-section">
        <h3>工具控制台 · subtimeline</h3>
        <p className="sheet-muted">
          每个 assignment 一个独立工具台：参数/结果只保留脱敏摘要，按时间倒序显示；工具事件不会进入主时间线。
        </p>
        <SubtimelinePanel state={subtimeline} />
      </section>

      {assignment.context ? (
        <section className="sheet-section">
          <h3>上下文</h3>
          <p className="sheet-prose">{assignment.context}</p>
        </section>
      ) : null}
    </>
  );
}

function headerFor(detail: TimelineRecordDetail | null) {
  if (!detail) return null;
  if (detail.type === "finding" && detail.finding) {
    const finding = detail.finding;
    const kind = findingKind(finding.kind);
    const status = findingStatus(finding.status);
    const fact = factKind(finding.factKind, finding.kind);
    return {
      title: findingHeadline(finding),
      kicker: (
        <span className="sheet-kicker-row">
          <span className={`kind-tag kind-${kind.tone}`}>{kind.label}</span>
          <span className={`record-status status-${status.tone}`}>{status.label}</span>
          {fact ? <span className={`kind-tag kind-${fact.tone}`}>{fact.label}</span> : null}
          <em>{kind.hint}</em>
        </span>
      ),
    };
  }
  if (detail.type === "event" && detail.event) {
    const event = detail.event;
    const kind = eventKind(event.kind);
    return {
      title: event.summary || event.target || "时间线事件",
      kicker: (
        <span className="sheet-kicker-row">
          <Pill tone={kind.tone}>{kind.label}</Pill>
          <em>{event.kind}</em>
        </span>
      ),
    };
  }
  if (detail.type === "assignment" && detail.assignment) {
    const assignment = detail.assignment;
    const status = assignmentStatus(assignment.status);
    const role = assignmentRole(assignment.role);
    const phase = assignmentPhase(assignment.phase);
    return {
      title: assignment.objective,
      kicker: (
        <span className="sheet-kicker-row">
          <Pill tone={status.tone}>{status.label}</Pill>
          {role ? <span className={`kind-tag kind-${role.tone}`}>{role.label}</span> : null}
          {phase ? <Pill tone={phase.tone}>{phase.label}</Pill> : null}
          <em>{assignment.id}</em>
        </span>
      ),
    };
  }
  return null;
}

export default function RecordSheet({
  selection, detail, loading, error, subtimeline, onClose, onOpen, onRetry,
}: Props) {
  if (!selection) return null;
  const header = headerFor(detail);

  if (!detail) {
    return (
      <Sheet onClose={onClose} title={loading ? "读取记录…" : error ? "记录读取失败" : "记录"}>
        {error ? (
          <>
            <p className="field-error">{error}</p>
            <Btn size="sm" onClick={onRetry}>重试</Btn>
          </>
        ) : (
          <Skeleton lines={6} />
        )}
      </Sheet>
    );
  }

  if (!header) {
    return (
      <Sheet onClose={onClose} title="记录已不在当前 run 中">
        <p className="sheet-muted">记录可能在刷新后被删除，试试重新打开这条 run。</p>
      </Sheet>
    );
  }

  return (
    <Sheet onClose={onClose} kicker={header.kicker} title={header.title}>
      {detail.type === "event" ? (
        <EventBody detail={detail} onOpen={onOpen} />
      ) : detail.type === "finding" ? (
        <FindingBody detail={detail} onOpen={onOpen} />
      ) : detail.type === "assignment" ? (
        <AssignmentBody detail={detail} subtimeline={subtimeline} onOpen={onOpen} />
      ) : null}
    </Sheet>
  );
}
