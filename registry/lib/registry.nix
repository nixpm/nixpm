# Ultra-Compact Two-Level Sharded Registry Loader (nixpm-registry v3)
#
# Designed to scale cleanly to 1,000,000+ packages:
#   - 2-level deterministic sharding: pkg/<eco>/<d1>/<d2>.json
#     (splits hot scopes like @types/*, @babel/*, github.com/aws/* into tiny files!)
#   - Lazy O(deps) evaluation via index.json: `nixpm install` parses ONLY the tiny
#     shard files actually referenced by your dependency graph!
#   - Collision-free `@` version slots (`eslint-visitor-keys@3`, `strcase@2`).
#   - Platform-conditional metadata (`platforms`, `depsByPlatform`, `nativeByPlatform`,
#     `libsByPlatform`, `featuresByPlatform`).
#   - Security advisories (`deprecated`, `insecure`), source mirror fallback (`sourceMirrors`),
#     CGO (`cgo = true`), Rust `buildDeps`, and private repo manifests (`nixpm-pkg.toml`)!
{
  pkgs,
  pkgRoot,
  srcRoot ? (pkgRoot + "/../src"),
  indexFile ? (pkgRoot + "/../index.json"),
  metaFile ? (pkgRoot + "/../meta.json"),
  overrides ? { },
  sourceMirrors ? [ ],
  toolchainTracks ? { },
}:

