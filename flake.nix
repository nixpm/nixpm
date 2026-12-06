{
  description = "nixpm — Universal Nix-backed Package Manager for JS, Go, and Rust (Zero npm, Zero Cargo, Zero GOPROXY)";

  inputs = {
    nixpkgs.url = "https://flakehub.com/f/DeterminateSystems/nixpkgs-weekly/0.1";
  };

  outputs =
    { self, nixpkgs }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;
    in
    {
      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          # Zero-dependency stdlib-only Go binary — builds offline without buildGoModule or vendorHash!
          nixpm = pkgs.stdenvNoCC.mkDerivation {
            pname = "nixpm";
            version = "0.1.0";
            src = pkgs.lib.cleanSource ./.;

            nativeBuildInputs = [ pkgs.go pkgs.removeReferencesTo ];
            dontConfigure = true;

            buildPhase = ''
              export HOME="$TMPDIR/home"
              export GOCACHE="$TMPDIR/gocache"
              export GOPATH="$TMPDIR/gopath"
              export GOPROXY=off
              export CGO_ENABLED=0
              mkdir -p "$HOME" "$GOCACHE" "$GOPATH"

              go build -trimpath -ldflags="-s -w" -o nixpm ./cmd/nixpm
            '';

            checkPhase = ''
              go test ./cmd/... ./internal/...
            '';
            doCheck = true;

            installPhase = ''
              mkdir -p "$out/bin"
              cp nixpm "$out/bin/nixpm"
              remove-references-to -t "${pkgs.go}" "$out/bin/nixpm"
            '';

            meta = {
              description = "Universal Nix-backed Package Manager (JS, Go, Rust)";
              mainProgram = "nixpm";
            };
          };
        in
        {
          default = nixpm;
          inherit nixpm;
          nixpm-go-vendor = pkgs.writeShellScriptBin "nixpm-go-vendor" ''
            exec ${nixpm}/bin/nixpm go-vendor "$@"
          '';
          nixpm-go-test = pkgs.writeShellScriptBin "nixpm-go-test" ''
            exec ${nixpm}/bin/nixpm go-test "$@"
          '';
          nixpm-go-compile = pkgs.writeShellScriptBin "nixpm-go-compile" ''
            exec ${nixpm}/bin/nixpm go-compile "$@"
          '';
          nixpm-go-closures = pkgs.writeShellScriptBin "nixpm-go-closures" ''
            exec ${nixpm}/bin/nixpm go-closures "$@"
          '';
        }
      );

      lib = {
        go = import ./nix/go.nix { inherit self nixpkgs; };
        rust = import ./nix/rust.nix { inherit self nixpkgs; };
        js = import ./nix/js.nix { inherit self nixpkgs; };
      };

      devShells = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          default = pkgs.mkShell {
            packages = [
              self.packages.${system}.nixpm
              pkgs.go
              pkgs.nodejs
              pkgs.typescript
              pkgs.rustc
              pkgs.stdenv.cc
              pkgs.jq
            ];
          };
        }
      );

      checks = forAllSystems (system: {
        nixpm-build-and-unit-tests = self.packages.${system}.nixpm;
      });
    };
}
