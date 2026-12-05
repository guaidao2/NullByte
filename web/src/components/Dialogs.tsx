import { useState } from "react";
import { ArrowRight, Flag, Sparkles } from "lucide-react";
import type { RunSummary, TimelineGoal } from "../types";
import { Btn, Field, Modal } from "./ui";

export function NewRunDialog({
  onClose, onCreate,
}: {
  onClose: () => void;
  onCreate: (payload: Record<string, unknown>) => Promise<void>;
}) {
  const [objective, setObjective] = useState("");
  const [acceptance, setAcceptance] = useState("");
  const [scope, setScope] = useState("");
  const [target, setTarget] = useState("");
  const [title, setTitle] = useState("");
  const [sessionArchive, setSessionArchive] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const ready = objective.trim().length > 0 && (scope.trim().length > 0 || target.trim().length > 0);

  async function submit() {
    if (!ready) return;
    setBusy(true);
    setError("");
    try {
      const start = target.trim() || scope.trim();
      await onCreate({
        title: title.trim() || objective.trim().slice(0, 60),
        objective: objective.trim(),
        acceptance: acceptance.trim(),
        target: start,
        scope: scope.trim(),
        goalMode: true,
        sessionArchive,
      });
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
      return;
    }
    setBusy(false);
  }

  return (
    <Modal
      title="新建 Run"
      subtitle="一条 run 就是一条 append-only 时间线：一个目标、一串事件、若干 finding。"
      onClose={onClose}
      footer={(
        <>
          <Btn variant="quiet" onClick={onClose}>取消</Btn>
          <Btn variant="primary" icon={<ArrowRight size={14} />} busy={busy} disabled={!ready} onClick={() => void submit()}>
            创建并打开
          </Btn>
        </>
      )}
    >
      <Field
        label="目标"
        htmlFor="run-objective"
        hint="kernel 会围绕这个目标规划 assignment；它同时是时间线 goal 的验收依据。"
      >
        <textarea
          id="run-objective"
          className="textarea"
          rows={3}
          autoFocus
          value={objective}
          placeholder="例如：查清这份日志里到底发生了什么，并给出可复核的结论"
          onChange={(event) => setObjective(event.target.value)}
        />
      </Field>
      <Field
        label="验收条件（可选）"
        htmlFor="run-acceptance"
        hint="goal 达成/放弃时对照的判据；留空则回退到目标本身。"
      >
        <textarea
          id="run-acceptance"
          className="textarea"
          rows={2}
          value={acceptance}
          placeholder="例如：结论里给出可复核的 flag 与对应证据"
          onChange={(event) => setAcceptance(event.target.value)}
        />
      </Field>
      <Field
        label="作用域 / 起点"
        htmlFor="run-scope"
        hint="agent 从这里开始：本地目录、仓库、数据集或授权范围。它会作为时间线第一条 origin 事件写入。"
      >
        <textarea
          id="run-scope"
          className="textarea"
          rows={2}
          value={scope}
          placeholder="例如：/root/Desktop/challenge 或 https://target.example"
          onChange={(event) => setScope(event.target.value)}
        />
      </Field>
      <Field
        label="对象（可选）"
        htmlFor="run-target"
        hint="具体对象：一个系统、URL、代码仓库或数据集。留空时使用上面的作用域。"
      >
        <textarea
          id="run-target"
          className="textarea"
          rows={2}
          value={target}
          placeholder="留空则与作用域相同"
          onChange={(event) => setTarget(event.target.value)}
        />
      </Field>
      <Field label="标题" hint="可选。留空会自动截取目标的前半句。">
        <input
          className="input"
          value={title}
          placeholder="给我一个以后能一眼认出的名字"
          onChange={(event) => setTitle(event.target.value)}
        />
      </Field>
      <label className="run-archive-option">
        <input
          type="checkbox"
          checked={sessionArchive}
          onChange={(event) => setSessionArchive(event.target.checked)}
        />
        <span>
          <strong>完整会话归档（比赛 / 取证）</strong>
          <em>
            把 planner 与每个 worker 的完整模型请求/响应、tool 参数与原始输出写进服务器数据目录
            <code> data/archives/&lt;runID&gt;/</code>（worker 不可见）。默认关闭；开启后不脱敏，
            shell 完整输出另存 .raw 文件，会显著增加磁盘占用，私有消息只留在 DB 与完整导出里。
          </em>
        </span>
      </label>
      {error ? <p className="form-error">{error}</p> : null}
    </Modal>
  );
}

export function RenameRunDialog({
  run, onClose, onRename,
}: {
  run: RunSummary | null;
  onClose: () => void;
  onRename: (title: string) => Promise<void>;
}) {
  const [title, setTitle] = useState(run?.title ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    if (!title.trim()) return;
    setBusy(true);
    setError("");
    try {
      await onRename(title.trim());
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
      return;
    }
    setBusy(false);
  }

  return (
    <Modal
      title="重命名 Run"
      subtitle="只改显示标题，不改变目标、起点或时间线。"
      onClose={onClose}
      footer={(
        <>
          <Btn variant="quiet" onClick={onClose}>取消</Btn>
          <Btn variant="primary" busy={busy} disabled={!title.trim()} onClick={() => void submit()}>
            保存
          </Btn>
        </>
      )}
    >
      <Field label="标题" htmlFor="run-rename-title">
        <input
          id="run-rename-title"
          className="input"
          autoFocus
          value={title}
          onChange={(event) => setTitle(event.target.value)}
        />
      </Field>
      {error ? <p className="form-error">{error}</p> : null}
    </Modal>
  );
}

export function ReopenDialog({
  goal, onClose, onReopen,
}: {
  goal: TimelineGoal;
  onClose: () => void;
  onReopen: (reason: string) => Promise<void>;
}) {
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    if (!reason.trim()) return;
    setBusy(true);
    setError("");
    try {
      await onReopen(reason.trim());
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
      setBusy(false);
      return;
    }
    setBusy(false);
  }

  return (
    <Modal
      title="重开目标"
      subtitle="重开不是撤销：它会在时间线上追加一条纠错记录，并把目标退回进行中。"
      onClose={onClose}
      footer={(
        <>
          <Btn variant="quiet" onClick={onClose}>取消</Btn>
          <Btn variant="danger" icon={<Flag size={14} />} busy={busy} disabled={!reason.trim()} onClick={() => void submit()}>
            确认重开
          </Btn>
        </>
      )}
    >
      <div className="reopen-goal">
        <span className="reopen-label">当前目标</span>
        <p>{goal.description}</p>
        {goal.acceptance ? <em>验收：{goal.acceptance}</em> : null}
      </div>
      <Field label="纠错理由" hint="这条理由会作为 correction finding 永久留在时间线上，人和 kernel 都会读到它。">
        <textarea
          className="textarea"
          rows={4}
          autoFocus
          value={reason}
          placeholder="例如：所谓「已达成」依赖的是那条被污染的日志，重开后需要从头核对来源"
          onChange={(event) => setReason(event.target.value)}
        />
      </Field>
      {error ? <p className="form-error">{error}</p> : null}
    </Modal>
  );
}

export function ServiceHint({ text }: { text: string }) {
  return (
    <p className="service-hint">
      <Sparkles size={12} aria-hidden />
      {text}
    </p>
  );
}
