{ mkPackage, ... }:
mkPackage {
  pname = "slugify";
  version = "1.2.0";
  ecosystem = "rust";
  src = ./src;
  deps = [
    "strcase"
    "hexutil"
  ];

  config = {
    crateName = "slugify";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Deterministic URL slug + content-hash generator (uses strcase v1)";
    license = "MIT";
  };
}
