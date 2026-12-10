{
  description = "nixpm/registry — Ultra-compact universal shared Git package registry for JS, Go, and Rust, built and binary-cached via Nix";

  inputs = {
    nixpkgs.url = "https://flakehub.com/f/DeterminateSystems/nixpkgs-weekly/0.1";
    nix2container = {
      url = "github:nlewo/nix2container";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    { self, nixpkgs, nix2container }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;
      loadFor =
        system:
        import ./lib/registry.nix {
          pkgs = nixpkgs.legacyPackages.${system};
          pkgRoot = ./pkg;
          srcRoot = ./src;
        };
      loadForTracks =
        system: toolchainTracks:
        import ./lib/registry.nix {
          pkgs = nixpkgs.legacyPackages.${system};
          pkgRoot = ./pkg;
          srcRoot = ./src;
          indexFile = ./index.json;
          inherit toolchainTracks;
        };
      metaDoc = builtins.fromJSON (builtins.readFile ./meta.json);
    in
    {
      # Registry schema metadata (allows nixpm CLI to feature-detect v3+ capabilities & toolchain tracks in pure Nix)
      meta = metaDoc;

      # Per-system structured package sets:
      #   registry.<system>.js.<pkg>
      #   registry.<system>.go.<pkg>
      #   registry.<system>.rust.<pkg>
      registry = forAllSystems (system: (loadFor system).packageSets);

      # Pure-eval package catalog for `nixpm search` & `nixpm info`
      catalog = forAllSystems (system: (loadFor system).catalog);

      # Pinned compiler toolchains cryptographically coupled to the binary cache ABI
      toolchains = forAllSystems (system: (loadFor system).toolchains);

      toolchainPackages = forAllSystems (system: (loadFor system).toolchainPackages);

      # Multi-version compiler/runtime tracks (zero invalidation of default packages.<system>):
      #   tracks.<system>.go."1.26".{packages, toolchainPackages, toolchains, all}
      #   tracks.<system>.go."1.27".{packages, toolchainPackages, toolchains, all}
      #   tracks.<system>.node."24".nodejs / tracks.<system>.node."26".nodejs
      #   tracks.<system>.typescript."7".typescript
      #   tracks.<system>.rust."1.99".{packages, toolchainPackages, toolchains, all}
      tracks = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          inherit (pkgs) lib;
          defaultReg = loadFor system;
          mkEcoTrack =
            eco: trackName: reg:
            let
              ecoPkgs = lib.mapAttrs' (
                name: drv: lib.nameValuePair "${eco}/${name}" drv
              ) reg.packageSets.${eco};
            in
            {
              packages = ecoPkgs;
              toolchainPackages = reg.toolchainPackages;
              toolchains = reg.toolchains.${eco};
              all = pkgs.linkFarm "nixpm-registry-${eco}-${trackName}-all" (
                lib.mapAttrsToList (name: drv: {
                  name = builtins.replaceStrings [ "/" ] [ "-" ] name;
                  path = drv;
                }) ecoPkgs
              );
            };
          goMeta = (metaDoc.toolchains or { }).go or { default = "1.27"; tracks = { "1.27" = { }; }; };
          rustMeta = (metaDoc.toolchains or { }).rust or { default = "1.99"; tracks = { "1.99" = { }; }; };
          nodeMeta = (metaDoc.toolchains or { }).node or { default = "24"; tracks = { "24" = { }; }; };
          tsMeta = (metaDoc.toolchains or { }).typescript or { default = "7"; tracks = { "7" = { }; }; };
        in
        {
          go = lib.mapAttrs (
            trackName: _:
            let
              reg =
                if trackName == (goMeta.default or "") then
                  defaultReg
                else
                  loadForTracks system { go = trackName; };
            in
            mkEcoTrack "go" trackName reg
          ) (goMeta.tracks or { });

          rust = lib.mapAttrs (
            trackName: _:
            let
              reg =
                if trackName == (rustMeta.default or "") then
                  defaultReg
                else
                  loadForTracks system { rust = trackName; };
            in
            mkEcoTrack "rust" trackName reg
          ) (rustMeta.tracks or { });

          node = lib.mapAttrs (
            trackName: spec:
            let
              nodePkg =
                if trackName == (nodeMeta.default or "") then
                  defaultReg.toolchainPackages.nodejs
                else
                  defaultReg.ecosystems.js.mkNodejsPackage pkgs.${spec.attr};
            in
            {
              nodejs = nodePkg;
            }
          ) (nodeMeta.tracks or { });

          typescript = lib.mapAttrs (
            trackName: spec:
            let
              tsPkg =
                if trackName == (tsMeta.default or "") then
                  defaultReg.toolchainPackages.typescript
                else
                  pkgs.${spec.attr};
            in
            {
              typescript = tsPkg;
            }
          ) (tsMeta.tracks or { });

          js = {
            all = pkgs.linkFarm "nixpm-registry-js-all" (
              lib.mapAttrsToList (name: drv: {
                name = builtins.replaceStrings [ "/" ] [ "-" ] "js/${name}";
                path = drv;
              }) defaultReg.packageSets.js
            );
          };
        }
      );

      # Pinned nixpkgs & nix2container (for zero-tarball layered OCI images via `nixpm package --oci`)
      pkgs = nixpkgs.legacyPackages;
      nix2container = forAllSystems (system: nix2container.packages.${system}.nix2container);

      # Flat `packages.<system>` exposure following standard flake conventions:
      #   packages.<system>."js/<name>"
      #   packages.<system>."go/<name>"
      #   packages.<system>."rust/<name>"
      #   packages.<system>."toolchain/<name>"
      #   packages.<system>.all
      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          inherit (pkgs) lib;
          reg = loadFor system;
          flattened = lib.foldl' (acc: x: acc // x) { } (
            lib.mapAttrsToList (
              eco: pkgSet:
              lib.mapAttrs' (name: drv: lib.nameValuePair "${eco}/${name}" drv) pkgSet
            ) reg.packageSets
          );
          tcFlat = lib.mapAttrs' (
            name: drv: lib.nameValuePair "toolchain/${name}" drv
          ) reg.toolchainPackages;
        in
        flattened
        // tcFlat
        // {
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
          reg = loadFor system;
        in
        lib.foldl' (acc: x: acc // x) { } (
          lib.mapAttrsToList (
            eco: pkgSet:
            lib.mapAttrs' (name: drv: lib.nameValuePair "${eco}-${name}" drv) pkgSet
          ) reg.packageSets
        )
      );

      # Export compact normalized package specs per ecosystem so other projects/registries
      # can cherry-pick individual packages into surgical DAG overrides!
      packageSpecs = (loadFor "x86_64-linux").discoveredSpecs;

      # Export the universal builder lib for overlays, surgical overrides, and custom registries
      lib = {
        loadRegistry =
          {
            pkgs,
            pkgRoot,
            srcRoot ? (pkgRoot + "/../src"),
            overrides ? { },
          }:
          import ./lib/registry.nix { inherit pkgs pkgRoot srcRoot overrides; };

        # Evaluate this registry snapshot with surgical per-package overrides
        # (rebuilding ONLY the overridden package + its reverse-dependency cone
        # under this registry's exact compiler toolchain ABI!).
        loadWithOverrides =
          {
            system,
            overrides ? { },
            sourceMirrors ? [ ],
            toolchainTracks ? { },
          }:
          import ./lib/registry.nix {
            pkgs = nixpkgs.legacyPackages.${system};
            pkgRoot = ./pkg;
            srcRoot = ./src;
            indexFile = ./index.json;
            inherit overrides sourceMirrors toolchainTracks;
          };
      };
    };
}
