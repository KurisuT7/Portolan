"use client";

import { createContext, Fragment, useContext, useEffect, useId, useRef, useState, useSyncExternalStore, type KeyboardEvent as ReactKeyboardEvent, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { ArrowLeft, Check, Copy, LoaderCircle, Search, X } from "lucide-react";
import type { ApiForwardProbeHistoryPoint, ApiNode } from "../lib/api";
import { protocolShort } from "../lib/nodes";
import { hasLatency } from "../lib/quality";
import type { StatusTone } from "../lib/status";
import { errorText } from "./data";

export type Tone = StatusTone;

export function Status({ tone, children, title }: { tone: Tone; children: ReactNode; title?: string }) {
  return (
    <span className={`status tone-${tone}`} title={title}>
      <i aria-hidden="true" />
      {children}
    </span>
  );
}

export function Badge({ tone = "neutral", children }: { tone?: Tone; children: ReactNode }) {
  return <span className={`badge tone-${tone}`}>{children}</span>;
}

export function ProtocolTag({ protocol, port, title }: { protocol: ApiNode["protocol"]; port?: number; title?: string }) {
  return (
    <span className="ptag" data-protocol={protocol} title={title}>
      {protocolShort[protocol]}
      {port != null && <b>{port}</b>}
    </span>
  );
}

export function Spinner({ size = 16 }: { size?: number }) {
  return <LoaderCircle className="spin" size={size} aria-hidden="true" />;
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="empty">{children}</div>;
}

export function ErrorText({ children }: { children?: ReactNode }) {
  return children ? <p className="error-text" role="alert">{children}</p> : null;
}

export function Field({ label, hint, children }: { label: string; hint?: ReactNode; children: ReactNode }) {
  return (
    <label className="field">
      <span className="field-label">{label}</span>
      {children}
      {hint && <span className="field-hint">{hint}</span>}
    </label>
  );
}

export function SearchInput({ value, onChange, placeholder }: { value: string; onChange: (value: string) => void; placeholder: string }) {
  return (
    <label className="search">
      <Search size={15} aria-hidden="true" />
      <input type="search" aria-label={placeholder} placeholder={placeholder} value={value} onChange={(event) => onChange(event.target.value)} />
    </label>
  );
}

export function Segmented<T extends string>({ label, value, options, onChange }: {
  label: string;
  value: T;
  options: ReadonlyArray<{ value: T; label: ReactNode }>;
  onChange: (value: T) => void;
}) {
  return (
    <div className="segmented" role="group" aria-label={label}>
      {options.map((option) => (
        <button type="button" key={option.value} aria-pressed={value === option.value} onClick={() => onChange(option.value)}>
          {option.label}
        </button>
      ))}
    </div>
  );
}

export function PageHeader({ title, status, meta, back, actions }: {
  title: ReactNode;
  status?: ReactNode;
  meta?: ReactNode;
  back?: { href: string; label: string };
  actions?: ReactNode;
}) {
  return (
    <header className="page-header">
      {back && (
        <a className="back-link" href={back.href}>
          <ArrowLeft size={15} aria-hidden="true" />
          {back.label}
        </a>
      )}
      <div className="page-title-row">
        <div className="page-title">
          <div className="page-title-line">
            <h1>{title}</h1>
            {status}
          </div>
          {meta && <p className="page-meta">{meta}</p>}
        </div>
        {actions && <div className="page-actions">{actions}</div>}
      </div>
    </header>
  );
}

export function Section({ title, count, actions, children }: { title: string; count?: number; actions?: ReactNode; children: ReactNode }) {
  return (
    <section className="section">
      <div className="section-header">
        <h2>
          {title}
          {count != null && <span className="count">{count}</span>}
        </h2>
        {actions}
      </div>
      {children}
    </section>
  );
}

export function useModalDialog() {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const dialog = ref.current;
    if (!dialog) return;
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    if (!dialog.open) dialog.showModal();
    return () => {
      if (dialog.open) dialog.close();
      const activeDialog = document.activeElement instanceof HTMLElement ? document.activeElement.closest("dialog[open]") : null;
      if ((!activeDialog || activeDialog === dialog) && opener?.isConnected) {
        opener.focus();
      }
    };
  }, []);
  return ref;
}

type DialogCloseState = {
  requestClose: () => void;
  confirming: boolean;
  keepEditing: () => void;
  discard: () => void;
};

const DialogCloseContext = createContext<DialogCloseState | null>(null);

