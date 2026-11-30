{ mkPackage, ... }:
mkPackage {
  pname = "ansi-colors";
  version = "1.2.0";
  ecosystem = "js";
  src = ./src;

  config = {
    packageName = "ansi-colors";
    moduleType = "module";
    entry = "index.mjs";
    types = "index.d.ts";
  };

  meta = {
    description = "Zero-dependency ANSI terminal color styling utilities (v1)";
    license = "MIT";
  };
}
