import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const MIN_CONTRAST = 4.5;
const cssPath = new URL("../app/globals.css", import.meta.url);
const css = readFileSync(cssPath, "utf8");

function extractBlock(source, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = source.match(new RegExp(`${escaped}\\s*\\{([\\s\\S]*?)\\}`));
  assert.ok(match, `expected CSS block for ${selector}`);
  const tokens = new Map();
  for (const [, name, value] of match[1].matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/gi)) {
    tokens.set(name, value.trim());
  }
  return tokens;
}

function parseColor(value, label) {
  assert.ok(value, `missing color token ${label}`);
  const hex = value.match(/^#([0-9a-f]{3}|[0-9a-f]{6})$/i);
  if (hex) {
    const raw = hex[1];
    const full = raw.length === 3 ? raw.split("").map((c) => c + c).join("") : raw;
    return {
      r: parseInt(full.slice(0, 2), 16),
      g: parseInt(full.slice(2, 4), 16),
      b: parseInt(full.slice(4, 6), 16),
      a: 1,
    };
  }
  const rgb = value.match(/^rgb\(\s*(\d+)\s+(\d+)\s+(\d+)\s*(?:\/\s*([0-9.]+)\s*)?\)$/i);
  if (rgb) {
    return {
      r: Number(rgb[1]),
      g: Number(rgb[2]),
      b: Number(rgb[3]),
      a: rgb[4] === undefined ? 1 : Number(rgb[4]),
    };
  }
  assert.fail(`unsupported color format for ${label}: ${value}`);
}

function compositeOver(fg, bg) {
  const a = fg.a;
  return {
    r: fg.r * a + bg.r * (1 - a),
    g: fg.g * a + bg.g * (1 - a),
    b: fg.b * a + bg.b * (1 - a),
    a: 1,
  };
}

function applyBrightness(color, factor) {
  return {
    r: Math.min(255, color.r * factor),
    g: Math.min(255, color.g * factor),
    b: Math.min(255, color.b * factor),
    a: color.a,
  };
}

function linearize(channel) {
  const s = channel / 255;
  return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
}

function relativeLuminance(color) {
  return 0.2126 * linearize(color.r) + 0.7152 * linearize(color.g) + 0.0722 * linearize(color.b);
}

function contrastRatio(fg, bg) {
  const l1 = relativeLuminance(fg);
  const l2 = relativeLuminance(bg);
  const lighter = Math.max(l1, l2);
  const darker = Math.min(l1, l2);
  return (lighter + 0.05) / (darker + 0.05);
}

const themes = {
  dark: extractBlock(css, ":root"),
  light: extractBlock(css, ':root[data-theme="light"]'),
};

const solidSurfaces = ["--bg", "--bg-2", "--card", "--card-2", "--hover", "--raised", "--raised-2", "--toast"];
const softBaseSurfaces = ["--bg", "--card", "--card-2", "--raised"];
const textTokens = ["--text", "--text-2", "--text-3"];
const semanticTextTokens = ["--accent-text", "--good", "--warn", "--bad"];
const softBadgePairs = [
  ["--accent-text", "--accent-soft"],
  ["--good", "--good-soft"],
  ["--warn", "--warn-soft"],
  ["--bad", "--bad-soft"],
];

for (const [themeName, tokens] of Object.entries(themes)) {
  test(`${themeName} theme foreground tokens meet WCAG 2.2 AA (>= 4.5:1) on every surface`, () => {
    const bgColor = parseColor(tokens.get("--bg"), `${themeName} --bg`);
    const topbarColor = compositeOver(parseColor(tokens.get("--topbar"), `${themeName} --topbar`), bgColor);

    for (const fgName of [...textTokens, ...semanticTextTokens]) {
      const fg = parseColor(tokens.get(fgName), `${themeName} ${fgName}`);
      for (const surfaceName of solidSurfaces) {
        const surface = parseColor(tokens.get(surfaceName), `${themeName} ${surfaceName}`);
        const ratio = contrastRatio(fg, surface);
        assert.ok(
          ratio >= MIN_CONTRAST,
          `${themeName} ${fgName} on ${surfaceName} contrast ${ratio.toFixed(2)}:1 is below ${MIN_CONTRAST}:1`,
        );
      }

      const topbarRatio = contrastRatio(fg, topbarColor);
      assert.ok(
        topbarRatio >= MIN_CONTRAST,
        `${themeName} ${fgName} on --topbar over --bg contrast ${topbarRatio.toFixed(2)}:1 is below ${MIN_CONTRAST}:1`,
      );
    }
  });

  test(`${themeName} theme soft badge and status pairs meet WCAG 2.2 AA (>= 4.5:1)`, () => {
    for (const [fgName, softBgName] of softBadgePairs) {
      const fg = parseColor(tokens.get(fgName), `${themeName} ${fgName}`);
      const softBg = parseColor(tokens.get(softBgName), `${themeName} ${softBgName}`);
      for (const baseName of softBaseSurfaces) {
        const base = parseColor(tokens.get(baseName), `${themeName} ${baseName}`);
        const composited = compositeOver(softBg, base);
        const ratio = contrastRatio(fg, composited);
        assert.ok(
          ratio >= MIN_CONTRAST,
          `${themeName} ${fgName} on ${softBgName} over ${baseName} contrast ${ratio.toFixed(2)}:1 is below ${MIN_CONTRAST}:1`,
        );
      }
    }
  });

  test(`${themeName} theme primary and danger buttons meet WCAG 2.2 AA at rest and hover`, () => {
    const buttonPairs = [
      ["--accent-ink", "--accent"],
      ["--danger-ink", "--danger-bg"],
    ];

    for (const [inkName, bgName] of buttonPairs) {
      const ink = parseColor(tokens.get(inkName), `${themeName} ${inkName}`);
      const bg = parseColor(tokens.get(bgName), `${themeName} ${bgName}`);
      const restRatio = contrastRatio(ink, bg);
      assert.ok(
        restRatio >= MIN_CONTRAST,
        `${themeName} ${inkName} on ${bgName} at rest contrast ${restRatio.toFixed(2)}:1 is below ${MIN_CONTRAST}:1`,
      );

      const hoverBg = applyBrightness(bg, 1.08);
      const hoverRatio = contrastRatio(ink, hoverBg);
      assert.ok(
        hoverRatio >= MIN_CONTRAST,
        `${themeName} ${inkName} on ${bgName} hover (brightness 1.08) contrast ${hoverRatio.toFixed(2)}:1 is below ${MIN_CONTRAST}:1`,
      );
    }
  });

  test(`${themeName} theme preserves three-tier text luminance hierarchy`, () => {
    const l1 = relativeLuminance(parseColor(tokens.get("--text"), `${themeName} --text`));
    const l2 = relativeLuminance(parseColor(tokens.get("--text-2"), `${themeName} --text-2`));
    const l3 = relativeLuminance(parseColor(tokens.get("--text-3"), `${themeName} --text-3`));
    if (themeName === "dark") {
      assert.ok(l1 > l2 && l2 > l3, `dark theme text hierarchy should satisfy --text > --text-2 > --text-3`);
    } else {
      assert.ok(l1 < l2 && l2 < l3, `light theme text hierarchy should satisfy --text < --text-2 < --text-3`);
    }
  });
}

test(".btn-danger uses --danger-bg and --danger-ink tokens", () => {
  const restRule = css.match(/\.btn-danger\s*\{([^}]+)\}/);
  const hoverRule = css.match(/\.btn-danger:hover:not\(:disabled\)\s*\{([^}]+)\}/);
  assert.ok(restRule, "expected .btn-danger rule");
  assert.ok(hoverRule, "expected .btn-danger:hover:not(:disabled) rule");
  assert.match(restRule[1], /border-color:\s*var\(--danger-bg\)/);
  assert.match(restRule[1], /background:\s*var\(--danger-bg\)/);
  assert.match(restRule[1], /color:\s*var\(--danger-ink\)/);
  assert.match(hoverRule[1], /border-color:\s*var\(--danger-bg\)/);
  assert.match(hoverRule[1], /background:\s*var\(--danger-bg\)/);
});
