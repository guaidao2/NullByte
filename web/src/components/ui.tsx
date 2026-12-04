import { Check, Copy, Loader2, X } from "lucide-react";
import type { ButtonHTMLAttributes, ReactNode } from "react";
import { useCallback, useEffect, useRef, useState } from "react";
import type { Tone } from "../lib/format";

// ----------------------------------------------------------------- primitives
// A very small kit. Everything visual that repeats lives here so the views stay
// readable prose about evidence rather than a pile of divs.

type BtnProps = ButtonHTMLAttributes<HTMLButtonElement> & {
  variant?: "primary" | "ghost" | "quiet" | "danger";
  size?: "sm" | "md";
  busy?: boolean;
  icon?: ReactNode;
};

export function Btn({
  variant = "ghost", size = "md", busy = false, icon, children, className = "", disabled, ...rest
}: BtnProps) {
  return (
    <button {...rest} disabled={disabled || busy} className={`btn btn-${variant} btn-${size} ${className}`.trim()}>
      {busy ? <Loader2 size={14} className="spin" aria-hidden /> : icon}
      {children}
    </button>
  );
}

export function IconBtn({
  label, children, className = "", ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { label: string; children: ReactNode }) {
  return (
    <button {...rest} className={`icon-btn ${className}`.trim()} title={label} aria-label={label}>
      {children}
    </button>
  );
}

export function Pill({ tone = "muted", children, dot = false }: { tone?: Tone; children: ReactNode; dot?: boolean }) {
  return (
    <span className={`pill pill-${tone}`}>
      {dot ? <span className="pill-dot" aria-hidden /> : null}
      {children}
    </span>
  );
}

export function Mono({ children, title }: { children: ReactNode; title?: string }) {
  return <code className="mono" title={title}>{children}</code>;
}

/** Append-only timelines are hash-chained; surfacing the digest is part of the craft. */
export function HashChip({ value }: { value?: string }) {
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = window.setTimeout(() => setCopied(false), 1400);
    return () => window.clearTimeout(timer);
  }, [copied]);
  if (!value) return null;
  const short = value.length <= 14 ? value : `${value.slice(0, 10)}…`;
  return (
    <button
      className="hash"
      title={`${value}（点击复制）`}
      onClick={() => {
        void navigator.clipboard?.writeText(value).then(
          () => setCopied(true),
          () => undefined,
        );
      }}
    >
      {copied ? <Check size={11} /> : <Copy size={11} />}
      <span>{copied ? "已复制" : short}</span>
    </button>
  );
}

export function Spinner({ label }: { label?: string }) {
  return (
    <span className="spinner">
      <Loader2 size={14} className="spin" aria-hidden />
      {label ? <span>{label}</span> : null}
    </span>
  );
}

export function EmptyState({
  title, hint, action, icon,
}: { title: string; hint?: string; action?: ReactNode; icon?: ReactNode }) {
  return (
    <div className="empty">
      {icon ? <div className="empty-icon">{icon}</div> : null}
      <p className="empty-title">{title}</p>
      {hint ? <p className="empty-hint">{hint}</p> : null}
      {action ? <div className="empty-action">{action}</div> : null}
    </div>
  );
}

export function Skeleton({ lines = 3 }: { lines?: number }) {
  return (
    <div className="skeleton" aria-hidden>
      {Array.from({ length: lines }).map((_, index) => (
        <span key={index} className="sk-line" style={{ width: `${88 - index * 12}%` }} />
      ))}
    </div>
  );
}

export function Field({
  label, hint, error, children, htmlFor,
}: { label: string; hint?: string; error?: string; children: ReactNode; htmlFor?: string }) {
  return (
    <div className="field">
      <label htmlFor={htmlFor}>{label}</label>
      {children}
      {error ? <p className="field-error">{error}</p> : hint ? <p className="field-hint">{hint}</p> : null}
    </div>
  );
}

export function Divider({ label }: { label?: string }) {
  return <div className="divider">{label ? <span>{label}</span> : null}</div>;
}

// -------------------------------------------------------------------- overlay

const focusableSelector = [
  'a[href]',
  'button:not([disabled])',
  'textarea:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  '[tabindex]:not([tabindex="-1"])',
].join(", ");

