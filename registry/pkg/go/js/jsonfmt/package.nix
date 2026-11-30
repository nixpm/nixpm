{ mkPackage, ... }:
mkPackage {
  pname = "jsonfmt";
  version = "1.0.0";
  ecosystem = "go";
  src = ./src;
  deps = [ "strutil" ];

  config = {
    importPath = "nixpm.dev/jsonfmt";
    packageName = "jsonfmt";
  };

  meta = {
    description = "Canonical snake_case JSON encoder depending on nixpm.dev/strutil";
    license = "MIT";
  };
}
