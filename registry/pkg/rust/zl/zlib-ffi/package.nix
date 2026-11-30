{ mkPackage, pkgs, ... }:
mkPackage {
  pname = "zlib-ffi";
  version = "1.0.0";
  ecosystem = "rust";
  src = ./src;

  # Native C library dependency from nixpkgs — unified in the exact same Nix DAG!
  nativeDeps = [ pkgs.zlib ];

  config = {
    crateName = "zlib_ffi";
    edition = "2021";
    entry = "lib.rs";
    nativeLibs = [ "z" ];
  };

  meta = {
    description = "Rust FFI wrapper over native C zlib (proves unified native+language DAG)";
    license = "MIT";
  };
}
