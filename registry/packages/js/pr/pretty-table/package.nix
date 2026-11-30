{ mkPackage, ... }:
mkPackage {
  pname = "pretty-table";
  version = "1.0.0";
  ecosystem = "js";
  src = ./src;

  # Depends on ansi-colors v2 slot under the canonical import name "ansi-colors"!
  # Proves diamond dependency coexistence alongside logfmt (which uses ansi-colors v1).
  deps = [
    {
      name = "ansi-colors_2";
      alias = "ansi-colors";
    }
  ];

  config = {
    packageName = "pretty-table";
    moduleType = "module";
    typescript = true;
    entry = "index.js";
    types = "index.d.ts";
  };

  meta = {
    description = "TypeScript ASCII table renderer pre-compiled via Nix (uses ansi-colors v2)";
    license = "MIT";
  };
}
