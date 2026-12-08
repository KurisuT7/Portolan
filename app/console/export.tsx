"use client";

import { useEffect, useState } from "react";
import type { BatchExportItem, BatchExportTarget } from "../lib/api";
import { batchClientExports, clientFormatLabels, clientFormats } from "../lib/nodes";
import { api, errorText } from "./data";
import { Address, CodeBlock, CopyButton, Dialog, ErrorText, ProtocolTag, Spinner, Status } from "./ui";

const maxBatchExportTargets = 100;

export function BatchExportDialog({
  title,
  targets,
  onClose,
}: {
  title: string;
  targets: BatchExportTarget[];
  onClose: () => void;
}) {
  const [reload, setReload] = useState(0);
  const [state, setState] = useState<{ items?: BatchExportItem[]; error?: string }>({});
  const truncated = targets.length > maxBatchExportTargets;
  const requestKey = targets.slice(0, maxBatchExportTargets).map((item) => `${item.kind}:${item.id}`).join(",");

  useEffect(() => {
    const requested = targets.slice(0, maxBatchExportTargets);
    if (!requested.length) return;
    const controller = new AbortController();
    api.batchExport(requested, controller.signal)
      .then((response) => setState({ items: response.items ?? [] }))
      .catch((failure) => {
        if (!controller.signal.aborted) setState({ error: errorText(failure) });
      });
    return () => controller.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [requestKey, reload]);

  const items = state.items ?? [];
  const loading = !state.items && !state.error;
  const exported = items.filter((item) => item.client);
  const warnings = items.filter((item) => item.warning);
  const groups = batchClientExports(exported.map((item) => item.client!), 1);

  return (
    <Dialog title={title} onClose={onClose} wide>
      <div className="dialog-body">
        {truncated && (
          <p className="inline-warn">
            当前筛选共有 {targets.length} 项，一次最多导出前 {maxBatchExportTargets} 项。
          </p>
        )}
        {loading && (
          <div className="chart-placeholder"><Spinner />正在生成客户端配置…</div>
        )}
        {state.error && (
          <div className="notice tone-bad" role="alert">
            <div className="notice-body">
              <strong>批量导出失败</strong>
              <ErrorText>{state.error}</ErrorText>
            </div>
            <button type="button" className="btn btn-sm" onClick={() => { setState({}); setReload((value) => value + 1); }}>重试</button>
          </div>
        )}
        {!loading && !state.error && (
          <>
            {groups.length > 0 ? (
              <div className="created-batch">
                {groups.map((group) => (
                  <CopyButton key={group.format} className="btn btn-primary btn-sm" value={group.value} label={group.label}>
                    {group.label}
                  </CopyButton>
                ))}
              </div>
            ) : (
              <p className="hint">没有可导出的客户端配置。</p>
            )}
            {warnings.length > 0 && (
              <div className="notice tone-warn">
                <div className="notice-body">
                  <strong>{warnings.length} 项未能导出</strong>
                  <ul className="batch-warnings">
                    {warnings.map((item) => (
                      <li key={`${item.kind}:${item.id}`}>
                        <span>{item.name || item.id}</span>：{item.warning}
                      </li>
                    ))}
                  </ul>
                </div>
              </div>
            )}
            {exported.length > 0 && (
              <div className="created-list">
                {exported.map((item) => {
                  const forms = clientFormats(item.client!);
                  return (
                    <div className="created-card" key={`${item.kind}:${item.id}`}>
                      <div className="created-head">
                        {item.protocol && <ProtocolTag protocol={item.protocol} />}
                        <strong>{item.name}</strong>
                        {item.endpoint && <Address value={item.endpoint} />}
                        {item.kind === "forward" && <Status tone="neutral">转发入口</Status>}
                      </div>
                      {forms.map((form) => (
                        <div className="field" key={form.format}>
                          {forms.length > 1 && <span className="field-label">{clientFormatLabels[form.format]}</span>}
                          <CodeBlock value={form.value} label={`复制 ${item.name} 的${clientFormatLabels[form.format]}`} />
                        </div>
                      ))}
                    </div>
                  );
                })}
              </div>
            )}
            {exported.length > 0 && <p className="hint">包含连接密钥，请勿公开分享。</p>}
          </>
        )}
      </div>
      <div className="dialog-footer">
        <button type="button" className="btn btn-primary" onClick={onClose}>完成</button>
      </div>
    </Dialog>
  );
}
