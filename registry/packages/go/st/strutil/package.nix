{ mkPackage, ... }:
mkPackage {
  pname = "strutil";
  version = "1.0.0";
  ecosystem = "go";
  src = ./src;

  config = {
    importPath = "nixpm.dev/strutil";
    packageName = "strutil";
  };

  meta = {
    description = "Pure Go string formatting and slugification utilities";
    license = "MIT";
  };
}
