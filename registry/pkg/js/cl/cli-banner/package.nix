{ mkPackage, ... }:
mkPackage {
  pname = "cli-banner";
  version = "1.0.0";
  ecosystem = "js";
  src = ./src;
  deps = [ "ansi-colors" ];

  config = {
    packageName = "cli-banner";
    moduleType = "module";
    entry = "index.mjs";
    types = "index.d.ts";
    bin = {
      nixpm-banner = "cli.mjs";
    };
  };

  meta = {
    description = "Terminal banner renderer with library API and CLI executable";
    license = "MIT";
  };
}
