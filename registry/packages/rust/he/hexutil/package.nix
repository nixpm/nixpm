{ mkPackage, ... }:
mkPackage {
  pname = "hexutil";
  version = "1.0.0";
  ecosystem = "rust";
  src = ./src;

  config = {
    crateName = "hexutil";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Pure Rust hex encoding and FNV-1a digest helpers";
    license = "MIT";
  };
}
