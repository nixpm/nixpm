{ mkPackage, ... }:
mkPackage {
  pname = "strcase";
  version = "1.0.0";
  ecosystem = "rust";
  src = ./src;

  config = {
    crateName = "strcase";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Zero-dependency Rust string case conversion crate (v1)";
    license = "MIT";
  };
}
