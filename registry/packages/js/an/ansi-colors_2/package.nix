{ mkPackage, ... }:
mkPackage {
  pname = "ansi-colors_2";
  version = "2.0.0";
  ecosystem = "js";
  src = ./src;

  config = {
    packageName = "ansi-colors";
    moduleType = "module";
    entry = "index.mjs";
    types = "index.d.ts";
  };

  meta = {
    description = "Zero-dependency ANSI terminal color styling utilities (v2 major slot)";
    license = "MIT";
  };
}
