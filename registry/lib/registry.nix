# Ultra-Compact Sharded Registry Loader (nixpm-registry v2)
#
# Scales to 1,000,000+ packages without inode/AST explosion:
#   - 95% of packages live as a single-line JSON tuple in a 2-char shard file:
#       pkg/<ecosystem>/<two-char-prefix>.json
#       { "<name>": [version, srcSpec, hash, deps?, extra?] }
#   - Only the ~5% of packages needing native C deps, custom patches, or bespoke
#     builds add a small named override file:
#       pkg/<ecosystem>/overrides/<name>.nix
#
# Supported compact srcSpec schemes:
#   "npm:<pkg>@<ver>"           -> fetchzip from registry.npmjs.org (ZERO npm CLI!)
#   "crate:<name>@<ver>"        -> fetchzip from static.crates.io (ZERO Cargo!)
#   "gh:<owner>/<repo>@<rev>"   -> fetchFromGitHub
#   "url:<https://...>"         -> fetchzip
#   "local:<relpath>"           -> local path under srcRoot (self-contained / offline)
{
  pkgs,
  pkgRoot,
  srcRoot ? (pkgRoot + "/../src"),
  overrides ? { },
}:

let
  inherit (pkgs) lib;

  ecosystems = {
    js = import ./ecosystems/js.nix { inherit pkgs; };
    go = import ./ecosystems/go.nix { inherit pkgs; };
    rust = import ./ecosystems/rust.nix { inherit pkgs; };
  };

  mkPkgLib = import ./mkPackage.nix { inherit pkgs ecosystems; };

  # Go module proxy path escaping: uppercase ASCII letter 'A' -> "!a"
  escapeGoModPath =
    s:
    let
      upper = [ "A" "B" "C" "D" "E" "F" "G" "H" "I" "J" "K" "L" "M" "N" "O" "P" "Q" "R" "S" "T" "U" "V" "W" "X" "Y" "Z" ];
      escaped = map (c: "!" + lib.toLower c) upper;
    in
    builtins.replaceStrings upper escaped s;

  # Compute deterministic 2-char shard prefix:
  #   - Simple names ("strutil", "slugify") -> first 2 chars ("st", "sl")
  #   - Domain-prefixed Go paths ("github.com/gorilla/mux", "golang.org/x/crypto",
  #     "gopkg.in/yaml.v3") -> skip host (and single-char "x" segment), take first 2 chars!
  shardPrefixFor =
    name:
    let
      cleanName = lib.removePrefix "@" name;
      parts = lib.splitString "/" cleanName;
      first = builtins.elemAt parts 0;
      keySeg =
        if builtins.length parts >= 2 && lib.hasInfix "." first then
          let
            second = builtins.elemAt parts 1;
          in
          if builtins.stringLength second < 2 && builtins.length parts >= 3 then
            builtins.elemAt parts 2
          else
            second
        else
          first;
      lower = lib.toLower keySeg;
      raw2 = builtins.substring 0 2 lower;
    in
    builtins.replaceStrings [ "." "-" "_" ] [ "_" "_" "_" ] raw2;

  # Expand a compact srcSpec string + SRI hash into a Nix source path/derivation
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
      pkgs.fetchzip {
        url = "https://proxy.golang.org/${escapedMod}/@v/${version}.zip";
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
        # Handle scoped packages like @scope/pkg@1.2.3 by splitting on last '@'
        atParts = lib.splitString "@" body;
        version = lib.last atParts;
        pkgName = lib.concatStringsSep "@" (lib.init atParts);
        tarBase = lib.last (lib.splitString "/" pkgName);
      in
      pkgs.fetchzip {
        url = "https://registry.npmjs.org/${pkgName}/-/${tarBase}-${version}.tgz";
        inherit hash;
      }
    else if lib.hasPrefix "crate:" srcSpec then
      let
        body = lib.removePrefix "crate:" srcSpec;
        parts = lib.splitString "@" body;
        name = builtins.elemAt parts 0;
        version = builtins.elemAt parts 1;
      in
      pkgs.fetchzip {
        url = "https://static.crates.io/crates/${name}/${name}-${version}.crate";
        extension = "tar.gz";
        inherit hash;
      }
    else if lib.hasPrefix "url:" srcSpec then
      pkgs.fetchzip {
        url = lib.removePrefix "url:" srcSpec;
        inherit hash;
      }
    else
      throw "nixpm-registry: unsupported srcSpec '${srcSpec}' (expected local:, gh:, npm:, crate:, or url:)";

  # Normalize dependency entries from compact JSON shard:
  #   "strcase"                      -> "strcase"
  #   ["ansi-colors_2", "ansi-colors"] -> { name = "ansi-colors_2"; alias = "ansi-colors"; }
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

  # Resolve native C/system dependency names from nixpkgs (supports dotted paths like "xorg.libX11")
  resolveNativeDep =
    attrName:
    let
      parts = lib.splitString "." attrName;
    in
    lib.attrByPath parts
      (throw "nixpm-registry: unknown native nixpkgs dependency '${attrName}'")
      pkgs;

  # Expand compact JSON extra flags into standard mkPackage config, nativeDeps & meta
  expandExtra =
    eco: name: extra:
    let
      meta =
        lib.optionalAttrs (extra ? desc) { description = extra.desc; }
        // lib.optionalAttrs (extra ? license) { license = extra.license; };
      nativeDeps = map resolveNativeDep (extra.native or [ ]);
      buildDeps = normalizeTupleDeps (extra.buildDeps or [ ]);
      libs = extra.libs or (extra.nativeLibs or null);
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
          // (lib.optionalAttrs (extra ? bins) { bins = extra.bins; })
        else if eco == "rust" then
          (lib.optionalAttrs (extra ? crate) { crateName = extra.crate; })
          // (lib.optionalAttrs (extra ? type) { crateType = extra.type; })
          // (lib.optionalAttrs (extra ? edition) { edition = extra.edition; })
          // (lib.optionalAttrs (extra ? entry) { entry = extra.entry; })
          // (lib.optionalAttrs (extra ? features) { features = extra.features; })
          // (lib.optionalAttrs (extra ? cfg) { cfg = extra.cfg; })
          // (lib.optionalAttrs (extra ? build) { runBuildRs = extra.build; })
          // (lib.optionalAttrs (extra ? buildScript) { buildScript = extra.buildScript; })
          // (lib.optionalAttrs (libs != null) { nativeLibs = libs; })
          // (lib.optionalAttrs (extra ? bins) { bins = extra.bins; })
        else
          { };
    in
    {
      inherit config buildDeps nativeDeps meta;
    };

  # Discover all compact shard entries & named overrides under pkg/<eco>/
  discoverEcosystemSpecs =
    eco:
    let
      ecoDir = pkgRoot + "/${eco}";
    in
    if !builtins.pathExists ecoDir then
      { }
    else
      let
        entries = builtins.readDir ecoDir;

        # 1. Read all <xx>.json shard files
        shardFiles = lib.filterAttrs (
          fname: ftype: ftype == "regular" && lib.hasSuffix ".json" fname
        ) entries;

        loadShard =
          fname: _:
          let
            prefix = lib.removeSuffix ".json" fname;
            raw = builtins.fromJSON (builtins.readFile (ecoDir + "/${fname}"));
          in
          lib.mapAttrs (
            name: tuple:
            let
              expectedPrefix = shardPrefixFor name;
            in
            assert lib.assertMsg (prefix == expectedPrefix)
              "nixpm-registry: package '${eco}/${name}' must live in shard '${expectedPrefix}.json', found '${fname}'";
            assert lib.assertMsg (builtins.isList tuple && builtins.length tuple >= 3)
              "nixpm-registry: '${eco}/${name}' tuple must be [version, srcSpec, hash, deps?, extra?]";
            {
              kind = "tuple";
              inherit tuple;
              srcRoot = srcRoot;
              overrideFile =
                let
                  ovPath = ecoDir + "/overrides/${name}.nix";
                in
                if builtins.pathExists ovPath then ovPath else null;
            }
          ) raw;

        fromShards = lib.foldl' (acc: x: acc // x) { } (lib.attrValues (lib.mapAttrs loadShard shardFiles));

        # 2. Discover standalone named overrides (overrides/<name>.nix with no JSON tuple entry)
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

  discoveredSpecs = lib.genAttrs (builtins.attrNames ecosystems) discoverEcosystemSpecs;

  # Normalize external override entries passed to loadWithOverrides:
  #   - A packageSpecs entry from another registry ({ kind = "tuple"; ... })
  #   - A configPatch override ({ kind = "configPatch"; config = { features = [...]; }; base? = ...; })
  #   - A raw path to a local package.nix file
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

  # Evaluate a single normalized spec into a Nix derivation via mkPackage
  evalSpec =
    self: mkPackage: eco: name: spec:
    if spec.kind == "nixFile" then
      import spec.file {
        inherit mkPackage pkgs lib;
        packages = self;
      }
    else
      let
        tuple = spec.tuple;
        len = builtins.length tuple;
        version = builtins.elemAt tuple 0;
        srcSpec = builtins.elemAt tuple 1;
        hash = builtins.elemAt tuple 2;
        rawDeps = if len >= 4 && builtins.elemAt tuple 3 != null then builtins.elemAt tuple 3 else [ ];
        extra = if len >= 5 && builtins.elemAt tuple 4 != null then builtins.elemAt tuple 4 else { };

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
          deps = normalizeTupleDeps rawDeps;
          buildDeps = expanded.buildDeps;
          nativeDeps = expanded.nativeDeps;
          config =
            expanded.config
            // (spec.configPatch or { })
            // lib.optionalAttrs (gomodSubdir != "") { srcSubdir = gomodSubdir; };
          meta = expanded.meta;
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
    nodejs = pkgs.nodejs;
    typescript = pkgs.typescript;
    go = pkgs.go;
    go-stdlib-cache = ecosystems.go.stdlibCache;
    go-compile = ecosystems.go.goCompileHelper;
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
    discoveredSpecs
    effectiveSpecs
    ;
  writeText = pkgs.writeText;
  lib = mkPkgLib;
}