let
  inherit (pkgs) lib;

  metaDoc =
    if builtins.pathExists metaFile then
      builtins.fromJSON (builtins.readFile metaFile)
    else
      { };

  resolveTrackPkg =
    tool: defaultPkg:
    let
      requested = toString (toolchainTracks.${tool} or "");
      spec = (metaDoc.toolchains or { }).${tool} or null;
    in
    if requested == "" || (spec != null && requested == toString (spec.default or "")) then
      defaultPkg
    else if spec != null && (spec.tracks or { }) ? ${requested} then
      let
        attr = spec.tracks.${requested}.attr;
      in
      pkgs.${attr}
        or (throw "nixpm-registry: toolchain track `${tool}=${requested}` maps to missing nixpkgs attr `${attr}`")
    else
      let
        avail =
          if spec != null then
            builtins.concatStringsSep ", " (builtins.attrNames (spec.tracks or { }))
          else
            "(none)";
      in
      throw "nixpm-registry: unknown `${tool}` toolchain track `${requested}` (supported tracks: ${avail})";

  selectedNode = resolveTrackPkg "node" pkgs.nodejs;
  selectedTypeScript = resolveTrackPkg "typescript" pkgs.typescript;
  selectedGo = resolveTrackPkg "go" pkgs.go;
  selectedRustcRaw = resolveTrackPkg "rust" pkgs.rustc;
  selectedRustc = selectedRustcRaw.unwrapped.out or selectedRustcRaw;

  ecosystems = {
    js = import ./ecosystems/js.nix {
      inherit pkgs;
      nodejs = selectedNode;
      typescript = selectedTypeScript;
    };
    go = import ./ecosystems/go.nix {
      inherit pkgs;
      go = selectedGo;
    };
    rust = import ./ecosystems/rust.nix {
      inherit pkgs;
      rustc = selectedRustc;
    };
  };

  mkPkgLib = import ./mkPackage.nix { inherit pkgs ecosystems; };

  hostSystem = pkgs.stdenv.hostPlatform.system;
  hostOS =
    if pkgs.stdenv.hostPlatform.isDarwin then
      "darwin"
    else if pkgs.stdenv.hostPlatform.isLinux then
      "linux"
    else
      pkgs.stdenv.hostPlatform.parsed.kernel.name;

  pickByPlatform =
    byPlat:
    if !builtins.isAttrs byPlat then
      [ ]
    else
      (byPlat.${hostOS} or [ ]) ++ (byPlat.${hostSystem} or [ ]);

  # Go module proxy path escaping: uppercase ASCII letter 'A' -> "!a"
  escapeGoModPath =
    s:
    let
      upper = [ "A" "B" "C" "D" "E" "F" "G" "H" "I" "J" "K" "L" "M" "N" "O" "P" "Q" "R" "S" "T" "U" "V" "W" "X" "Y" "Z" ];
      escaped = map (c: "!" + lib.toLower c) upper;
    in
    builtins.replaceStrings upper escaped s;

  # Strip collision-free `@<slot>` version suffix while preserving npm `@scope/` prefix
  stripVersionSlot =
    name:
    if lib.hasPrefix "@" name then
      let
        parts = lib.splitString "/" name;
        scope = builtins.elemAt parts 0;
        rest = lib.concatStringsSep "/" (builtins.tail parts);
        baseRest = builtins.head (lib.splitString "@" rest);
      in
      "${scope}/${baseRest}"
    else
      builtins.head (lib.splitString "@" name);

  # Normalize a string into a deterministic 2-char filesystem-safe shard bucket
  bucket2 =
    s:
    let
      lower = lib.toLower s;
      clean = builtins.replaceStrings [ "." "-" "_" "/" "@" "+" ":" ] [ "_" "_" "_" "_" "_" "_" "_" ] lower;
      len = builtins.stringLength clean;
    in
    if len == 0 then
      "__"
    else if len == 1 then
      "${clean}_"
    else
      builtins.substring 0 2 clean;

  isGoMajorVersionSeg =
    seg: builtins.match "v[0-9]+" seg != null;

  # Deterministic 2-level shard path `{ d1, d2 }` for v3 registry layout:
  #   - Scoped JS `@scope/pkg`             -> { d1 = "@<scope2>"; d2 = "<pkg2>"; }
  #   - Go domain path `host/org/.../sub`  -> { d1 = "<org2>";    d2 = "<sub2>"; }
  #   - Unscoped JS / Rust / simple Go     -> { d1 = "<c0c1>";    d2 = "<c2c3>"; }
  shardPartsFor =
    name:
    let
      base = stripVersionSlot name;
    in
    if lib.hasPrefix "@" base && lib.hasInfix "/" base then
      let
        parts = lib.splitString "/" base;
        scope = lib.removePrefix "@" (builtins.elemAt parts 0);
        pkg = lib.concatStringsSep "/" (builtins.tail parts);
      in
      {
        d1 = "@${bucket2 scope}";
        d2 = bucket2 pkg;
      }
    else
      let
        parts = lib.splitString "/" base;
        first = builtins.elemAt parts 0;
      in
      if builtins.length parts >= 2 && lib.hasInfix "." first then
        let
          segs = builtins.tail parts;
          orgSeg = builtins.elemAt segs 0;
        in
        if builtins.length segs == 1 then
          let
            rest =
              if builtins.stringLength orgSeg > 2 then
                builtins.substring 2 (builtins.stringLength orgSeg - 2) orgSeg
              else
                "";
          in
          {
            d1 = bucket2 orgSeg;
            d2 = bucket2 rest;
          }
        else
          let
            nonVer = builtins.filter (s: !isGoMajorVersionSeg s) (builtins.tail segs);
            subSeg = if nonVer != [ ] then lib.last nonVer else builtins.elemAt segs 1;
          in
          {
            d1 = bucket2 orgSeg;
            d2 = bucket2 subSeg;
          }
      else
        let
          rest =
            if builtins.stringLength base > 2 then
              builtins.substring 2 (builtins.stringLength base - 2) base
            else
              "";
        in
        {
          d1 = bucket2 base;
          d2 = bucket2 rest;
        };

  # Expand a compact srcSpec string + SRI hash into a Nix source path/derivation,
  # supporting optional mirror fallback URLs for resilience against upstream outages!
  fetchWithMirrors =
    {
      url,
      hash,
      mirrorRel ? "",
      stripRoot ? true,
      extension ? null,
    }:
    let
      urls =
        [ url ]
        ++ lib.optionals (mirrorRel != "" && sourceMirrors != [ ]) (
          map (m: "${lib.removeSuffix "/" m}/${mirrorRel}") sourceMirrors
        );
    in
    pkgs.fetchzip (
      {
        inherit urls hash stripRoot;
      }
      // lib.optionalAttrs (extension != null) { inherit extension; }
    );

  resolveSource =
    effectiveSrcRoot: srcSpec: hash:
    if builtins.isPath srcSpec || (builtins.isAttrs srcSpec && srcSpec ? outPath) then
      srcSpec
    else if lib.hasPrefix "local:" srcSpec then
      effectiveSrcRoot + "/${lib.removePrefix "local:" srcSpec}"
    else if lib.hasPrefix "gomod:" srcSpec then
      let
        body = lib.removePrefix "gomod:" srcSpec;
        atParts = lib.splitString "@" body;
        version = lib.last atParts;
        modPath = lib.concatStringsSep "@" (lib.init atParts);
        escapedMod = escapeGoModPath modPath;
      in
      fetchWithMirrors {
        url = "https://proxy.golang.org/${escapedMod}/@v/${version}.zip";
        mirrorRel = "gomod/${escapedMod}/@v/${version}.zip";
        stripRoot = false;
        inherit hash;
      }
    else if lib.hasPrefix "gh:" srcSpec then
      let
        body = lib.removePrefix "gh:" srcSpec;
        parts = lib.splitString "@" body;
        repoParts = lib.splitString "/" (builtins.elemAt parts 0);
        owner = builtins.elemAt repoParts 0;
        repo = builtins.elemAt repoParts 1;
        rev = builtins.elemAt parts 1;
      in
      pkgs.fetchFromGitHub {
        inherit owner repo rev hash;
      }
    else if lib.hasPrefix "npm:" srcSpec then
      let
        body = lib.removePrefix "npm:" srcSpec;
        atParts = lib.splitString "@" body;
        version = lib.last atParts;
        pkgName = lib.concatStringsSep "@" (lib.init atParts);
        tarBase = lib.last (lib.splitString "/" pkgName);
      in
      fetchWithMirrors {
        url = "https://registry.npmjs.org/${pkgName}/-/${tarBase}-${version}.tgz";
        mirrorRel = "npm/${pkgName}/-/${tarBase}-${version}.tgz";
        inherit hash;
      }
    else if lib.hasPrefix "crate:" srcSpec then
      let
        body = lib.removePrefix "crate:" srcSpec;
        parts = lib.splitString "@" body;
        name = builtins.elemAt parts 0;
        version = builtins.elemAt parts 1;
      in
      fetchWithMirrors {
        url = "https://static.crates.io/crates/${name}/${name}-${version}.crate";
        mirrorRel = "crate/${name}/${name}-${version}.crate";
        extension = "tar.gz";
        inherit hash;
      }
    else if lib.hasPrefix "url:" srcSpec then
      fetchWithMirrors {
        url = lib.removePrefix "url:" srcSpec;
        inherit hash;
      }
    else
      throw "nixpm-registry: unsupported srcSpec '${srcSpec}' (expected local:, gomod:, gh:, npm:, crate:, or url:)";

  normalizeTupleDeps =
    deps:
    map (
      d:
      if builtins.isString d then
        d
      else if builtins.isList d && builtins.length d == 2 then
        {
          name = builtins.elemAt d 0;
          alias = builtins.elemAt d 1;
        }
      else
        d
    ) deps;

  resolveNativeDep =
    attrName:
    let
      parts = lib.splitString "." attrName;
    in
    lib.attrByPath parts
      (throw "nixpm-registry: unknown native nixpkgs dependency '${attrName}'")
      pkgs;

  resolvePlatforms =
    plats:
    lib.concatMap (
      p:
      if p == "linux" then
        lib.platforms.linux
      else if p == "darwin" || p == "macos" then
        lib.platforms.darwin
      else if p == "unix" then
        lib.platforms.unix
      else
        [ p ]
    ) plats;

  # Expand compact JSON extra flags (including platform-conditional deps/native/libs/features
  # and security advisories!) into standard mkPackage arguments.
  expandExtra =
    eco: name: extra:
    let
      meta =
        lib.optionalAttrs (extra ? desc) { description = extra.desc; }
        // lib.optionalAttrs (extra ? license) { license = extra.license; }
        // lib.optionalAttrs (extra ? platforms) { platforms = resolvePlatforms extra.platforms; }
        // lib.optionalAttrs (extra ? deprecated) { deprecated = extra.deprecated; }
        // lib.optionalAttrs (extra ? insecure) { insecure = extra.insecure; };

      extraDeps = normalizeTupleDeps (pickByPlatform (extra.depsByPlatform or { }));
      rawNative = (extra.native or [ ]) ++ pickByPlatform (extra.nativeByPlatform or { });
      nativeDeps = map resolveNativeDep rawNative;
      buildDeps = normalizeTupleDeps (extra.buildDeps or [ ]);

      baseLibs = extra.libs or (extra.nativeLibs or [ ]);
      platLibs = pickByPlatform (extra.libsByPlatform or { });
      allLibs = baseLibs ++ platLibs;

      baseFeats = extra.features or [ ];
      platFeats = pickByPlatform (extra.featuresByPlatform or { });
      allFeats = lib.unique (baseFeats ++ platFeats);

      config =
        if eco == "js" then
          (lib.optionalAttrs (extra ? pkg) { packageName = extra.pkg; })
          // (lib.optionalAttrs (extra ? ts) { typescript = extra.ts; })
          // (lib.optionalAttrs (extra ? entry) { entry = extra.entry; })
          // (lib.optionalAttrs (extra ? types) { types = extra.types; })
          // (lib.optionalAttrs (extra ? moduleType) { moduleType = extra.moduleType; })
          // (lib.optionalAttrs (extra ? bin) { bin = extra.bin; })
        else if eco == "go" then
          (lib.optionalAttrs (extra ? imp) { importPath = extra.imp; })
          // (lib.optionalAttrs (extra ? pkg) { packageName = extra.pkg; })
          // (lib.optionalAttrs (extra ? pkgs) { pkgs = extra.pkgs; })
          // (lib.optionalAttrs (extra ? skip) { skip = extra.skip; })
          // (lib.optionalAttrs (extra ? allowIncomplete) { allowIncomplete = extra.allowIncomplete; })
          // (lib.optionalAttrs (extra ? sourceOnly) { sourceOnly = extra.sourceOnly; })
          // (lib.optionalAttrs (extra ? bins) { bins = extra.bins; })
          // (lib.optionalAttrs (extra ? cgo) { cgo = extra.cgo; })
          // (lib.optionalAttrs (extra ? srcSubdir) { srcSubdir = extra.srcSubdir; })
          // (lib.optionalAttrs (allLibs != [ ]) { nativeLibs = allLibs; })
        else if eco == "rust" then
          (lib.optionalAttrs (extra ? crate) { crateName = extra.crate; })
          // (lib.optionalAttrs (extra ? type) { crateType = extra.type; })
          // (lib.optionalAttrs (extra ? edition) { edition = extra.edition; })
          // (lib.optionalAttrs (extra ? entry) { entry = extra.entry; })
          // (lib.optionalAttrs (allFeats != [ ] || extra ? features) { features = allFeats; })
          // (lib.optionalAttrs (extra ? cfg) { cfg = extra.cfg; })
          // (lib.optionalAttrs (extra ? build) { runBuildRs = extra.build; })
          // (lib.optionalAttrs (extra ? buildScript) { buildScript = extra.buildScript; })
          // (lib.optionalAttrs (allLibs != [ ]) { nativeLibs = allLibs; })
          // (lib.optionalAttrs (extra ? bins) { bins = extra.bins; })
        else
          { };
    in
    {
      inherit
        config
        extraDeps
        buildDeps
        nativeDeps
        meta
        ;
    };

  safeOverrideFilename =
    name: builtins.replaceStrings [ "/" ] [ "__" ] name;

  # Synthesize a Go subpackage cluster spec (`<mod>#<cluster>`) from its parent module tuple.
  # Shares the parent's exact source fetchzip while compiling only `cluster.pkgs` with its
  # minimal isolated dependency cone (`[ parent ] ++ cluster.deps` unless `noCore = true`).
  synthesizeGoClusterSpec =
    parent: clusterName: parentTuple:
    let
      len = builtins.length parentTuple;
      version = builtins.elemAt parentTuple 0;
      srcSpec = builtins.elemAt parentTuple 1;
      hash = builtins.elemAt parentTuple 2;
      publishedAt = if len >= 4 then builtins.elemAt parentTuple 3 else 0;
      parentExtra = if len >= 6 && builtins.elemAt parentTuple 5 != null then builtins.elemAt parentTuple 5 else { };
      clusters = parentExtra.clusters or { };
      c =
        clusters.${clusterName}
          or (throw "nixpm-registry: Go cluster '${parent}#${clusterName}' not found in parent extra.clusters");
      clusterDeps = lib.unique (
        (if (c.noCore or false) then [ ] else [ parent ]) ++ (c.deps or [ ])
      );
      clusterExtra =
        {
          imp = parentExtra.imp or parent;
          pkgs = c.pkgs or [ ];
        }
        // lib.optionalAttrs (parentExtra ? desc) { desc = parentExtra.desc; }
        // lib.optionalAttrs (parentExtra ? license) { license = parentExtra.license; }
        // lib.optionalAttrs (parentExtra ? deprecated) { deprecated = parentExtra.deprecated; }
        // lib.optionalAttrs (parentExtra ? insecure) { insecure = parentExtra.insecure; }
        // lib.optionalAttrs (c ? cgo) { cgo = c.cgo; }
        // lib.optionalAttrs (c ? native) { native = c.native; }
        // lib.optionalAttrs (c ? libs) { libs = c.libs; }
        // lib.optionalAttrs (c ? nativeLibs) { nativeLibs = c.nativeLibs; }
        // lib.optionalAttrs (c ? depsByPlatform) { depsByPlatform = c.depsByPlatform; }
        // lib.optionalAttrs (c ? nativeByPlatform) { nativeByPlatform = c.nativeByPlatform; }
        // lib.optionalAttrs (c ? libsByPlatform) { libsByPlatform = c.libsByPlatform; }
        // lib.optionalAttrs (c ? allowIncomplete) { allowIncomplete = c.allowIncomplete; }
        // lib.optionalAttrs (c ? sourceOnly) { sourceOnly = c.sourceOnly; };
    in
    {
      kind = "tuple";
      tuple = [
        version
        srcSpec
        hash
        publishedAt
        clusterDeps
        clusterExtra
      ];
      inherit srcRoot;
      overrideFile = null;
    };

  # Lazy per-shard spec loader: reads ONLY the single shard JSON file for `name` when forced!
  loadSpecLazy =
    eco: name:
    if eco == "go" && lib.hasInfix "#" name then
      let
        parts = lib.splitString "#" name;
        parent = builtins.head parts;
        clusterName = lib.concatStringsSep "#" (builtins.tail parts);
        ecoDir = pkgRoot + "/${eco}";
        sp = shardPartsFor parent;
        v3ShardPath = ecoDir + "/${sp.d1}/${sp.d2}.json";
        raw = builtins.fromJSON (builtins.readFile v3ShardPath);
        parentTuple =
          raw.${parent}
            or (throw "nixpm-registry: parent '${eco}/${parent}' for cluster '${name}' missing from shard '${sp.d1}/${sp.d2}.json'");
      in
      synthesizeGoClusterSpec parent clusterName parentTuple
    else
      let
        ecoDir = pkgRoot + "/${eco}";
        sp = shardPartsFor name;
        v3ShardPath = ecoDir + "/${sp.d1}/${sp.d2}.json";
        ovPath = ecoDir + "/overrides/${safeOverrideFilename name}.nix";
        hasOv = builtins.pathExists ovPath;
      in
      if builtins.pathExists v3ShardPath then
        let
          raw = builtins.fromJSON (builtins.readFile v3ShardPath);
          tuple =
            raw.${name}
              or (throw "nixpm-registry: '${eco}/${name}' missing from shard '${sp.d1}/${sp.d2}.json'");
        in
        {
          kind = "tuple";
          inherit tuple srcRoot;
          overrideFile = if hasOv then ovPath else null;
        }
      else if hasOv then
        {
          kind = "nixFile";
          file = ovPath;
        }
      else
        throw "nixpm-registry: package '${eco}/${name}' not found (expected shard '${sp.d1}/${sp.d2}.json')";

  # Full directory discovery fallback (used when index.json is absent, e.g. custom registries)
  discoverEcosystemSpecsByWalk =
    eco:
    let
      ecoDir = pkgRoot + "/${eco}";
    in
    if !builtins.pathExists ecoDir then
      { }
    else
      let
        entries = builtins.readDir ecoDir;

        loadShardFile =
          shardPath:
          let
            raw = builtins.fromJSON (builtins.readFile shardPath);
            baseEntries = lib.mapAttrs (
              name: tuple:
              let
                ovPath = ecoDir + "/overrides/${safeOverrideFilename name}.nix";
              in
              {
                kind = "tuple";
                inherit tuple srcRoot;
                overrideFile = if builtins.pathExists ovPath then ovPath else null;
              }
            ) raw;
            clusterEntries =
              if eco != "go" then
                { }
              else
                lib.foldl' (acc: x: acc // x) { } (
                  lib.mapAttrsToList (
                    name: tuple:
                    let
                      len = builtins.length tuple;
                      extra = if len >= 6 && builtins.elemAt tuple 5 != null then builtins.elemAt tuple 5 else { };
                      clusters = extra.clusters or { };
                    in
                    lib.mapAttrs' (
                      cname: _:
                      lib.nameValuePair "${name}#${cname}" (synthesizeGoClusterSpec name cname tuple)
                    ) clusters
                  ) raw
                );
          in
          baseEntries // clusterEntries;

        # 2-level v3 shard dirs: pkg/<eco>/<d1>/<d2>.json
        shardDirs = lib.filterAttrs (
          dname: dtype: dtype == "directory" && dname != "overrides"
        ) entries;

        fromShards = lib.foldl' (acc: x: acc // x) { } (
          lib.concatLists (
            lib.mapAttrsToList (
              d1: _:
              let
                subEntries = lib.filterAttrs (
                  fname: ftype: ftype == "regular" && lib.hasSuffix ".json" fname
                ) (builtins.readDir (ecoDir + "/${d1}"));
              in
              lib.mapAttrsToList (fname: _: loadShardFile (ecoDir + "/${d1}/${fname}")) subEntries
            ) shardDirs
          )
        );

        ovDir = ecoDir + "/overrides";
        standaloneOverrides =
          if !builtins.pathExists ovDir then
            { }
          else
            let
              ovEntries = lib.filterAttrs (
                fname: ftype: ftype == "regular" && lib.hasSuffix ".nix" fname
              ) (builtins.readDir ovDir);
            in
            lib.listToAttrs (
              lib.filter (x: !(fromShards ? ${x.name})) (
                lib.mapAttrsToList (
                  fname: _:
                  let
                    name = lib.removeSuffix ".nix" fname;
                  in
                  {
                    inherit name;
                    value = {
                      kind = "nixFile";
                      file = ovDir + "/${fname}";
                    };
                  }
                ) ovEntries
              )
            );
      in
      fromShards // standaloneOverrides;

  # Fast O(deps) lazy discovery when `index.json` exists!
  # Builds the attrset of package names in ~2 ms without parsing ANY shard JSON until demanded.
  hasIndex = builtins.pathExists indexFile;
  parsedIndex = if hasIndex then builtins.fromJSON (builtins.readFile indexFile) else { };

  discoveredSpecs = lib.genAttrs (builtins.attrNames ecosystems) (
    eco:
    if hasIndex && parsedIndex ? ${eco} then
      lib.genAttrs parsedIndex.${eco} (name: loadSpecLazy eco name)
    else
      discoverEcosystemSpecsByWalk eco
  );

  # Normalize external override / private package entries passed to loadWithOverrides:
  #   - { kind = "privateSrc"; src = ...; }         -> private user repo with nixpm-pkg.toml or package.nix!
  #   - { kind = "configPatch"; config = ...; ... } -> declarative feature/config patch
  #   - { kind = "tuple"; ... }                     -> packageSpecs entry from another registry
  #   - /path/to/package.nix                        -> raw local package.nix
  applyExternalOverride =
    eco: specs: name: ov:
    if builtins.isAttrs ov && (ov.kind or "") == "configPatch" then
      let
        base =
          if ov ? base && ov.base != null then
            ov.base
          else
            specs.${name}
              or (throw "nixpm-registry: cannot apply configPatch to unknown package '${eco}/${name}'");
      in
      base
      // {
        configPatch = (base.configPatch or { }) // (ov.config or { });
      }
    else if builtins.isAttrs ov && ov ? kind then
      ov
    else
      {
        kind = "nixFile";
        file = ov;
      };

  effectiveSpecs = lib.mapAttrs (
    eco: specs:
    specs // (lib.mapAttrs (applyExternalOverride eco specs) (overrides.${eco} or { }))
  ) discoveredSpecs;

  # Parse a private package repository's `nixpm-pkg.toml` (or `package.nix`) into a
  # standard mkPackage derivation built inside the consumer's exact compiler & registry fixpoint!
  evalPrivateSrc =
    self: mkPackage: eco: name: src:
    let
      pkgNix = src + "/package.nix";
      pkgToml = src + "/nixpm-pkg.toml";
    in
    if builtins.pathExists pkgNix then
      import pkgNix {
        inherit mkPackage pkgs lib;
        packages = self;
      }
    else if builtins.pathExists pkgToml then
      let
        doc = builtins.fromTOML (builtins.readFile pkgToml);
        p = doc.package or { };
        pkgEco = p.ecosystem or eco;
        pkgName = p.name or name;
        version = p.version or "0.0.0-private";

        parseTomlDepMap =
          depMap:
          lib.mapAttrsToList (
            k: v:
            if builtins.isString v then
              if v == "*" || v == "" || v == "latest" then k else { name = v; alias = k; }
            else if builtins.isAttrs v then
              {
                name = v.pkg or (v.package or k);
                alias = v.alias or k;
              }
            else
              k
          ) depMap;

        rawDeps =
          if doc ? deps && builtins.isAttrs doc.deps then
            if doc.deps ? ${pkgEco} && builtins.isAttrs doc.deps.${pkgEco} then
              parseTomlDepMap doc.deps.${pkgEco}
            else
              parseTomlDepMap doc.deps
          else
            [ ];

        rawBuildDeps =
          if doc ? build_deps && builtins.isAttrs doc.build_deps then
            parseTomlDepMap doc.build_deps
          else if p ? buildDeps then
            normalizeTupleDeps p.buildDeps
          else
            [ ];

        extra =
          p
          // lib.optionalAttrs (p ? description && !(p ? desc)) { desc = p.description; }
          // lib.optionalAttrs (p ? typescript && !(p ? ts)) { ts = p.typescript; }
          // lib.optionalAttrs (p ? import_path && !(p ? imp)) { imp = p.import_path; }
          // lib.optionalAttrs (p ? package_name && !(p ? pkg)) { pkg = p.package_name; }
          // lib.optionalAttrs (p ? crate_name && !(p ? crate)) { crate = p.crate_name; }
          // lib.optionalAttrs (p ? crate_type && !(p ? type)) { type = p.crate_type; }
          // lib.optionalAttrs (doc ? bin && builtins.isAttrs doc.bin) { bin = doc.bin; };

        expanded = expandExtra pkgEco pkgName extra;
      in
      mkPackage {
        pname = name;
        inherit version;
        ecosystem = pkgEco;
        inherit src;
        deps = rawDeps ++ expanded.extraDeps;
        buildDeps = rawBuildDeps ++ expanded.buildDeps;
        nativeDeps = expanded.nativeDeps;
        config =
          expanded.config
          // lib.optionalAttrs (pkgEco == "js" && !(expanded.config ? packageName) && pkgName != name) {
            packageName = pkgName;
          }
          // lib.optionalAttrs (pkgEco == "go" && !(expanded.config ? importPath) && lib.hasInfix "." pkgName) {
            importPath = pkgName;
          };
        meta = expanded.meta;
      }
    else
      throw "nixpm: private package '${eco}/${name}' at ${toString src} must contain either 'nixpm-pkg.toml' or 'package.nix'";

  # Evaluate a single normalized spec into a Nix derivation via mkPackage
  evalSpec =
    self: mkPackage: eco: name: spec:
    if spec.kind == "nixFile" then
      import spec.file {
        inherit mkPackage pkgs lib;
        packages = self;
      }
    else if spec.kind == "privateSrc" then
      evalPrivateSrc self mkPackage eco name spec.src
    else
      let
        tuple = spec.tuple;
        len = builtins.length tuple;
        version = builtins.elemAt tuple 0;
        srcSpec = builtins.elemAt tuple 1;
        hash = builtins.elemAt tuple 2;
        publishedAt =
          let
            raw = if len >= 4 then builtins.elemAt tuple 3 else 0;
          in
          if builtins.isInt raw && raw > 0 then raw else 0;
        rawDeps = if len >= 5 && builtins.elemAt tuple 4 != null then builtins.elemAt tuple 4 else [ ];
        extra = if len >= 6 && builtins.elemAt tuple 5 != null then builtins.elemAt tuple 5 else { };

        expanded = expandExtra eco name extra;

        gomodSubdir =
          if builtins.isString srcSpec && lib.hasPrefix "gomod:" srcSpec then
            lib.removePrefix "gomod:" srcSpec
          else
            "";

        baseArgs = {
          pname = name;
          inherit version;
          ecosystem = eco;
          src = resolveSource spec.srcRoot srcSpec hash;
          deps = (normalizeTupleDeps rawDeps) ++ expanded.extraDeps;
          buildDeps = expanded.buildDeps;
          nativeDeps = expanded.nativeDeps;
          config =
            expanded.config
            // (spec.configPatch or { })
            // lib.optionalAttrs (gomodSubdir != "") { srcSubdir = gomodSubdir; };
          meta = expanded.meta // lib.optionalAttrs (publishedAt > 0) { inherit publishedAt; };
        };

        finalArgs =
          if spec.overrideFile != null then
            let
              ovFn = import spec.overrideFile {
                inherit mkPackage pkgs lib;
                packages = self;
              };
            in
            if builtins.isFunction ovFn then ovFn baseArgs else ovFn
          else
            baseArgs;
      in
      if builtins.isAttrs finalArgs && (finalArgs.type or "") == "derivation" then
        finalArgs
      else
        mkPackage finalArgs;

  # Fixpoint across all ecosystems so packages resolve dependencies declaratively by name
  packageSets = lib.fix (
    self:
    let
      mkPackage = mkPkgLib.mkPackageForSet self;
    in
    lib.mapAttrs (
      eco: specs:
      lib.mapAttrs (name: spec: evalSpec self mkPackage eco name spec) specs
    ) effectiveSpecs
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
      // lib.optionalAttrs ((nx.publishedAt or 0) > 0) {
        publishedAt = nx.publishedAt;
      }
      // lib.optionalAttrs ((nx.deprecated or "") != "") {
        deprecated = nx.deprecated;
      }
      // lib.optionalAttrs ((nx.insecure or [ ]) != [ ]) {
        insecure = nx.insecure;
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

  toolchains = {
    js = ecosystems.js.toolchainInfo;
    go = ecosystems.go.toolchainInfo;
    rust = ecosystems.rust.toolchainInfo;
  };

  toolchainPackages = {
    nodejs = ecosystems.js.nodejsPackage;
    nodejs_24 = ecosystems.js.mkNodejsPackage pkgs.nodejs_24;
    nodejs_26 = ecosystems.js.mkNodejsPackage pkgs.nodejs_26;
    typescript = selectedTypeScript;
    typescript_7 = pkgs.typescript;
    esbuild = ecosystems.js.esbuildPackage;
    go = selectedGo;
    go_1_26 = pkgs.go_1_26;
    go_1_27 = pkgs.go_1_27;
    go-stdlib-cache = ecosystems.go.stdlibCache;
    go-stdlib-cache-cgo = ecosystems.go.stdlibCacheCgo;
    go-compile = ecosystems.go.goCompileHelper;
    go-cc = pkgs.stdenv.cc;
    rustc = ecosystems.rust.rustc;
    cc = ecosystems.rust.moldLinker;
  };
in
{
  inherit
    ecosystems
    packageSets
    catalog
    toolchains
    toolchainPackages
    discoveredSpecs
    effectiveSpecs
    shardPartsFor
    ;
  writeText = pkgs.writeText;
  lib = mkPkgLib;
}
