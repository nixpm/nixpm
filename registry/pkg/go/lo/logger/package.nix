{ mkPackage, ... }:
mkPackage {
  pname = "logger";
  version = "1.2.0";
  ecosystem = "go";
  src = ./src;
  deps = [
    "strutil"
    "hashutil"
    "jsonfmt"
  ];

  config = {
    importPath = "nixpm.dev/logger";
    packageName = "logger";
  };

  meta = {
    description = "Structured JSON logger with deterministic trace IDs (multi-hop Go DAG)";
    license = "MIT";
  };
}
