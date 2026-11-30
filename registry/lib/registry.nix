# Universal Sharded Registry Loader (nixpkgs `pkgs/by-name` model for ALL languages)
#
# Directory convention:
#   pkg/<ecosystem>/<two-char-prefix>/<package-name>/package.nix
#
# Authors submit a single `package.nix` in their package's shard directory.
# No central index file to edit -> zero merge conflicts across thousands of PRs!
{ pkgs, packagesRoot, overrides ? { } }:

let
  inherit (pkgs) lib;

  ecosystems = {
    js = import ./ecosystems/js.nix { inherit pkgs; };
    go = import ./ecosystems/go.nix { inherit pkgs; };
    rust = import ./ecosystems/rust.nix { inherit pkgs; };
  };

  mkPkgLib = import ./mkPackage.nix { inherit pkgs ecosystems; };

  # Discover all packages under pkg/<ecosystem>/<prefix>/<name>/package.nix
  discoverEcosystem =
    eco:
    let
      ecoDir = packagesRoot + "/${eco}";
    in
    if !builtins.pathExists ecoDir then
      { }
    else
      let
        prefixes = lib.filterAttrs (_: t: t == "directory") (builtins.readDir ecoDir);
        loadPrefix =
          prefix: _:
          let
            prefixDir = ecoDir + "/${prefix}";
            entries = lib.filterAttrs (_: t: t == "directory") (builtins.readDir prefixDir);
          in
          lib.mapAttrs (
            name: _:
            let
              expectedPrefix = lib.toLower (builtins.substring 0 2 name);
              pkgFile = prefixDir + "/${name}/package.nix";
            in
            assert lib.assertMsg (prefix == expectedPrefix)
              "nixpm-registry: package '${eco}/${name}' must live under shard '${expectedPrefix}/', found '${prefix}/'";
            assert lib.assertMsg (builtins.pathExists pkgFile)
              "nixpm-registry: missing ${toString pkgFile}";
            pkgFile
          ) entries;
      in
      lib.foldl' (acc: attrs: acc // attrs) { } (lib.attrValues (lib.mapAttrs loadPrefix prefixes));

  discoveredFiles = lib.genAttrs (builtins.attrNames ecosystems) discoverEcosystem;

  # Merge surgical per-package overrides (each entry is a path to a package.nix
  # file from another registry pin or a local patch directory).
  # Because overrides replace entries BEFORE the fixpoint, only the affected
  # package and its reverse-dependency cone rebuild — everything else stays
  # 100% binary-cache hit under the primary toolchain ABI!
  effectiveFiles = lib.mapAttrs (
    eco: files:
    files // (overrides.${eco} or { })
  ) discoveredFiles;

  # Fixpoint across all ecosystems so packages resolve dependencies declaratively by name
  packageSets = lib.fix (
    self:
    let
      mkPackage = mkPkgLib.mkPackageForSet self;
    in
    lib.mapAttrs (
      eco: files:
      lib.mapAttrs (
        name: pkgFile:
        import pkgFile {
          inherit mkPackage pkgs lib;
          packages = self;
        }
      ) files
    ) effectiveFiles
  );

  # Lightweight pure-eval catalog (never forces derivation builds; instant for `nixpm search`)
  catalog = lib.mapAttrs (
    eco: pkgSet:
    lib.mapAttrs (
      name: drv:
      let
        nx = drv.passthru.nixpm;
      in
      {
        id = "${eco}/${name}@${drv.version}";
        inherit name;
        ecosystem = eco;
        version = drv.version;
        description = nx.description or "";
        license = nx.license or "";
        defaultAlias = nx.defaultAlias or name;
        binaries = nx.binaries or [ ];
      }
      // lib.optionalAttrs (eco == "js") {
        packageName = nx.importName or name;
      }
      // lib.optionalAttrs (eco == "go") {
        importPath = nx.importPath;
      }
      // lib.optionalAttrs (eco == "rust") {
        crateName = nx.crateName;
        crateType = nx.crateType;
        edition = nx.edition;
      }
    ) pkgSet
  ) packageSets;

  # Pinned toolchains matching the exact ABI of the pre-compiled binary cache!
  toolchains = {
    js = ecosystems.js.toolchainInfo;
    go = ecosystems.go.toolchainInfo;
    rust = ecosystems.rust.toolchainInfo;
  };

  # Convenience derivation bundles so `nix build` can realize toolchains cleanly
  toolchainPackages = {
    nodejs = pkgs.nodejs;
    typescript = pkgs.typescript;
    go = pkgs.go;
    go-stdlib-cache = ecosystems.go.stdlibCache;
    rustc = pkgs.rustc;
    cc = pkgs.stdenv.cc;
  };
in
{
  inherit
    ecosystems
    packageSets
    catalog
    toolchains
    toolchainPackages
    discoveredFiles
    effectiveFiles
    ;
  writeText = pkgs.writeText;
  lib = mkPkgLib;
}
