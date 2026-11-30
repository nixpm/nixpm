import { API_VERSION, paint, stripAnsi } from "ansi-colors";

export interface TableOptions {
  colorHeader?: boolean;
}

export function colorLibVersion(): string {
  return API_VERSION;
}

export function renderTable(
  headers: string[],
  rows: string[][],
  options: TableOptions = {}
): string {
  const widths = headers.map((h, i) => {
    const cellWidths = rows.map((r) => stripAnsi(r[i] ?? "").length);
    return Math.max(stripAnsi(h).length, ...cellWidths);
  });

  const pad = (text: string, width: number): string => {
    const visible = stripAnsi(text).length;
    return text + " ".repeat(Math.max(0, width - visible));
  };

  const sep = "+-" + widths.map((w) => "-".repeat(w)).join("-+-") + "-+";
  const formatRow = (cells: string[], highlight = false): string =>
    "| " +
    cells
      .map((c, i) => {
        const padded = pad(c ?? "", widths[i]);
        return highlight ? paint("bold", paint("cyan", padded)) : padded;
      })
      .join(" | ") +
    " |";

  const lines = [sep, formatRow(headers, Boolean(options.colorHeader)), sep];
  for (const row of rows) {
    lines.push(formatRow(row, false));
  }
  lines.push(sep);
  return lines.join("\n");
}
