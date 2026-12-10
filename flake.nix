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

          # Deterministic zero-dependency WebAssembly evaluator accelerator for
          # `nixpm.lib.{go,js,rust}` (`builtins.wasm`, zero IFD via checked-in `nix/nixpm-eval.wasm`).
          nixpm-eval-wasm = pkgs.stdenv.mkDerivation {
            pname = "nixpm-eval-wasm";
            version = "0.1.0";
            src = ./nix/wasm;
            nativeBuildInputs = [ pkgs.rustc pkgs.lld ];
            dontConfigure = true;
            doCheck = true;

            buildPhase = ''
              rustc --edition 2021 \
                --target wasm32-unknown-unknown \
                --crate-type cdylib \
                -D warnings \
                -C opt-level=3 \
                -C lto=fat \
                -C codegen-units=1 \
                -C strip=symbols \
                --remap-path-prefix="$PWD=/src" \
                nixpm_eval.rs \
                -o nixpm-eval.wasm
            '';

            checkPhase = ''
              rustc --edition 2021 --test -D warnings nixpm_eval.rs -o nixpm-eval-tests
              ./nixpm-eval-tests
            '';

            installPhase = ''
              cp nixpm-eval.wasm "$out"
            '';
          };
        in
        {
          default = nixpm;
          inherit nixpm nixpm-eval-wasm;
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

      checks = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          nixpm-build-and-unit-tests = self.packages.${system}.nixpm;
          nixpm-eval-wasm-sync = pkgs.runCommand "nixpm-eval-wasm-sync" { } ''
            if ! cmp -s "${self.packages.${system}.nixpm-eval-wasm}" "${./nix/nixpm-eval.wasm}"; then
              echo "ERROR: nix/nixpm-eval.wasm is out of sync with nix/wasm/nixpm_eval.rs!" >&2
              echo "Rebuild with: cp \$(nix build .#nixpm-eval-wasm --no-link --print-out-paths) nix/nixpm-eval.wasm && chmod 644 nix/nixpm-eval.wasm" >&2
              exit 1
            fi
            echo "ok" > "$out"
          '';
        }
      );
    };
}
