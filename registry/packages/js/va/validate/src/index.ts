export interface Schema<T> {
  parse(input: unknown): T;
}

export function string(opts: { minLength?: number } = {}): Schema<string> {
  return {
    parse(input: unknown): string {
      if (typeof input !== "string") {
        throw new TypeError(`Expected string, got ${typeof input}`);
      }
      if (opts.minLength !== undefined && input.length < opts.minLength) {
        throw new RangeError(`Expected string of length >= ${opts.minLength}`);
      }
      return input;
    },
  };
}

export function number(opts: { min?: number; max?: number } = {}): Schema<number> {
  return {
    parse(input: unknown): number {
      if (typeof input !== "number" || Number.isNaN(input)) {
        throw new TypeError(`Expected finite number, got ${typeof input}`);
      }
      if (opts.min !== undefined && input < opts.min) {
        throw new RangeError(`Expected number >= ${opts.min}`);
      }
      if (opts.max !== undefined && input > opts.max) {
        throw new RangeError(`Expected number <= ${opts.max}`);
      }
      return input;
    },
  };
}

export function object<T extends Record<string, Schema<any>>>(
  shape: T
): Schema<{ [K in keyof T]: T[K] extends Schema<infer U> ? U : never }> {
  return {
    parse(input: unknown) {
      if (typeof input !== "object" || input === null || Array.isArray(input)) {
        throw new TypeError("Expected non-null object");
      }
      const record = input as Record<string, unknown>;
      const out: Record<string, unknown> = {};
      for (const [key, schema] of Object.entries(shape)) {
        try {
          out[key] = schema.parse(record[key]);
        } catch (err) {
          throw new Error(`Field '${key}': ${(err as Error).message}`);
        }
      }
      return out as { [K in keyof T]: T[K] extends Schema<infer U> ? U : never };
    },
  };
}
