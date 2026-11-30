import { bold, cyan } from "ansi-colors";

export function banner(title, { color = false } = {}) {
  const border = "=".repeat(title.length + 4);
  const inner = `| ${title} |`;
  const lines = [border, inner, border];
  return color ? lines.map((l) => bold(cyan(l))).join("\n") : lines.join("\n");
}
