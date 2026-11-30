{ mkPackage, ... }:
mkPackage {
  pname = "hashutil";
  version = "1.1.0";
  ecosystem = "go";
  src = ./src;

  config = {
    importPath = "nixpm.dev/hashutil";
    packageName = "hashutil";
  };

  meta = {
    description = "Content-addressing hash and short digest helpers for Go";
    license = "MIT";
  };
}