export function DialogCancelButton({ disabled = false, children = "取消" }: { disabled?: boolean; children?: ReactNode }) {
  const ctx = useContext(DialogCloseContext);
  return (
    <button type="button" className="btn" disabled={disabled} onClick={() => ctx?.requestClose()}>
      {children}
    </button>
  );
}

export function DialogGuard() {
  const ctx = useContext(DialogCloseContext);
  if (!ctx || !ctx.confirming) return null;
  return (
    <div className="dialog-guard" role="alert">
      <span>有未保存的更改，确定放弃？</span>
      <div className="dialog-guard-actions">
        <button type="button" className="btn btn-sm" onClick={ctx.keepEditing}>继续编辑</button>
        <button type="button" className="btn btn-sm btn-warn" onClick={ctx.discard}>放弃更改</button>
      </div>
    </div>
  );
}

export function Dialog({ title, onClose, busy = false, dirty = false, wide = false, children }: {
  title: string;
  onClose: () => void;
  busy?: boolean;
  dirty?: boolean;
  wide?: boolean;
  children: ReactNode;
}) {
  const ref = useModalDialog();
  const titleId = useId();
  const [confirming, setConfirming] = useState(false);
  const showConfirm = dirty && confirming;
  useEffect(() => {
    ref.current?.scrollTo(0, 0);
  }, [ref, title]);
  function requestClose() {
    if (busy) return;
    if (dirty && !showConfirm) {
      setConfirming(true);
      return;
    }
    onClose();
  }
  return (
    <DialogCloseContext.Provider value={{ requestClose, confirming: showConfirm, keepEditing: () => setConfirming(false), discard: onClose }}>
      <dialog
        ref={ref}
        className={`dialog${wide ? " dialog-wide" : ""}`}
        aria-labelledby={titleId}
        onCancel={(event) => {
          event.preventDefault();
          requestClose();
        }}
      >
        <div className="dialog-header">
          <h2 id={titleId}>{title}</h2>
          <button type="button" className="icon-btn" aria-label="关闭" disabled={busy} onClick={requestClose}>
            <X size={18} />
          </button>
        </div>
        {children}
      </dialog>
    </DialogCloseContext.Provider>
  );
}

export function ConfirmDelete({ title, name, description, disabled = false, onConfirm, onClose }: {
  title: string;
  name: string;
  description: ReactNode;
  disabled?: boolean;
  onConfirm: () => Promise<void>;
  onClose: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function confirm() {
    setBusy(true);
    setError("");
    try {
      await onConfirm();
      onClose();
    } catch (failure) {
      setError(errorText(failure));
      setBusy(false);
    }
  }
  return (
    <Dialog title={title} onClose={onClose} busy={busy}>
      <div className="dialog-body">
        <p>
          删除「<strong>{name}</strong>」？
        </p>
        <p className="muted">{description}</p>
        <ErrorText>{error}</ErrorText>
      </div>
      <div className="dialog-footer">
        <button type="button" className="btn" disabled={busy} onClick={onClose}>取消</button>
        <button type="button" className="btn btn-danger" disabled={busy || disabled} onClick={confirm}>
          {busy && <Spinner size={15} />}
          删除
        </button>
      </div>
    </Dialog>
  );
}

// Passing a promise keeps Safari's user-activation requirement satisfied while the value is still loading.
export async function copyText(value: string | Promise<string>) {
  if (typeof value !== "string" && typeof ClipboardItem !== "undefined" && navigator.clipboard?.write) {
    const blob = value.then((text) => new Blob([text], { type: "text/plain" }));
    // The write rejects with the same error, which the caller handles.
    blob.catch(() => {});
    await navigator.clipboard.write([new ClipboardItem({ "text/plain": blob })]);
    return;
  }
  await navigator.clipboard.writeText(await value);
}

export function useCopied() {
  const [copied, setCopied] = useState("");
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(""), 1600);
    return () => clearTimeout(timer);
  }, [copied]);
  return [copied, setCopied] as const;
}

// An address that wraps after a colon, so a long IPv6 endpoint never breaks inside a group.
export function Address({ value }: { value: string }) {
  return <span className="mono">{value.split(":").map((part, position) => <Fragment key={position}>{position > 0 && <>:<wbr /></>}{part}</Fragment>)}</span>;
}

