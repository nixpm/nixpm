export declare const API_VERSION: "2.0.0";
export type ColorName = "bold" | "dim" | "red" | "green" | "yellow" | "blue" | "magenta" | "cyan";
export declare function paint(color: ColorName, text: string): string;
export declare function tag(label: string, color?: ColorName): string;
export declare function stripAnsi(s: string): string;
