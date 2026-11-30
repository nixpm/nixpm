{
  description = "nixpm-registry — Universal shared Git package registry for JS, Go, Rust (and all languages), built and binary-cached via Nix";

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
      # Per-system structured package sets:
      #   registry.<system>.js.<pkg>
      #   registry.<system>.go.<pkg>
      #   registry.<system>.rust.<pkg>
      registry = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        reg.packageSets
      );

      # Pure-eval package catalog for `nixpm search` & `nixpm info`
      catalog = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        reg.catalog
      );

      # Pinned compiler toolchains cryptographically coupled to the binary cache ABI
      toolchains = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        reg.toolchains
      );

      toolchainPackages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        reg.toolchainPackages
      );

      # Flat `packages.<system>` exposure following standard flake conventions:
      #   packages.<system>."js/<name>"
      #   packages.<system>."go/<name>"
      #   packages.<system>."rust/<name>"
      #   packages.<system>."toolchain/<name>"
      #   packages.<system>.all  (builds the entire registry into the binary cache!)
      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          inherit (pkgs) lib;
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
          flattened = lib.foldl' (acc: x: acc // x) { } (
            lib.mapAttrsToList (
              eco: pkgSet:
              lib.mapAttrs' (name: drv: lib.nameValuePair "${eco}/${name}" drv) pkgSet
            ) reg.packageSets
          );
          tcFlat = lib.mapAttrs' (
            name: drv: lib.nameValuePair "toolchain/${name}" drv
          ) reg.toolchainPackages;
          allDrvs = builtins.attrValues flattened ++ builtins.attrValues reg.toolchainPackages;
        in
        flattened
        // tcFlat
        // {
          # Meta-target for Hydra / CI to populate the shared binary cache in one command!
          all = pkgs.linkFarm "nixpm-registry-all" (
            lib.mapAttrsToList (name: drv: {
              name = builtins.replaceStrings [ "/" ] [ "-" ] name;
              path = drv;
            }) flattened
          );
        }
      );

      # `nix flake check` verifies EVERY package in the registry builds hermetically!
      checks = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          inherit (pkgs) lib;
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        lib.foldl' (acc: x: acc // x) { } (
          lib.mapAttrsToList (
            eco: pkgSet:
            lib.mapAttrs' (name: drv: lib.nameValuePair "${eco}-${name}" drv) pkgSet
          ) reg.packageSets
        )
      );

      # Export raw package.nix file paths per ecosystem so other registries/projects
      # can cherry-pick individual package definitions into surgical DAG overrides!
      packageFiles =
        let
          pkgs = nixpkgs.legacyPackages.x86_64-linux;
          reg = import ./lib/registry.nix {
            inherit pkgs;
            packagesRoot = ./pkg;
          };
        in
        reg.discoveredFiles;

      # Export the universal builder lib for overlays, surgical overrides, and custom registries
      lib = {
        loadRegistry =
          {
            pkgs,
            packagesRoot,
            overrides ? { },
          }:
          import ./lib/registry.nix { inherit pkgs packagesRoot overrides; };

        # Evaluate this registry snapshot with surgical per-package overrides
        # (rebuilding ONLY the overridden package + its reverse-dependency cone
        # under this registry's exact compiler toolchain ABI!).
        loadWithOverrides =
          {
            system,
            overrides ? { },
          }:
          import ./lib/registry.nix {
            pkgs = nixpkgs.legacyPackages.${system};
            packagesRoot = ./pkg;
            inherit overrides;
          };
      };
    };
}