export function CopyButton({ value, label, children, className }: { value: string; label: string; children?: ReactNode; className?: string }) {
  const [copied, setCopied] = useCopied();
  async function copy() {
    try {
      await copyText(value);
      setCopied(value);
    } catch {
      toast("浏览器未允许访问剪贴板，请手动选中后复制", "bad");
    }
  }
  const Icon = copied ? Check : Copy;
  return (
    <button type="button" className={className ?? (children ? "btn" : "icon-btn icon-btn-sm")} aria-label={label} title={label} onClick={copy}>
      <Icon size={children ? 15 : 14} aria-hidden="true" />
      {children && (copied ? "已复制" : children)}
    </button>
  );
}

export function CodeBlock({ value, label }: { value: string; label: string }) {
  return (
    <div className="code-block">
      <pre tabIndex={0}>{value}</pre>
      <CopyButton value={value} label={label}>复制</CopyButton>
    </div>
  );
}

type MenuItem = { label: string; onSelect: () => void };
const menuItemHeight = 34;
const menuPadding = 12;
const menuItemSelector = '[role="menuitem"]:not(:disabled), [role="menuitemradio"]:not(:disabled)';

function getMenuItems(menu: HTMLElement | null) {
  return menu ? [...menu.querySelectorAll<HTMLButtonElement>(menuItemSelector)] : [];
}

export function useMenuOverlay({
  open,
  onOpenChange,
  closeOnViewportChange = false,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  closeOnViewportChange?: boolean;
}) {
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const initialFocus = useRef<"first" | "last">("first");
  const onOpenChangeRef = useRef(onOpenChange);
  useEffect(() => {
    onOpenChangeRef.current = onOpenChange;
  }, [onOpenChange]);

  useEffect(() => {
    if (!open) return;
    const items = getMenuItems(menuRef.current);
    const checked = items.find((item) => item.getAttribute("aria-checked") === "true");
    const target = checked ?? (initialFocus.current === "last" ? items[items.length - 1] : items[0]);
    initialFocus.current = "first";
    target?.focus({ preventScroll: true });

    const close = (event: Event) => {
      if (event instanceof KeyboardEvent) {
        if (event.key !== "Escape" && event.key !== "Tab") return;
        if (event.key === "Escape") {
          event.preventDefault();
          event.stopPropagation();
        }
        // For Tab, focus returns to the trigger before default navigation continues in page order.
        triggerRef.current?.focus();
      } else if (event.type === "pointerdown" && [menuRef.current, triggerRef.current].some((element) => element?.contains(event.target as Node))) {
        return;
      }
      onOpenChangeRef.current(false);
    };

    document.addEventListener("pointerdown", close);
    document.addEventListener("keydown", close);
    if (closeOnViewportChange) {
      window.addEventListener("resize", close);
      window.addEventListener("scroll", close, true);
    }
    return () => {
      document.removeEventListener("pointerdown", close);
      document.removeEventListener("keydown", close);
      if (closeOnViewportChange) {
        window.removeEventListener("resize", close);
        window.removeEventListener("scroll", close, true);
      }
    };
  }, [open, closeOnViewportChange]);

  function onTriggerKeyDown(event: ReactKeyboardEvent<HTMLButtonElement>) {
    if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
    event.preventDefault();
    initialFocus.current = event.key === "ArrowUp" ? "last" : "first";
    if (!open) onOpenChange(true);
  }

  function onMenuKeyDown(event: ReactKeyboardEvent<HTMLDivElement>) {
    if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    const buttons = getMenuItems(event.currentTarget);
    if (!buttons.length) return;
    if (event.key === "Home") {
      buttons[0]?.focus();
      return;
    }
    if (event.key === "End") {
      buttons[buttons.length - 1]?.focus();
      return;
    }
    const index = buttons.indexOf(document.activeElement as HTMLButtonElement);
    const step = event.key === "ArrowDown" ? 1 : -1;
    const next = index < 0 ? (step > 0 ? 0 : buttons.length - 1) : (index + step + buttons.length) % buttons.length;
    buttons[next]?.focus();
  }

  function select(onSelect: () => void) {
    onOpenChange(false);
    triggerRef.current?.focus();
    onSelect();
  }

  return { triggerRef, menuRef, onTriggerKeyDown, onMenuKeyDown, select };
}