/**
 * Keeps keyboard focus inside an open dialog: focuses the first field on open,
 * wraps Tab/Shift+Tab at the edges, and restores the previous focus on close.
 * Without the wrap, Tab past the last control walks out into the page behind
 * the overlay, which looks like the whole frame grabbing focus.
 */
function useDialogFocus(ref: { current: HTMLElement | null }) {
  useEffect(() => {
    const root = ref.current;
    if (!root) return;
    const node: HTMLElement = root;
    const previous = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const focusable = () =>
      Array.from(node.querySelectorAll<HTMLElement>(focusableSelector)).filter(
        (element) => element.offsetParent !== null || element === document.activeElement,
      );
    const preferred = node.querySelector<HTMLElement>(
      'textarea:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled])',
    );
    (preferred ?? focusable()[0] ?? node).focus();

    function onKey(event: KeyboardEvent) {
      if (event.key !== "Tab") return;
      const items = focusable();
      const active = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      if (items.length === 0) {
        event.preventDefault();
        node.focus();
        return;
      }
      const first = items[0];
      const last = items[items.length - 1];
      if (!active || !node.contains(active)) {
        event.preventDefault();
        first.focus();
        return;
      }
      if (event.shiftKey && (active === first || active === node)) {
        event.preventDefault();
        last.focus();
        return;
      }
      if (!event.shiftKey && active === last) {
        event.preventDefault();
        first.focus();
      }
    }
    node.addEventListener("keydown", onKey);
    return () => {
      node.removeEventListener("keydown", onKey);
      if (previous && document.contains(previous)) previous.focus();
    };
  }, [ref]);
}

export function Modal({
  title, subtitle, onClose, children, footer, wide = false,
}: {
  title: string;
  subtitle?: string;
  onClose: () => void;
  children: ReactNode;
  footer?: ReactNode;
  wide?: boolean;
}) {
  const ref = useRef<HTMLDivElement | null>(null);
  useDialogFocus(ref);
  useEffect(() => {
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape") onClose();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  return (
    <div className="overlay" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose(); }}>
      <div className={`modal ${wide ? "modal-wide" : ""}`} role="dialog" aria-modal="true" aria-label={title} tabIndex={-1} ref={ref}>
        <header className="modal-head">
          <div>
            <h2>{title}</h2>
            {subtitle ? <p>{subtitle}</p> : null}
          </div>
          <IconBtn label="关闭" onClick={onClose}><X size={16} /></IconBtn>
        </header>
        <div className="modal-body">{children}</div>
        {footer ? <footer className="modal-foot">{footer}</footer> : null}
      </div>
    </div>
  );
}

/** Right-hand record drawer used for findings / events / assignments. */
export function Sheet({
  kicker, title, onClose, children, footer,
}: {
  kicker?: ReactNode;
  title: ReactNode;
  onClose: () => void;
  children: ReactNode;
  footer?: ReactNode;
}) {
  const ref = useRef<HTMLDivElement | null>(null);
  useDialogFocus(ref);
  useEffect(() => {
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape") onClose();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  return (
    <div className="overlay overlay-right" onMouseDown={(event) => { if (event.target === event.currentTarget) onClose(); }}>
      <aside className="sheet" role="dialog" aria-modal="true" tabIndex={-1} ref={ref} onMouseDown={(event) => event.stopPropagation()}>
        <header className="sheet-head">
          <div className="sheet-head-text">
            {kicker ? <div className="sheet-kicker">{kicker}</div> : null}
            <h2>{title}</h2>
          </div>
          <IconBtn label="关闭" onClick={onClose}><X size={16} /></IconBtn>
        </header>
        <div className="sheet-body">{children}</div>
        {footer ? <footer className="sheet-foot">{footer}</footer> : null}
      </aside>
    </div>
  );
}

export function KV({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="kv">
      <span className="kv-label">{label}</span>
      <span className="kv-value">{children}</span>
    </div>
  );
}

export function Toast({ tone, text, onDismiss }: { tone: "error" | "info"; text: string; onDismiss: () => void }) {
  const dismiss = useCallback(() => onDismiss(), [onDismiss]);
  return (
    <div className={`toast toast-${tone}`} role="status">
      <span>{text}</span>
      <button onClick={dismiss} aria-label="关闭提示"><X size={13} /></button>
    </div>
  );
}
