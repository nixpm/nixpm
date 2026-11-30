{ mkPackage, ... }:
mkPackage {
  pname = "badge";
  version = "1.0.0";
  ecosystem = "rust";
  src = ./src;

  # Uses strcase_2 (v2) aliased as `strcase` — coexists cleanly with slugify (strcase v1)!
  deps = [
    {
      name = "strcase_2";
      alias = "strcase";
    }
  ];

  config = {
    crateName = "badge";
    edition = "2021";
    entry = "lib.rs";
  };

  meta = {
    description = "Status badge renderer using strcase v2 (proves diamond deps in rustc)";
    license = "MIT";
  };
}