// The menu renders in the page root, so lists and cards that clip their content do not cut it off.
export function MenuButton({ label, items, children, title, disabled }: { label: string; items: MenuItem[]; children: ReactNode; title?: string; disabled?: boolean }) {
  const [place, setPlace] = useState<{ top: number; right: number } | null>(null);
  const { triggerRef, menuRef, onTriggerKeyDown, onMenuKeyDown, select } = useMenuOverlay({
    open: !!place,
    onOpenChange: (next) => (next ? openMenu() : setPlace(null)),
    closeOnViewportChange: true,
  });
  function openMenu() {
    const trigger = triggerRef.current;
    if (!trigger) return;
    const rect = trigger.getBoundingClientRect();
    const height = items.length * menuItemHeight + menuPadding;
    // Near the bottom of the viewport the menu opens upwards.
    const top = rect.bottom + 6 + height > window.innerHeight ? rect.top - 6 - height : rect.bottom + 6;
    setPlace({ top, right: document.documentElement.clientWidth - rect.right });
  }
  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className="btn btn-sm"
        title={title}
        disabled={disabled}
        aria-haspopup="menu"
        aria-expanded={!!place}
        onClick={() => (place ? setPlace(null) : openMenu())}
        onKeyDown={onTriggerKeyDown}
      >
        {children}
      </button>
      {place && createPortal(
        <div
          ref={menuRef}
          className="menu menu-floating"
          role="menu"
          aria-label={label}
          style={{ top: place.top, right: place.right }}
          onKeyDown={onMenuKeyDown}
        >
          {items.map((item) => (
            <button
              key={item.label}
              type="button"
              role="menuitem"
              tabIndex={-1}
              onClick={() => select(item.onSelect)}
            >
              {item.label}
            </button>
          ))}
        </div>,
        document.body,
      )}
    </>
  );
}

export function Sparkline({ points, tone, height = 44 }: { points: ApiForwardProbeHistoryPoint[]; tone: Tone; height?: number }) {
  const width = 300;
  const measured = points.map((point, index) => ({ index, point })).filter(({ point }) => hasLatency(point));
  if (measured.length < 2) return <div className="spark spark-empty" style={{ height }} />;
  const values = measured.map(({ point }) => point.latency);
  const max = Math.max(...values) * 1.1;
  const min = Math.min(...values) * 0.85;
  const x = (index: number) => (index / Math.max(1, points.length - 1)) * width;
  const y = (value: number) => height - 2 - ((value - min) / Math.max(1, max - min)) * (height - 6);
  const line = measured.map(({ index, point }, position) => `${position ? "L" : "M"}${x(index).toFixed(1)},${y(point.latency).toFixed(1)}`).join(" ");
  const area = `${line} L${x(measured.at(-1)!.index).toFixed(1)},${height} L${x(measured[0].index).toFixed(1)},${height} Z`;
  const gradient = `spark-${tone}`;
  return (
    <svg className={`spark tone-${tone}`} viewBox={`0 0 ${width} ${height}`} preserveAspectRatio="none" style={{ height }} aria-hidden="true">
      <defs>
        <linearGradient id={gradient} x1="0" x2="0" y1="0" y2="1">
          <stop offset="0" stopColor="currentColor" stopOpacity="0.28" />
          <stop offset="1" stopColor="currentColor" stopOpacity="0" />
        </linearGradient>
      </defs>
      <path d={area} fill={`url(#${gradient})`} />
      <path d={line} fill="none" stroke="currentColor" strokeWidth="1.6" vectorEffect="non-scaling-stroke" />
    </svg>
  );
}

type ToastItem = { id: number; text: string; tone: "good" | "bad" };
const noToasts: ToastItem[] = [];
let toasts = noToasts;
let toastSequence = 0;
const toastListeners = new Set<() => void>();

function publishToasts(next: ToastItem[]) {
  toasts = next;
  toastListeners.forEach((listener) => listener());
}

export function toast(text: string, tone: ToastItem["tone"] = "good") {
  const item = { id: ++toastSequence, text, tone };
  publishToasts([...toasts.slice(-2), item]);
  setTimeout(() => publishToasts(toasts.filter((entry) => entry !== item)), tone === "bad" ? 6000 : 2600);
}

function subscribeToasts(listener: () => void) {
  toastListeners.add(listener);
  return () => toastListeners.delete(listener);
}

export function Toaster() {
  const items = useSyncExternalStore(subscribeToasts, () => toasts, () => noToasts);
  return (
    <div className="toasts" aria-live="polite">
      {items.map((item) => (
        <div key={item.id} className={`toast tone-${item.tone}`} role={item.tone === "bad" ? "alert" : "status"}>
          {item.tone === "good" ? <Check size={15} aria-hidden="true" /> : <X size={15} aria-hidden="true" />}
          {item.text}
        </div>
      ))}
    </div>
  );
}
