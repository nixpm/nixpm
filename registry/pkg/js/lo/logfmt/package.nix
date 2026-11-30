{ mkPackage, ... }:
mkPackage {
  pname = "logfmt";
  version = "1.1.0";
  ecosystem = "js";
  src = ./src;
  deps = [ "ansi-colors" ];

  config = {
    packageName = "logfmt";
    moduleType = "module";
    entry = "index.mjs";
    types = "index.d.ts";
  };

  meta = {
    description = "Structured logfmt formatter and parser using ansi-colors v1";
    license = "MIT";
  };
}
