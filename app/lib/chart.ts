export function clampChartIndex(selected: number | null, count: number): number | null {
  return selected != null && selected < count ? selected : null;
}

export function nextChartIndex(key: string, active: number | null, count: number): number | null {
  if (count <= 0) return null;
  if (key === "Home") return 0;
  if (key === "End") return count - 1;
  if (key !== "ArrowLeft" && key !== "ArrowRight") return null;
  const delta = key === "ArrowLeft" ? -1 : 1;
  const current = active ?? count - 1;
  return Math.min(count - 1, Math.max(0, current + delta));
}
