export declare function colorLibVersion(): string;
export declare function formatRecord(
  level: string,
  fields: Record<string, string | number | boolean | null | undefined>,
  options?: { color?: boolean }
): string;
export declare function parseLine(line: string): Record<string, string>;
