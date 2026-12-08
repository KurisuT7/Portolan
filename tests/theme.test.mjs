import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { parseThemePreference, resolveTheme, themeBootScript, themeStorageKey } from "../app/lib/theme.ts";

const globalsCss = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

function parseTokenBlock(css, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = css.match(new RegExp(`${escaped}\\s*\\{([\\s\\S]*?)\\}`));
  assert.ok(match, `expected CSS block for ${selector}`);
  const tokens = {};
  for (const [, name, value] of match[1].matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/gi)) {
    tokens[name] = value.trim();
  }
  return tokens;
}

function resolveHexToken(tokens, name, seen = new Set()) {
  assert.ok(!seen.has(name), `cyclic CSS variable reference for ${name}`);
  seen.add(name);
  const raw = tokens[name];
  assert.ok(raw, `missing CSS variable ${name}`);
  if (/^#[0-9a-f]{6}$/i.test(raw)) return raw;
  const ref = raw.match(/^var\((--[a-z0-9-]+)\)$/i);
  assert.ok(ref, `expected hex or var() token for ${name}, got ${raw}`);
  return resolveHexToken(tokens, ref[1], seen);
}

function relativeLuminance(hex) {
  const value = parseInt(hex.slice(1), 16);
  const channels = [(value >> 16) & 255, (value >> 8) & 255, value & 255].map((channel) => {
    const srgb = channel / 255;
    return srgb <= 0.03928 ? srgb / 12.92 : ((srgb + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2];
}

function contrastRatio(foreground, background) {
  const lighter = Math.max(relativeLuminance(foreground), relativeLuminance(background));
  const darker = Math.min(relativeLuminance(foreground), relativeLuminance(background));
  return (lighter + 0.05) / (darker + 0.05);
}

function applyBrightness(hex, factor) {
  const value = parseInt(hex.slice(1), 16);
  const channels = [(value >> 16) & 255, (value >> 8) & 255, value & 255].map((channel) =>
    Math.min(255, Math.round(channel * factor)),
  );
  return `#${channels.map((channel) => channel.toString(16).padStart(2, "0")).join("")}`;
}

function findRuleBody(css, selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const match = css.match(new RegExp(`(?:^|\\n)${escaped}\\s*\\{([^}]*)\\}`));
  assert.ok(match, `expected CSS rule for ${selector}`);
  return match[1];
}

test("the theme follows the system unless a choice is stored", () => {
  assert.equal(parseThemePreference("light"), "light");
  assert.equal(parseThemePreference("blue"), "system");
  assert.equal(parseThemePreference(null), "system");
  assert.equal(resolveTheme("system", true), "light");
  assert.equal(resolveTheme("system", false), "dark");
  assert.equal(resolveTheme("dark", true), "dark");

  for (const [stored, prefersLight, expected] of [["light", false, "light"], ["dark", true, "dark"], [null, true, "light"], ["x", false, "dark"]]) {
    const attributes = {};
    const context = {
      localStorage: { getItem: (key) => (key === themeStorageKey ? stored : null) },
      matchMedia: () => ({ matches: prefersLight }),
      document: { documentElement: { setAttribute: (name, value) => { attributes[name] = value; } } },
    };
    new Function("localStorage", "matchMedia", "document", themeBootScript)(context.localStorage, context.matchMedia, context.document);
    assert.equal(attributes["data-theme"], expected);
  }
});

test("theme tokens meet WCAG 2.1 AA contrast and light-surface selectors use --accent-text", () => {
  const darkTokens = parseTokenBlock(globalsCss, ":root");
  const lightTokens = { ...darkTokens, ...parseTokenBlock(globalsCss, ':root[data-theme="light"]') };

  const contrastChecks = [
    ["light --accent-text on --card", resolveHexToken(lightTokens, "--accent-text"), resolveHexToken(lightTokens, "--card"), 4.5],
    ["light --accent-text on --bg", resolveHexToken(lightTokens, "--accent-text"), resolveHexToken(lightTokens, "--bg"), 4.5],
    ["dark --accent-text on --card", resolveHexToken(darkTokens, "--accent-text"), resolveHexToken(darkTokens, "--card"), 4.5],
    ["dark --accent-text on --bg", resolveHexToken(darkTokens, "--accent-text"), resolveHexToken(darkTokens, "--bg"), 4.5],
    ["dark --text-3 on --bg-2", resolveHexToken(darkTokens, "--text-3"), resolveHexToken(darkTokens, "--bg-2"), 4.5],
    ["dark --text-3 on --card", resolveHexToken(darkTokens, "--text-3"), resolveHexToken(darkTokens, "--card"), 4.5],
    ["dark --text-3 on --card-2", resolveHexToken(darkTokens, "--text-3"), resolveHexToken(darkTokens, "--card-2"), 4.5],
    ["light --text-3 on --bg-2", resolveHexToken(lightTokens, "--text-3"), resolveHexToken(lightTokens, "--bg-2"), 4.5],
    ["light --text-3 on --card", resolveHexToken(lightTokens, "--text-3"), resolveHexToken(lightTokens, "--card"), 4.5],
    ["light --text-3 on --card-2", resolveHexToken(lightTokens, "--text-3"), resolveHexToken(lightTokens, "--card-2"), 4.5],
    ["dark .btn-danger text at rest", "#ffffff", resolveHexToken(darkTokens, "--bad-bg"), 4.5],
    ["dark .btn-danger text on hover", "#ffffff", applyBrightness(resolveHexToken(darkTokens, "--bad-bg"), 1.08), 4.5],
    ["light .btn-danger text at rest", "#ffffff", resolveHexToken(lightTokens, "--bad-bg"), 4.5],
    ["light .btn-danger text on hover", "#ffffff", applyBrightness(resolveHexToken(lightTokens, "--bad-bg"), 1.08), 4.5],
  ];

  for (const [label, foreground, background, minimum] of contrastChecks) {
    const ratio = contrastRatio(foreground, background);
    assert.ok(
      ratio >= minimum,
      `expected ${label} (${foreground} on ${background}) contrast >= ${minimum}:1, got ${ratio.toFixed(2)}:1`,
    );
  }

  for (const selector of [
    ".card-link:focus-visible::after",
    ".route-end > a:hover",
    ".chart-fill-top",
    ".chart-fill-bottom",
    ".chart-line",
    ".chart-dot",
    ".chart-cursor circle",
  ]) {
    const body = findRuleBody(globalsCss, selector);
    assert.match(body, /var\(--accent-text\)/, `expected ${selector} to use var(--accent-text)`);
    assert.doesNotMatch(body, /var\(--accent\)/, `expected ${selector} not to use var(--accent)`);
  }

  for (const selector of [".btn-danger", ".btn-danger:hover:not(:disabled)"]) {
    const body = findRuleBody(globalsCss, selector);
    assert.match(body, /border-color:\s*var\(--bad-bg\)/, `expected ${selector} border-color to use var(--bad-bg)`);
    assert.match(body, /background:\s*var\(--bad-bg\)/, `expected ${selector} background to use var(--bad-bg)`);
  }
});
