import { API_VERSION, cyan, green, yellow, red, bold } from "ansi-colors";

export function colorLibVersion() {
  return API_VERSION;
}

function escapeVal(v) {
  const s = String(v);
  if (/[\s"=]/.test(s) || s === "") {
    return `"${s.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`;
  }
  return s;
}

export function formatRecord(level, fields, { color = false } = {}) {
  const parts = [];
  const lvl = String(level).toLowerCase();
  if (color) {
    const colorize =
      lvl === "error" ? red : lvl === "warn" ? yellow : lvl === "info" ? green : cyan;
    parts.push(`${bold("level")}=${colorize(lvl)}`);
  } else {
    parts.push(`level=${lvl}`);
  }
  for (const [k, v] of Object.entries(fields)) {
    if (v === undefined || v === null) continue;
    const key = color ? cyan(k) : k;
    parts.push(`${key}=${escapeVal(v)}`);
  }
  return parts.join(" ");
}

export function parseLine(line) {
  const result = {};
  const re = /([a-zA-Z0-9_.-]+)=(?:"((?:\\.|[^"])*)"|([^\s]*))/g;
  let m;
  while ((m = re.exec(line)) !== null) {
    result[m[1]] = m[2] !== undefined ? m[2].replace(/\\"/g, '"').replace(/\\\\/g, "\\") : m[3];
  }
  return result;
}
