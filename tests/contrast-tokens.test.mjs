import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

const cssUrl = new URL("../app/globals.css", import.meta.url);

function parseBlock(css, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = css.match(new RegExp(`^${escaped}\\s*\\{([\\s\\S]*?)^\\}`, "m"));
  assert.ok(match, `expected CSS block for ${selector}`);
  const tokens = {};
  for (const [, name, value] of match[1].matchAll(/(--[\w-]+)\s*:\s*([^;]+);/g)) {
    tokens[name] = value.trim();
  }
  return tokens;
}

function resolveToken(tokens, value) {
  let current = value.trim();
  for (let depth = 0; depth < 5; depth++) {
    const ref = current.match(/^var\((--[\w-]+)\)$/);
    if (!ref) return current;
    assert.ok(ref[1] in tokens, `unknown CSS custom property ${ref[1]}`);
    current = tokens[ref[1]].trim();
  }
  return current;
}

function parseColor(color) {
  const hex = color.match(/^#([0-9a-f]{6})$/i);
  if (hex) {
    const n = Number.parseInt(hex[1], 16);
    return { r: (n >> 16) & 255, g: (n >> 8) & 255, b: n & 255, a: 1 };
  }
  const rgb = color.match(/^rgb\(\s*(\d+)\s+(\d+)\s+(\d+)(?:\s*\/\s*([0-9.]+))?\s*\)$/i);
  if (rgb) {
    return {
      r: Number(rgb[1]),
      g: Number(rgb[2]),
      b: Number(rgb[3]),
      a: rgb[4] === undefined ? 1 : Number(rgb[4]),
    };
  }
  throw new Error(`unsupported color format: ${color}`);
}

function compositeOver(fg, bg) {
  return {
    r: fg.r * fg.a + bg.r * (1 - fg.a),
    g: fg.g * fg.a + bg.g * (1 - fg.a),
    b: fg.b * fg.a + bg.b * (1 - fg.a),
    a: 1,
  };
}

function relativeLuminance({ r, g, b }) {
  const linear = [r, g, b].map((channel) => {
    const srgb = channel / 255;
    return srgb <= 0.04045 ? srgb / 12.92 : ((srgb + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * linear[0] + 0.7152 * linear[1] + 0.0722 * linear[2];
}

function contrastRatio(fgRaw, bgRaw) {
  const bg = parseColor(bgRaw);
  const fg = compositeOver(parseColor(fgRaw), bg);
  const l1 = relativeLuminance(fg);
  const l2 = relativeLuminance(bg);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

test("semantic contrast tokens meet WCAG 2.2 SC 1.4.11 and SC 2.4.7 in dark and light themes", async () => {
  const css = await readFile(cssUrl, "utf8");
  const dark = parseBlock(css, ":root");
  const light = parseBlock(css, ':root[data-theme="light"]');
  const surfaces = ["--bg", "--bg-2", "--card", "--card-2", "--hover"];

  for (const [themeName, tokens, minBorder, minHover] of [
    ["dark", dark, 3.49, 5.0],
    ["light", light, 3.2, 4.95],
  ]) {
    const border = resolveToken(tokens, tokens["--control-border"]);
    const borderHover = resolveToken(tokens, tokens["--control-border-hover"]);
    const focusRing = resolveToken(tokens, tokens["--focus-ring"]);
    const chartSeries = resolveToken(tokens, tokens["--chart-series"]);

    for (const surface of surfaces) {
      const bg = resolveToken(tokens, tokens[surface]);
      const borderRatio = contrastRatio(border, bg);
      const hoverRatio = contrastRatio(borderHover, bg);
      assert.ok(
        borderRatio >= minBorder,
        `${themeName} --control-border on ${surface} was ${borderRatio.toFixed(2)}:1 (< ${minBorder}:1)`,
      );
      assert.ok(
        hoverRatio >= minHover,
        `${themeName} --control-border-hover on ${surface} was ${hoverRatio.toFixed(2)}:1 (< ${minHover}:1)`,
      );
    }

    const focusOnBg2 = Number(contrastRatio(focusRing, resolveToken(tokens, tokens["--bg-2"])).toFixed(2));
    const focusOnCard = Number(contrastRatio(focusRing, resolveToken(tokens, tokens["--card"])).toFixed(2));
    const chartOnCard = Number(contrastRatio(chartSeries, resolveToken(tokens, tokens["--card"])).toFixed(2));

    assert.ok(focusOnBg2 >= 4.39, `${themeName} --focus-ring on --bg-2 was ${focusOnBg2}:1`);
    assert.ok(focusOnCard >= 4.97, `${themeName} --focus-ring on --card was ${focusOnCard}:1`);
    assert.ok(chartOnCard >= 4.97, `${themeName} --chart-series on --card was ${chartOnCard}:1`);
  }
});

test("interactive controls, focus rings, and latency charts use semantic contrast tokens while passive borders stay subtle", async () => {
  const css = await readFile(cssUrl, "utf8");

  // Focus indicators
  assert.match(css, /:focus-visible\s*\{\s*outline:\s*2px solid var\(--focus-ring\);/);
  assert.match(css, /\.card-link:focus-visible::after\s*\{\s*outline:\s*2px solid var\(--focus-ring\);/);
  assert.match(css, /input:focus-visible,\s*\nselect:focus-visible\s*\{[^}]*border-color:\s*var\(--focus-ring\);/);
  assert.match(css, /\.search:focus-within\s*\{[^}]*border-color:\s*var\(--focus-ring\);/);
  assert.match(css, /\.route-end > a:hover\s*\{\s*color:\s*var\(--accent-text\);\s*\}/);

  // Interactive control borders
  assert.match(css, /\.btn\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.btn:hover:not\(:disabled\)\s*\{[^}]*border-color:\s*var\(--control-border-hover\);/);
  assert.match(css, /input:not\(\[type="checkbox"\]\),\s*\nselect\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.search\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.segmented\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.segmented button\[aria-pressed="true"\]\s*\{[^}]*box-shadow:\s*inset 0 0 0 1px var\(--control-border\);/);
  assert.match(css, /\.chips button\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.tabs a\[aria-current="page"\]\s*\{[^}]*box-shadow:\s*inset 0 0 0 1px var\(--control-border\);/);
  assert.match(css, /\.search-trigger\s*\{[^}]*border:\s*1px solid var\(--control-border\);/);
  assert.match(css, /\.search-trigger:hover\s*\{[^}]*border-color:\s*var\(--control-border-hover\);/);
  assert.match(css, /\.node-draft-add\s*\{[^}]*border:\s*1px dashed var\(--control-border\);/);
  assert.match(css, /\.node-draft-add:hover:not\(:disabled\)\s*\{[^}]*border-color:\s*var\(--control-border-hover\);/);

  // Latency chart series
  assert.match(css, /\.chart-fill-top\s*\{[^}]*stop-color:\s*var\(--chart-series\);/);
  assert.match(css, /\.chart-fill-bottom\s*\{[^}]*stop-color:\s*var\(--chart-series\);/);
  assert.match(css, /\.chart-line\s*\{[^}]*stroke:\s*var\(--chart-series\);/);
  assert.match(css, /\.chart-dot\s*\{[^}]*fill:\s*var\(--chart-series\);/);
  assert.match(css, /\.chart-cursor circle\s*\{[^}]*stroke:\s*var\(--chart-series\);/);

  // Passive structural surfaces remain on --line or --line-2
  assert.match(css, /\.list\s*\{[^}]*border:\s*1px solid var\(--line\);/);
  assert.match(css, /\.fact\s*\{[^}]*border:\s*1px solid var\(--line\);/);
  assert.match(css, /\.dialog\s*\{[^}]*border:\s*1px solid var\(--line-2\);/);
  assert.match(css, /\.menu\s*\{[^}]*border:\s*1px solid var\(--line-2\);/);
  assert.match(css, /\.toast\s*\{[^}]*border:\s*1px solid var\(--line-2\);/);
});
