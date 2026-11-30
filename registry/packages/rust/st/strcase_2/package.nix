{ mkPackage, ... }:
mkPackage {
  pname = "strcase_2";
  version = "2.0.0";
  ecosystem = "rust";
  src = ./src;

  config = {
    crateName = "strcase";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Zero-dependency Rust string case conversion crate (v2 major slot)";
    license = "MIT";
  };
}
