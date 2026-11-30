{ mkPackage, ... }:
mkPackage {
  pname = "derive-greet";
  version = "1.0.0";
  ecosystem = "rust";
  src = ./src;

  config = {
    crateName = "derive_greet";
    crateType = "proc-macro";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Pre-compiled Rust procedural macro crate (.so cached in Nix binary cache)";
    license = "MIT";
  };
}
