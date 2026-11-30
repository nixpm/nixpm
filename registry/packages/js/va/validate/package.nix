{ mkPackage, ... }:
mkPackage {
  pname = "validate";
  version = "1.3.0";
  ecosystem = "js";
  src = ./src;

  config = {
    packageName = "@nixpm/validate";
    moduleType = "module";
    typescript = true;
    entry = "index.js";
    types = "index.d.ts";
  };

  meta = {
    description = "Lightweight runtime TypeScript schema validator (@nixpm/validate)";
    license = "MIT";
  };
}
