"use client";

import { useState } from "react";
import { Check, Download } from "lucide-react";
import { api, errorText } from "./data";
import { Dialog, ErrorText, Spinner, toast } from "./ui";

export function BackupKeyNotice() {
  return (
    <p className="inline-warn">
      节点私钥与凭据在 <code>.db</code> 文件中仍保持加密，请另外妥善保存 <code>panel.env</code> 中的 <code>PORTOLAN_MASTER_KEY</code>；缺少主密钥将无法解密节点。
    </p>
  );
}

export function PreUpgradeBackup({ disabled = false, onBusyChange }: {
  disabled?: boolean;
  onBusyChange?: (busy: boolean) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [downloaded, setDownloaded] = useState("");
  const [error, setError] = useState("");

  async function download() {
    setBusy(true);
    onBusyChange?.(true);
    setError("");
    try {
      const result = await api.downloadBackup();
      setDownloaded(result.filename);
      toast(`已下载数据库备份 ${result.filename}`);
    } catch (failure) {
      setError(errorText(failure));
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  }

  return (
    <div className="backup-box">
      <div className="backup-box-head">
        <div>
          <strong>升级前备份</strong>
          <p className="muted">下载一致性 SQLite 数据库快照后再升级。</p>
        </div>
        <button type="button" className="btn" disabled={busy || disabled} onClick={() => void download()}>
          {busy ? <Spinner size={15} /> : <Download size={15} aria-hidden="true" />}
          {busy ? "正在导出…" : "下载数据库备份"}
        </button>
      </div>
      {downloaded && (
        <p className="backup-status" role="status">
          <Check size={15} aria-hidden="true" />
          <span>已下载 <span className="mono">{downloaded}</span></span>
        </p>
      )}
      <BackupKeyNotice />
      <ErrorText>{error}</ErrorText>
    </div>
  );
}

export function BackupDialog({ onClose }: { onClose: () => void }) {
  const [busy, setBusy] = useState(false);
  const [downloaded, setDownloaded] = useState("");
  const [error, setError] = useState("");

  async function download() {
    setBusy(true);
    setError("");
    try {
      const result = await api.downloadBackup();
      setDownloaded(result.filename);
      toast(`已下载数据库备份 ${result.filename}`);
    } catch (failure) {
      setError(errorText(failure));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title="备份数据库" onClose={onClose} busy={busy}>
      <div className="dialog-body">
        <p>导出当前面板 SQLite 数据库的一致性单文件快照（包含服务器、节点、转发与设置），无需停止面板运行。</p>
        <BackupKeyNotice />
        {downloaded && (
          <p className="backup-status" role="status">
            <Check size={15} aria-hidden="true" />
            <span>已下载 <span className="mono">{downloaded}</span></span>
          </p>
        )}
        <ErrorText>{error}</ErrorText>
      </div>
      <div className="dialog-footer">
        <button type="button" className="btn" disabled={busy} onClick={onClose}>关闭</button>
        <button type="button" className="btn btn-primary" disabled={busy} onClick={() => void download()}>
          {busy ? <Spinner size={15} /> : <Download size={15} aria-hidden="true" />}
          {busy ? "正在导出…" : "下载数据库备份"}
        </button>
      </div>
    </Dialog>
  );
}
