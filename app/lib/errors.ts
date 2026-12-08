import { ApiError } from "./api.ts";

const hasChinese = (text: string) => /[\u4e00-\u9fff]/.test(text);

function waitLabel(seconds: number) {
  return seconds >= 60 ? `${Math.ceil(seconds / 60)} 分钟` : `${Math.max(seconds, 1)} 秒`;
}

export const API_ERROR_MESSAGES: Record<string, string> = {
  internal_error: "面板内部错误，请稍后重试",
  not_found: "未找到对应资源",
  invalid_input: "请求参数无效，请检查后重试",
  conflict: "资源状态冲突，请刷新后重试",
  port_conflict: "监听端口已被这台服务器上的其他节点或转发占用",
  read_only_node: "自动发现的节点为只读，仍由原服务管理",
  agent_offline: "入口 Agent 当前离线，无法执行即时探测",
  invalid_json: "请求格式无效，请刷新页面后重试",
  core_releases_fetch_failed: "无法从 GitHub 读取版本列表，请稍后重试",
  invalid_core_version: "版本号无效或低于 Portolan 支持的最低版本",
  core_fetch_failed: "下载或校验核心版本失败，请稍后重试",
  core_target_not_set: "尚未选择目标版本",
  agent_too_old: "这台服务器的 Agent 版本较旧，重装 Agent 后才能在线更新核心",
  invalid_core_archive: "核心安装包参数无效",
  core_archive_unavailable: "核心安装包不可用",
  unknown_core: "不支持的核心类型",
  empty_node_batch: "至少添加一个节点",
  node_batch_too_large: "单次创建的节点数量超出上限",
  server_address_pending: "服务器地址尚未识别完成，请等待 Agent 上报后重试",
  invalid_published_port: "发布端口无效",
  port_not_mapped: "端口不在该服务器的端口映射内，无法经公网 IPv4 连接",
  node_export_failed: "无法导出客户端链接，请检查节点配置",
  probe_timeout: "入口 Agent 未在 8 秒内返回本次探测结果",
  probe_failed: "入口 Agent 探测失败，请检查入口服务器与目标连通性",
  invalid_probe_range: "时间范围仅支持 1h、6h、24h 或 7d",
  totp_required: "请输入两步验证的 6 位验证码",
  totp_invalid: "验证码不正确或已经用过",
  totp_setup_expired: "设置已超时，请重新开始",
  login_locked: "失败次数过多，请稍后再试",
  totp_locked: "验证码错误次数过多，请稍后再试",
  unauthorized: "登录状态已失效，请重新登录",
  session_expired: "登录会话已过期，请重新登录",
  csrf_invalid: "页面安全校验已失效，请刷新后重试",
  invalid_token: "管理员令牌不正确",
  update_unavailable: "这个面板不是用安装脚本安装的，不能在线更新",
  update_check_failed: "无法检查面板最新版本，请稍后重试",
  update_version_mismatch: "只能更新到最新版本，请刷新后重试",
  already_latest: "面板已是最新版本",
  update_in_progress: "面板正在更新",
  update_timeout: "面板更新未在 15 分钟内完成",
  update_failed: "面板更新失败，请登录面板服务器检查更新日志",
  updater_unanswered: "更新服务没有响应，请登录面板服务器检查更新服务状态",
};

const contextualCodes = new Set([
  "invalid_input",
  "conflict",
  "port_not_mapped",
  "node_batch_too_large",
  "update_version_mismatch",
]);

function statusFallback(status: number) {
  if (status === 401) return "登录状态已失效，请重新登录";
  if (status === 403) return "请求被拒绝，请刷新页面后重试";
  if (status === 404) return "未找到对应资源";
  if (status === 409) return "资源状态冲突，请刷新后重试";
  if (status === 429) return "操作过于频繁，请稍后再试";
  if (status === 502 || status === 503 || status === 504) return "服务暂时不可用，请稍后重试";
  return "操作失败，请重试";
}

export function formatApiError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.code === "login_locked") return `失败次数过多，请 ${waitLabel(error.retryAfter)}后再试`;
    if (error.code === "totp_locked") return `验证码错误次数过多，请 ${waitLabel(error.retryAfter)}后再试`;
    if (contextualCodes.has(error.code) && hasChinese(error.message)) return error.message;
    if (error.code && error.code in API_ERROR_MESSAGES) return API_ERROR_MESSAGES[error.code];
    if (hasChinese(error.message)) return error.message;
    return statusFallback(error.status);
  }
  if (error instanceof Error && hasChinese(error.message)) return error.message;
  return "操作失败，请重试";
}

export function errorDetails(error: unknown): string {
  return error instanceof ApiError ? error.details : "";
}
