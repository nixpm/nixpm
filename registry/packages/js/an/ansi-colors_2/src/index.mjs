export const API_VERSION = "2.0.0";

const CODES = {
  bold: [1, 22],
  dim: [2, 22],
  red: [31, 39],
  green: [32, 39],
  yellow: [33, 39],
  blue: [34, 39],
  magenta: [35, 39],
  cyan: [36, 39],
};

export function paint(color, text) {
  const pair = CODES[color];
  if (!pair) return String(text);
  return `\x1b[${pair[0]}m${String(text)}\x1b[${pair[1]}m`;
}

export function tag(label, color = "cyan") {
  return paint(color, `[${label}]`);
}

export function stripAnsi(s) {
  return String(s).replace(/\x1b\[[0-9;]*m/g, "");
}
