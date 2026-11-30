{ mkPackage, ... }:
mkPackage {
  pname = "greetd";
  version = "1.0.0";
  ecosystem = "go";
  src = ./src;
  deps = [ "strutil" ];

  config = {
    importPath = "nixpm.dev/greetd";
    packageName = "greetd";
    bins = [
      {
        name = "greet-cli";
        dir = "cmd/greet-cli";
      }
    ];
  };

  meta = {
    description = "Greeting formatter library with pre-compiled CLI binary";
    license = "MIT";
  };
}
