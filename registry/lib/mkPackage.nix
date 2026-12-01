# Universal Standard Package Builder (nixpm.pkg/v1)
#
# Every package in every supported language ecosystem (js, go, rust, ...) is
# authored using this single, uniform interface and produces a standardized
# store layout conforming to Universal Package ABI v1:
#
#   $out/
#   ├── nixpm-pkg.json   # Universal machine-readable manifest (schema: nixpm.pkg/v1)
#   ├── lib/             # Pre-compiled artifacts (.rlib/.so, .a, JS+.d.ts)
#   ├── src/             # Canonical source tree (IDE jump-to-def, debuginfo, vendor)
#   ├── bin/             # Optional pre-compiled executables
#   └── include/         # Optional C ABI headers (for polyglot FFI)
{ pkgs, ecosystems }:

let
  inherit (pkgs) lib;

  # Normalize a dependency entry so authors can write either:
  #   deps = [ "strcase" ];                                # resolved by name in same ecosystem
  #   deps = [ { name = "strcase_2"; alias = "strcase"; } ]; # version slot with local alias!
  #   deps = [ drv ];                                      # direct derivation (e.g. cross-ecosystem)
  normalizeDep =
    ecosystemSet: dep:
    if builtins.isString dep then
      let
        pkg =
          ecosystemSet.${dep}
            or (throw "nixpm: unknown dependency '${dep}' in package set");
      in
      {
        inherit pkg;
        name = dep;
        alias = pkg.passthru.nixpm.defaultAlias or dep;
      }
    else if builtins.isAttrs dep && dep ? type && dep.type == "derivation" then
      {
        pkg = dep;
        name = dep.passthru.nixpm.name or dep.pname;
        alias = dep.passthru.nixpm.defaultAlias or dep.pname;
      }
    else if builtins.isAttrs dep && dep ? name then
      let
        pkg =
          if dep ? pkg then
            dep.pkg
          else
            ecosystemSet.${dep.name}
              or (throw "nixpm: unknown dependency '${dep.name}' in package set");
      in
      {
        inherit pkg;
        name = dep.name;
        alias = dep.alias or (pkg.passthru.nixpm.defaultAlias or dep.name);
      }
    else
      throw "nixpm: invalid dependency specification: ${builtins.toJSON dep}";

  # Compute deduplicated transitive closure of nixpm package derivations
  # (preserving deterministic topological order: dependencies before dependents).
  collectTransitiveDeps =
    directDeps:
    let
      step =
        acc: entry:
        let
          pkg = entry.pkg;
          sub = pkg.passthru.nixpm.transitiveDeps or [ ];
          allNew = sub ++ [ pkg ];
        in
        lib.foldl' (
          a: p:
          if lib.any (x: x.outPath == p.outPath) a then a else a ++ [ p ]
        ) acc allNew;
    in
    lib.foldl' step [ ] directDeps;

  # Collect transitive native system dependencies (e.g. pkgs.zlib, pkgs.openssl)
  collectTransitiveNativeDeps =
    directNativeDeps: transitivePkgDeps:
    let
      fromDeps = lib.concatMap (p: p.passthru.nixpm.nativeDeps or [ ]) transitivePkgDeps;
      all = directNativeDeps ++ fromDeps;
    in
    lib.foldl' (
      acc: d:
      if lib.any (x: x.outPath == d.outPath) acc then acc else acc ++ [ d ]
    ) [ ] all;

  mkPackageForSet =
    allSets:
    {
      pname,
      version,
      ecosystem,
      src,
      deps ? [ ],
      buildDeps ? [ ],
      nativeDeps ? [ ],
      config ? { },
      meta ? { },
    }:
    let
      builder =
        ecosystems.${ecosystem}
          or (throw "nixpm: unsupported ecosystem '${ecosystem}' (supported: ${lib.concatStringsSep ", " (builtins.attrNames ecosystems)})");

      ecosystemSet = allSets.${ecosystem} or { };
      resolvedDeps = map (normalizeDep ecosystemSet) deps;
      transitiveDeps = collectTransitiveDeps resolvedDeps;
      resolvedBuildDeps = map (normalizeDep ecosystemSet) buildDeps;
      transitiveBuildDeps = collectTransitiveDeps resolvedBuildDeps;
      allNativeDeps = collectTransitiveNativeDeps nativeDeps transitiveDeps;

      # Validate required fields early at eval time
      _checkName =
        assert lib.assertMsg (builtins.isString pname && pname != "") "nixpm: pname must be a non-empty string";
        assert lib.assertMsg (builtins.isString version && version != "") "nixpm: version must be a non-empty string";
        true;

      built = builtins.seq _checkName (
        builder.buildPackage {
          inherit
            pname
            version
            ecosystem
            src
            resolvedDeps
            transitiveDeps
            resolvedBuildDeps
            transitiveBuildDeps
            allNativeDeps
            config
            meta
            ;
        }
      );
    in
    built;
in
{
  inherit
    mkPackageForSet
    normalizeDep
    collectTransitiveDeps
    collectTransitiveNativeDeps
    ;
}
