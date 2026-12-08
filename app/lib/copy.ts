// Shared Chinese terminology across overview, forwards, forward detail, and nodes views.
export const COPY = {
  resources: {
    server: "服务器",
    node: "节点",
    forward: "转发",
  },
  overview: {
    serversOnline: "服务器在线",
    forwardsHealthy: "转发正常",
    forwardsSection: "转发",
  },
  probe: {
    stable: "正常",
    degraded: "波动",
    down: "不可达",
    unsupported: "仅 UDP",
    unknown: "无数据",
  },
  actions: {
    copyClientLink: "复制客户端链接",
  },
} as const;
