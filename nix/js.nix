{ self, nixpkgs }:
let
  inherit (nixpkgs) lib;

  cleanRelPath =
    raw:
    let
      s1 = lib.removePrefix "./" (lib.removePrefix "/" raw);
      s2 = lib.removeSuffix "/" s1;
    in
    if s2 == "" then "." else s2;

  ancestorsOf =
    rel:
    let
      clean = cleanRelPath rel;
      parts = lib.splitString "/" clean;
    in
    if clean == "." then
      [ ]
    else
      lib.imap1 (i: _: lib.concatStringsSep "/" (lib.take i parts)) parts;

  toSet = xs: builtins.listToAttrs (map (x: { name = x; value = true; }) xs);

  # Split `<name>@<version>` lockfile v3 keys into `{ name, version }` (handles scoped `@scope/pkg@1.0.0`).
  splitPkgKey =
    key:
    let
      parts = lib.splitString "@" key;
      n = builtins.length parts;
      hasVer = n >= 2 && (n > 2 || builtins.head parts != "");
    in
    {
      name = if hasVer then lib.concatStringsSep "@" (lib.init parts) else key;
      version = if hasVer then lib.last parts else "0.0.0";
    };

  # Clean JS/TS source tree filter dropping `.git`, `.nixpm`, `node_modules`, `dist`, `build`, and `result*`.
  mkCleanSrc =
    rawArg:
    let
      cleanArgs = if builtins.isAttrs rawArg then rawArg else { src = rawArg; };
      src = cleanArgs.src;
      name = cleanArgs.name or "js-clean-src";
      extraExclude = cleanArgs.extraExclude or [ ];
      extraSet = toSet (map cleanRelPath extraExclude);
      srcRootStr = toString src;
      srcPrefix = "${srcRootStr}/";
    in
    builtins.path {
      inherit name;
      path = src;
      filter =
        path: type:
        let
          rel = lib.removePrefix srcPrefix (toString path);
          base = builtins.baseNameOf rel;
        in
        if rel == srcRootStr || rel == "" then
          true
        else if extraSet ? ${rel} then
          false
        else if type == "directory" then
          !(
            base == ".git"
            || base == ".nixpm"
            || base == "node_modules"
            || base == "dist"
            || base == "build"
            || lib.hasPrefix "result" base
          )
        else
          !(base == ".DS_Store");
    };

  # Pure-Nix per-target source scoping helper for JS/TS monorepos.
  # Keeps ONLY the requested target/workspace directories, root config files, and `extraPaths`
  # so editing an unrelated workspace package or app does not invalidate unchanged builds.
  scopeSrc =
    {
      src,
      dirs ? [ ],
      extraPaths ? [ ],
      keepRootConfig ? true,
      name ? "js-scoped-src",
    }:
    let
      allDirs = lib.unique (map cleanRelPath dirs);
      allExtraPaths = lib.unique (map cleanRelPath extraPaths);
      keepPrefixes = lib.unique (allDirs ++ allExtraPaths);
      traverseDirSet = toSet (lib.concatMap ancestorsOf keepPrefixes);
      hasPrefixIn =
        prefixes: rel:
        lib.any (p: p == "." || rel == p || lib.hasPrefix "${p}/" rel) prefixes;
      rootConfigFiles = toSet [
        "package.json"
        "tsconfig.json"
        "tsconfig.base.json"
      ];
      srcRootStr = toString src;
      srcPrefix = "${srcRootStr}/";
    in
    builtins.path {
      inherit name;
      path = src;
      filter =
        path: type:
        let
          rel = lib.removePrefix srcPrefix (toString path);
          base = builtins.baseNameOf rel;
        in
        if rel == srcRootStr || rel == "" then
          true
        else if type == "directory" then
          if
            base == ".git"
            || base == ".nixpm"
            || base == "node_modules"
            || base == "dist"
            || base == "build"
            || lib.hasPrefix "result" base
          then
            false
          else
            (traverseDirSet ? ${rel}) || (hasPrefixIn keepPrefixes rel)
        else if base == ".DS_Store" then
          false
        else if keepRootConfig && rootConfigFiles ? ${rel} then
          true
        else
          hasPrefixIn keepPrefixes rel;
    };

  isJsTsFile =
    name:
    lib.hasSuffix ".ts" name
    || lib.hasSuffix ".tsx" name
    || lib.hasSuffix ".mts" name
    || lib.hasSuffix ".cts" name
    || lib.hasSuffix ".js" name
    || lib.hasSuffix ".jsx" name
    || lib.hasSuffix ".mjs" name
    || lib.hasSuffix ".cjs" name;

  # Collect all JS/TS source files recursively inside a directory (pure Nix, zero IFD).
  collectJsFiles =
    root: relDir:
    let
      absDir = if relDir == "." then root else root + "/${relDir}";
      entries = if builtins.pathExists absDir then builtins.readDir absDir else { };
    in
    lib.concatLists (
      lib.mapAttrsToList (
        name: ftype:
        let
          rel = if relDir == "." then name else "${relDir}/${name}";
        in
        if ftype == "directory" then
          if
            name == ".git"
            || name == ".nixpm"
            || name == "node_modules"
            || name == "dist"
            || name == "build"
            || lib.hasPrefix "result" name
          then
            [ ]
          else
            collectJsFiles root rel
        else if (ftype == "regular" || ftype == "symlink") && isJsTsFile name then
          [ rel ]
        else
          [ ]
      ) entries
    );

  # Pure-Nix scanner extracting static import/export/require specifiers from a JS/TS file.
  extractJsImportSpecifiers =
    content:
    let
      # Match: `from "..."`, `from '...'`, `import "..."`, `require("...")`, `import("...")`
      fromDouble = builtins.split ''(from|import)[[:space:]]+"([^"]+)"'' content;
      fromSingle = builtins.split "(from|import)[[:space:]]+'([^']+)'" content;
      callDouble = builtins.split ''(require|import)[[:space:]]*\([[:space:]]*"([^"]+)"[[:space:]]*\)'' content;
      callSingle = builtins.split "(require|import)[[:space:]]*\\([[:space:]]*'([^']+)'[[:space:]]*\\)" content;
      grabIdx =
        idx: xs:
        builtins.concatMap (x: if builtins.isList x then [ (builtins.elemAt x idx) ] else [ ]) xs;
    in
    lib.unique (
      (grabIdx 1 fromDouble)
      ++ (grabIdx 1 fromSingle)
      ++ (grabIdx 1 callDouble)
      ++ (grabIdx 1 callSingle)
    );

  # Normalize a JS workspace member attrset.
  normalizeWorkspaceMember =
    defaultTypescript: m:
    {
      name = m.name;
      path = cleanRelPath (m.path or m.name);
      typescript = m.typescript or defaultTypescript;
      entry = m.entry or (if (m.typescript or defaultTypescript) then "src/index.ts" else "index.js");
      outDir = m.outDir or "dist";
      deps = m.deps or [ ];
    };

  # Topologically sort JS workspace packages (dependencies before dependents).
  topoSortWorkspace =
    members:
    let
      byName = builtins.listToAttrs (map (m: { name = m.name; value = m; }) members);
      visit =
        acc: m:
        if acc.visited ? ${m.name} then
          acc
        else
          let
            afterDeps = lib.foldl' (
              a: depName:
              if byName ? ${depName} then visit a byName.${depName} else a
            ) (acc // { visited = acc.visited // { ${m.name} = true; }; }) m.deps;
          in
          afterDeps // { ordered = afterDeps.ordered ++ [ m ]; };
    in
    (lib.foldl' visit { visited = { }; ordered = [ ]; } members).ordered;

  # Auto-discover workspace packages under conventional directories (`packages/*`, `libs/*`, `apps/*`, `services/*`)
  # by reading `package.json` `"name"` fields in pure Nix (zero IFD).
  discoverWorkspacePackages =
    src:
    let
      roots = [
        "packages"
        "libs"
        "apps"
        "services"
      ];
      scanRoot =
        r:
        let
          abs = src + "/${r}";
          entries = if builtins.pathExists abs then builtins.readDir abs else { };
        in
        lib.concatLists (
          lib.mapAttrsToList (
            name: ftype:
            let
              rel = "${r}/${name}";
              pkgJsonPath = src + "/${rel}/package.json";
            in
            if ftype == "directory" && builtins.pathExists pkgJsonPath then
              let
                parsed = builtins.fromJSON (builtins.readFile pkgJsonPath);
                pkgName = parsed.name or "";
              in
              lib.optional (pkgName != "") {
                name = pkgName;
                path = rel;
                typescript = builtins.pathExists (src + "/${rel}/tsconfig.json");
              }
            else
              [ ]
          ) entries
        );
    in
    lib.concatMap scanRoot roots;

  # Infer a package/app root directory from an entry path (e.g. `apps/web/src/index.ts` -> `apps/web`).
  inferTargetDirFromEntry =
    knownDirs: entry:
    let
      clean = cleanRelPath entry;
      matching = builtins.filter (
        d: d != "." && (clean == d || lib.hasPrefix "${d}/" clean)
      ) knownDirs;
      # Pick the longest matching known package dir
      bestMatch =
        if matching != [ ] then
          lib.foldl' (
            best: cur: if builtins.stringLength cur > builtins.stringLength best then cur else best
          ) "" matching
        else
          null;
      dirPart =
        let
          d = builtins.dirOf clean;
        in
        if d == "" then "." else cleanRelPath d;
    in
    if bestMatch != null then
      bestMatch
    else if builtins.baseNameOf dirPart == "src" then
      let
        parent = builtins.dirOf dirPart;
      in
      if parent == "" then "." else cleanRelPath parent
    else
      dirPart;

  # Checked-in reproducible WebAssembly evaluator accelerator (zero IFD).
  wasmEvalPath = ./nixpm-eval.wasm;

  resolveUseWasm =
    caller: requested:
    if requested && !(builtins ? wasm) then
      throw ''
        ${caller}: `useWasm = true` was requested, but `builtins.wasm` is not available in this Nix evaluator.
        Enable it on Determinate Nix with `--extra-experimental-features wasm-builtin`, or pass `useWasm = false`.
      ''
    else
      requested;

  # Pure-Nix / Wasm-accelerated zero-IFD auto-scoper for JS/TS monorepos.
  # Scans static `import`/`export`/`require` statements across target directories and
  # workspace packages (memoized per workspace directory so each package is scanned at
  # most once across any number of apps). When `builtins.wasm` is available
  # (`useWasm ? (builtins ? wasm)`), file lexing runs in compiled Wasm (real comment and
  # template-literal lexer).
  mkAutoScoper =
    {
      src,
      workspace ? [ ],
      packages ? null,
      typescript ? true,
      useWasm ? (builtins ? wasm),
    }:
    let
      effectiveUseWasm = resolveUseWasm "nixpm.lib.js.mkAutoScoper" useWasm;
      jsScanFilesWasm =
        if effectiveUseWasm then
          builtins.wasm {
            path = wasmEvalPath;
            function = "js_scan_files";
          }
        else
          null;
      explicitFromMap =
        if packages != null then
          lib.mapAttrsToList (pkgName: relPath: {
            name = pkgName;
            path = cleanRelPath relPath;
            inherit typescript;
          }) packages
        else
          [ ];
      discovered =
        if workspace == [ ] && packages == null then
          discoverWorkspacePackages src
        else
          [ ];
      allWsRaw =
        let
          explicitNames = toSet (map (m: m.name) (workspace ++ explicitFromMap));
        in
        workspace
        ++ explicitFromMap
        ++ builtins.filter (d: !(explicitNames ? ${d.name})) discovered;
      normWs = map (normalizeWorkspaceMember typescript) allWsRaw;
      wsByName = builtins.listToAttrs (map (m: { name = m.name; value = m; }) normWs);
      wsNames = builtins.attrNames wsByName;
      wsDirs = map (m: m.path) normWs;

      # Match a bare specifier against known workspace package names (`pkg` or `pkg/subpath`).
      matchWorkspacePkg =
        spec:
        lib.findFirst (
          pkgName: spec == pkgName || lib.hasPrefix "${pkgName}/" spec
        ) null wsNames;

      scanDirRaw =
        relDir:
        let
          files = collectJsFiles src relDir;
        in
        if files == [ ] || wsNames == [ ] then
          [ ]
        else if effectiveUseWasm then
          jsScanFilesWasm {
            inherit src files wsNames;
          }
        else
          let
            specs = lib.concatMap (
              f: extractJsImportSpecifiers (builtins.readFile (src + "/${f}"))
            ) files;
            matched = builtins.filter (x: x != null) (map matchWorkspacePkg specs);
          in
          lib.unique matched;

      # Lazily memoize scans per workspace package directory so shared workspace packages
      # are read and parsed AT MOST ONCE across any number of apps!
      wsScanByName = builtins.listToAttrs (
        map (m: {
          name = m.name;
          value = scanDirRaw m.path;
        }) normWs
      );
      wsScanByDir = builtins.listToAttrs (
        map (m: {
          name = m.path;
          value = wsScanByName.${m.name};
        }) normWs
      );
      scanDirForWs =
        relDir:
        if wsScanByDir ? ${relDir} then wsScanByDir.${relDir} else scanDirRaw relDir;

      closureFor =
        {
          targets ? [ ],
          entries ? [ ],
        }:
        let
          rootDirs = lib.unique (
            (map cleanRelPath targets) ++ (map (inferTargetDirFromEntry wsDirs) entries)
          );
          rootDirSet = toSet rootDirs;
          # If a target dir itself IS a workspace package, exclude it from `usedWorkspace` deps
          # (it's the target being built) unless another package depends on it.
          initialWs = lib.unique (lib.concatMap scanDirForWs rootDirs);
          closureNodes = builtins.genericClosure {
            startSet = map (n: { key = n; }) initialWs;
            operator =
              node:
              let
                m = wsByName.${node.key};
                scanned = scanDirForWs m.path;
                next = lib.unique (
                  builtins.filter (d: d != node.key && wsByName ? ${d}) (m.deps ++ scanned)
                );
              in
              map (d: { key = d; }) next;
          };
          usedNames = toSet (map (n: n.key) closureNodes);
          usedWorkspace = topoSortWorkspace (
            builtins.filter (m: (usedNames ? ${m.name}) && !(rootDirSet ? ${m.path})) normWs
          );
          dirs = lib.unique (rootDirs ++ (map (m: m.path) usedWorkspace));
        in
        {
          inherit dirs usedWorkspace;
        };

      scopeFor =
        {
          targets ? [ ],
          entries ? [ ],
          extraPaths ? [ ],
          keepRootConfig ? true,
          name ? "js-scoped-src",
        }:
        let
          c = closureFor { inherit targets entries; };
        in
        {
          src = scopeSrc {
            inherit
              src
              name
              extraPaths
              keepRootConfig
              ;
            inherit (c) dirs;
          };
          localDirs = c.dirs;
          workspace = c.usedWorkspace;
        };
    in
    {
      backend = if effectiveUseWasm then "wasm" else "nix";
      inherit
        src
        closureFor
        scopeFor
        ;
      packages = builtins.listToAttrs (map (m: { name = m.name; value = m.path; }) normWs);
    };

  mkEnv =
    {
      pkgs,
      registry,
      lockfile,
      targetSystem ? pkgs.stdenv.hostPlatform.system,
      registryName ? "default",
      checkRegistryRev ? true,
      src ? null,
      typescript ? true,
      nodeTrack ? null,
      typescriptTrack ? null,
      workspace ? [ ],
      app ? null,
      useWasm ? (builtins ? wasm),
      nixpm ? null,
    }:
    let
      buildSystem = pkgs.stdenv.buildPlatform.system;
      nixpmPkg = if nixpm != null then nixpm else self.packages.${buildSystem}.nixpm;
      defaultSrc = src;
      defaultTypescript = typescript;
      defaultWorkspace = workspace;
      effectiveUseWasm = resolveUseWasm "nixpm.lib.js.mkEnv" useWasm;

      rawLock =
        if builtins.isAttrs lockfile then
          lockfile
        else
          builtins.fromJSON (builtins.readFile lockfile);

      lock =
        if (rawLock.schema or "") == "nixpm.lock/v3" then
          rawLock
        else
          throw ''
            nixpm.lib.js.mkEnv: unsupported lockfile schema `${rawLock.schema or ""}` (expected `nixpm.lock/v3`).
            Regenerate nixpm.lock with: nixpm install
          '';

      lockReg =
        if lock ? registries && lock.registries ? ${registryName} then
          lock.registries.${registryName}
        else if registryName == "default" && lock ? registry then
          lock.registry
        else
          { };
      lockRev = lockReg.rev or "";
      regRev = registry.rev or (registry.sourceInfo.rev or "");

      checkedRegistry =
        if checkRegistryRev && lockRev != "" && regRev != "" && lockRev != regRev then
          throw ''
            nixpm.lib.js.mkEnv: registry revision mismatch between nixpm.lock and flake input `registry`!
              nixpm.lock (${registryName}): ${lockRev}
              flake input `registry`:       ${regRev}
            Fix:
              - Sync nixpm.lock to flake.lock:  nixpm lock --sync-flake ./flake.lock
              - Or update flake.lock input:     nix flake update nixpm-registry
              - Or bypass during local dev:     checkRegistryRev = false
          ''
        else
          registry;

      effectiveNodeTrack =
        if nodeTrack != null then
          toString nodeTrack
        else if (lock.toolchainTracks or { }) ? node && lock.toolchainTracks.node != "" then
          toString lock.toolchainTracks.node
        else
          null;
      effectiveTypescriptTrack =
        if typescriptTrack != null then
          toString typescriptTrack
        else if (lock.toolchainTracks or { }) ? typescript && lock.toolchainTracks.typescript != "" then
          toString lock.toolchainTracks.typescript
        else
          null;

      rawBuildTc =
        checkedRegistry.toolchainPackages.${buildSystem}
          or (throw "nixpm.lib.js.mkEnv: registry has no toolchainPackages for buildSystem `${buildSystem}`");
      rawTargetTc =
        checkedRegistry.toolchainPackages.${targetSystem}
          or (throw "nixpm.lib.js.mkEnv: registry has no toolchainPackages for targetSystem `${targetSystem}`");

      resolveNodeFor =
        sys: fallback:
        let
          nodeTracks = (checkedRegistry.tracks or { }).${sys}.node or null;
        in
        if effectiveNodeTrack == null then
          fallback
        else if nodeTracks == null then
          throw ''
            nixpm.lib.js.mkEnv: `nodeTrack = "${effectiveNodeTrack}"` requested, but the pinned registry does not export `tracks.${sys}.node`.
            Update your `nixpm-registry` input or omit `nodeTrack` / `[toolchain].node`.
          ''
        else if nodeTracks ? ${effectiveNodeTrack} then
          nodeTracks.${effectiveNodeTrack}.nodejs
        else
          throw ''
            nixpm.lib.js.mkEnv: unknown Node.js toolchain track `${effectiveNodeTrack}` for `${sys}`.
            Supported Node.js tracks: ${builtins.concatStringsSep ", " (builtins.attrNames nodeTracks)}
          '';

      resolveTsFor =
        sys: fallback:
        let
          tsTracks = (checkedRegistry.tracks or { }).${sys}.typescript or null;
        in
        if effectiveTypescriptTrack == null then
          fallback
        else if tsTracks == null then
          throw ''
            nixpm.lib.js.mkEnv: `typescriptTrack = "${effectiveTypescriptTrack}"` requested, but the pinned registry does not export `tracks.${sys}.typescript`.
            Update your `nixpm-registry` input or omit `typescriptTrack` / `[toolchain].typescript`.
          ''
        else if tsTracks ? ${effectiveTypescriptTrack} then
          tsTracks.${effectiveTypescriptTrack}.typescript
        else
          throw ''
            nixpm.lib.js.mkEnv: unknown TypeScript toolchain track `${effectiveTypescriptTrack}` for `${sys}`.
            Supported TypeScript tracks: ${builtins.concatStringsSep ", " (builtins.attrNames tsTracks)}
          '';

      buildTc = rawBuildTc // {
        nodejs = resolveNodeFor buildSystem rawBuildTc.nodejs;
        typescript = resolveTsFor buildSystem rawBuildTc.typescript;
      };
      targetTc = rawTargetTc // {
        nodejs = resolveNodeFor targetSystem rawTargetTc.nodejs;
        typescript = resolveTsFor targetSystem rawTargetTc.typescript;
      };
      targetPkgs =
        checkedRegistry.packages.${targetSystem}
          or (throw "nixpm.lib.js.mkEnv: registry has no packages for targetSystem `${targetSystem}`");

      toolchain = {
        nodejs = buildTc.nodejs;
        typescript = buildTc.typescript;
        esbuild = buildTc.esbuild;
        targetNodejs = targetTc.nodejs;
        nixpm = nixpmPkg;
      };

      appScope =
        if app != null then
          if lock ? apps && lock.apps ? ${app} then
            lock.apps.${app}
          else
            throw "nixpm.lib.js.mkEnv: app `${app}` not found in nixpm.lock"
        else
          null;
      appPkgSet = if appScope != null then toSet (appScope.packages or [ ]) else null;
      appDirectAliases =
        if appScope != null then
          builtins.listToAttrs (
            map (d: {
              name = d.id or "";
              value = d.alias or "";
            }) (appScope.direct or [ ])
          )
        else
          null;

      # Parse compact nixpm.lock/v3 (`lock.js = { "name@ver" = { d, a, ... }; }`).
      rawJsPkgs = lib.mapAttrsToList (
        key: entry:
        let
          sp = splitPkgKey key;
          id = "js/${sp.name}@${sp.version}";
        in
        {
          inherit (sp) name version;
          inherit id;
          direct =
            if appDirectAliases != null then
              appDirectAliases ? ${id}
            else
              (entry.d or false);
          alias =
            if appDirectAliases != null && appDirectAliases ? ${id} then
              appDirectAliases.${id}
            else
              (entry.a or "");
        }
      ) (lock.js or { });

      filteredJsPkgs =
        if appPkgSet != null then
          builtins.filter (p: appPkgSet ? ${p.id}) rawJsPkgs
        else
          rawJsPkgs;

      lockedPackages = map (
        p:
        let
          attr = "js/${p.name}";
          drv =
            if targetPkgs ? ${attr} then
              targetPkgs.${attr}
            else
              throw ''
                nixpm.lib.js.mkEnv: locked JS package `${attr}` (${p.version or "unknown"}) not found in registry.packages.${targetSystem}.
                Ensure `nixpm.lock` and your `nixpm-registry` flake input are synced (`nixpm lock --sync-flake ./flake.lock`).
              '';
          pm = drv.passthru.nixpm or { };
          importName = if p.alias != "" then p.alias else (pm.importName or (pm.defaultAlias or p.name));
        in
        {
          inherit (p) name direct;
          version = p.version or (drv.version or "0.0.0");
          inherit drv importName;
          typesDrv = drv.types or null;
          binaries = pm.binaries or [ ];
          nativeDeps = pm.nativeDeps or [ ];
        }
      ) filteredJsPkgs;

      directPackages = builtins.filter (p: p.direct) lockedPackages;

      # Build a zero-copy symlinked `node_modules/` tree for all direct JS dependencies.
      # When `includeTypes = true`, merges `${drv}/lib` and `${drv.types}/lib` (`.d.ts` declarations)
      # via directory symlinks — identical to `internal/shim/js.go`'s `mergeDirSymlinks`!
      mkNodeModules =
        {
          includeTypes ? true,
          name ? (if includeTypes then "nixpm-node-modules" else "nixpm-node-modules-runtime"),
        }:
        let
          entriesFile = pkgs.writeText "${name}-entries.tsv" (
            lib.concatMapStrings (
              p:
              let
                tPath = if includeTypes && p.typesDrv != null then "${p.typesDrv}/lib" else "";
              in
              "${p.importName}\t${p.drv}\t${tPath}\n"
            ) directPackages
          );
        in
        pkgs.runCommand name { } ''
          mkdir -p "$out"

          merge_dir_symlinks() {
            local out_dir="$1"
            local types_dir="$2"
            local dst_dir="$3"
            mkdir -p "$dst_dir"
            local item base
            for item in "$out_dir"/* "$out_dir"/.[!.]* "$out_dir"/..?*; do
              [ -e "$item" ] || [ -L "$item" ] || continue
              base="$(basename "$item")"
              if [ "$base" != "node_modules" ] && [ -d "$item" ] && [ -d "$types_dir/$base" ] && [ ! -L "$item" ] && [ ! -L "$types_dir/$base" ]; then
                merge_dir_symlinks "$item" "$types_dir/$base" "$dst_dir/$base"
              else
                ln -s "$item" "$dst_dir/$base"
              fi
            done
            for item in "$types_dir"/* "$types_dir"/.[!.]* "$types_dir"/..?*; do
              [ -e "$item" ] || [ -L "$item" ] || continue
              base="$(basename "$item")"
              [ "$base" = "node_modules" ] && continue
              if [ ! -e "$dst_dir/$base" ] && [ ! -L "$dst_dir/$base" ]; then
                ln -s "$item" "$dst_dir/$base"
              fi
            done
          }

          dir_has_dts() {
            local d="$1"
            [ -d "$d" ] || return 1
            find "$d" -maxdepth 6 -path "$d/node_modules" -prune -o \
              \( -name '*.d.ts' -o -name '*.d.mts' -o -name '*.d.cts' \) -print -quit | grep -q .
          }

          while IFS=$'\t' read -r import_name pkg_out types_lib || [ -n "$import_name" ]; do
            [ -z "$import_name" ] && continue
            dst="$out/$import_name"
            mkdir -p "$(dirname "$dst")"
            if [ -n "$types_lib" ] && dir_has_dts "$types_lib"; then
              merge_dir_symlinks "$pkg_out/lib" "$types_lib" "$dst"
            else
              ln -s "$pkg_out/lib" "$dst"
            fi
            if [ -d "$pkg_out/bin" ]; then
              mkdir -p "$out/.bin"
              for b in "$pkg_out/bin"/*; do
                [ -e "$b" ] || continue
                bname="$(basename "$b")"
                ln -sf "$b" "$out/.bin/$bname"
              done
            fi
          done < "${entriesFile}"
        '';

      nodeModules = mkNodeModules { includeTypes = true; };
      nodeModulesRuntime = mkNodeModules { includeTypes = false; };

      tsconfigBase = pkgs.writeText "tsconfig.nixpm.json" (
        builtins.toJSON {
          compilerOptions = {
            target = "ES2022";
            module = "NodeNext";
            moduleResolution = "NodeNext";
            strict = true;
            skipLibCheck = true;
            esModuleInterop = true;
          };
        }
      );

      # Reusable shell snippet for custom JS/TS checks (lint, codegen, bundling, tests):
      # copies `$src` to a writable work dir, populates `node_modules` with zero-copy symlinks
      # (supporting overlaying local workspace packages), and puts pinned `node`, `tsc`, `esbuild`,
      # and `node_modules/.bin` on `PATH`.
      mkNodeModulesShellSetup =
        {
          nodeModulesTree ? nodeModules,
          workDir ? "work",
          writableNodeModules ? true,
        }:
        ''
          export HOME="$TMPDIR/home"
          export NO_UPDATE_NOTIFIER=1
          export PATH="${buildTc.nodejs}/bin:${buildTc.typescript}/bin:${buildTc.esbuild}/bin:$PATH"
          mkdir -p "$HOME" "$TMPDIR/${workDir}"
          cp -r "$src/." "$TMPDIR/${workDir}/"
          chmod -R u+w "$TMPDIR/${workDir}"
          cd "$TMPDIR/${workDir}"
          rm -rf node_modules
          ${
            if writableNodeModules then
              ''
                mkdir -p node_modules
                for _nm_entry in "${nodeModulesTree}"/* "${nodeModulesTree}"/.bin; do
                  [ -e "$_nm_entry" ] || [ -L "$_nm_entry" ] || continue
                  _nm_base="$(basename "$_nm_entry")"
                  if [ "''${_nm_base#@}" != "$_nm_base" ] && [ -d "$_nm_entry" ]; then
                    mkdir -p "node_modules/$_nm_base"
                    for _scoped in "$_nm_entry"/*; do
                      [ -e "$_scoped" ] || [ -L "$_scoped" ] || continue
                      ln -s "$_scoped" "node_modules/$_nm_base/$(basename "$_scoped")"
                    done
                  else
                    ln -s "$_nm_entry" "node_modules/$_nm_base"
                  fi
                done
              ''
            else
              ''
                ln -s "${nodeModulesTree}" node_modules
              ''
          }
          if [ -d "$PWD/node_modules/.bin" ]; then
            export PATH="$PWD/node_modules/.bin:$PATH"
          fi
        '';

      # Compile and link local workspace JS/TS packages into `./node_modules/<name>`.
      mkBuildWorkspaceScript =
        wsMembers:
        let
          ordered = topoSortWorkspace wsMembers;
        in
        lib.concatMapStringsSep "\n" (
          m:
          ''
            _ws_dir="$PWD/${m.path}"
            if [ ! -d "$_ws_dir" ]; then
              echo "nixpm.lib.js: workspace package ${m.name} directory not found: ${m.path}" >&2
              exit 1
            fi
            ${lib.optionalString m.typescript ''
              if [ -f "$_ws_dir/tsconfig.json" ]; then
                (cd "$_ws_dir" && "${buildTc.typescript}/bin/tsc" -p tsconfig.json)
              else
                (cd "$_ws_dir" && "${buildTc.typescript}/bin/tsc" \
                  --target ES2022 \
                  --module NodeNext \
                  --moduleResolution NodeNext \
                  --declaration \
                  --strict \
                  --skipLibCheck \
                  --outDir "$_ws_dir/${m.outDir}" \
                  "$_ws_dir/${m.entry}")
              fi
              if [ -f "$_ws_dir/package.json" ] && [ ! -e "$_ws_dir/${m.outDir}/package.json" ]; then
                cp "$_ws_dir/package.json" "$_ws_dir/${m.outDir}/package.json"
              fi
            ''}
            _ws_target="${if m.typescript then "$_ws_dir/${m.outDir}" else "$_ws_dir"}"
            mkdir -p "$(dirname "$PWD/node_modules/${m.name}")"
            rm -rf "$PWD/node_modules/${m.name}"
            ln -s "$_ws_target" "$PWD/node_modules/${m.name}"
          ''
        ) ordered;

      # Run `node --test` on explicit `testFiles` or auto-discovered `*.test.{ts,js,mjs,cjs}`.
      mkRunJsTestsScript =
        {
          testFiles ? null,
          testNamePattern ? "",
          extraFlags ? [ ],
        }:
        let
          extraFlagsList =
            lib.optionals (testNamePattern != "") [
              "--test-name-pattern"
              testNamePattern
            ]
            ++ extraFlags;
          extraFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg extraFlagsList;
        in
        if testFiles != null then
          ''
            "${buildTc.nodejs}/bin/node" --test ${extraFlagsStr} ${lib.concatMapStringsSep " " lib.escapeShellArg testFiles}
          ''
        else
          ''
            mapfile -t _nixpm_test_files < <(
              find . \
                \( -name node_modules -o -name .git -o -name .nixpm -o -name dist -o -name build \) -prune -o \
                -type f \( -name '*.test.ts' -o -name '*.test.js' -o -name '*.test.mjs' -o -name '*.test.cjs' \) \
                -print | sort
            )
            if [ "''${#_nixpm_test_files[@]}" -eq 0 ]; then
              echo "nixpm.lib.js: no *.test.{ts,js,mjs,cjs} files found" >&2
              exit 1
            fi
            "${buildTc.nodejs}/bin/node" --test ${extraFlagsStr} "''${_nixpm_test_files[@]}"
          '';

      defaultCleanSrc =
        if defaultSrc != null then
          mkCleanSrc {
            src = defaultSrc;
            name = "js-clean-src";
          }
        else
          null;

      defaultAutoScoper =
        if defaultSrc != null then
          mkAutoScoper {
            src = defaultSrc;
            workspace = defaultWorkspace;
            typescript = defaultTypescript;
            useWasm = effectiveUseWasm;
          }
        else
          null;

      mkEnvCleanSrc =
        rawArg:
        if builtins.isString rawArg then
          if defaultSrc != null then
            mkCleanSrc {
              src = defaultSrc;
              name = rawArg;
            }
          else
            throw "nixpm.lib.js.mkCleanSrc: pass `src = ./js;` on mkEnv or pass `{ src = ./js; name = \"...\"; }`"
        else
          mkCleanSrc (
            (lib.optionalAttrs (defaultSrc != null) { src = defaultSrc; }) // rawArg
          );

      buildApplication =
        {
          pname,
          version ? "0.0.0",
          src ? defaultSrc,
          entry ? (if defaultTypescript then "src/index.ts" else "src/index.mjs"),
          typescript ? defaultTypescript,
          bundle ? false,
          bundleFormat ? "esm",
          typecheck ? typescript,
          outDir ? "dist",
          tsconfig ? null,
          workspace ? defaultWorkspace,
          autoScope ? false,
          autoScoper ? null,
          targetDir ? null,
          extraSrcPaths ? [ ],
          binName ? pname,
          tscFlags ? [ ],
          esbuildFlags ? [ ],
          env ? { },
          doCheck ? false,
          checkFlags ? [ ],
          testFiles ? null,
          nativeBuildInputs ? [ ],
          nativeCheckInputs ? [ ],
          preBuild ? "",
          postBuild ? "",
          preCheck ? "",
          postCheck ? "",
          postInstall ? "",
          meta ? { },
        }:
        let
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.js.buildApplication (${pname}): `src` is required (pass `src = ./js;` here or on `mkEnv`)";

          normWsAll = map (normalizeWorkspaceMember typescript) workspace;

          scopedResult =
            if autoScope || autoScoper != null then
              let
                scoper =
                  if autoScoper != null then
                    autoScoper
                  else if defaultAutoScoper != null && baseSrc == defaultSrc && workspace == defaultWorkspace then
                    defaultAutoScoper
                  else
                    mkAutoScoper {
                      src = baseSrc;
                      inherit workspace typescript;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${pname}-src";
                targets = lib.optional (targetDir != null) targetDir;
                entries = [ entry ];
                extraPaths = extraSrcPaths;
              }
            else
              {
                src =
                  if defaultCleanSrc != null && baseSrc == defaultSrc then
                    defaultCleanSrc
                  else
                    mkCleanSrc {
                      src = baseSrc;
                      name = "${pname}-src";
                    };
                localDirs = null;
                workspace = normWsAll;
              };

          effectiveWs = scopedResult.workspace;
          tscFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg tscFlags;
          esbuildFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg esbuildFlags;
          bundleExt = if bundleFormat == "cjs" then "cjs" else "mjs";
          entryNoExt =
            lib.removeSuffix ".tsx" (
              lib.removeSuffix ".ts" (
                lib.removeSuffix ".mts" (lib.removeSuffix ".cts" (cleanRelPath entry))
              )
            );
          entryWithoutSrc = lib.removePrefix "src/" entryNoExt;
          entryBaseNoExt = builtins.baseNameOf entryNoExt;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            pname
            version
            env
            doCheck
            ;
          src = scopedResult.src;
          meta = {
            mainProgram = binName;
          } // meta;
          dontUnpack = true;
          dontConfigure = true;

          nativeBuildInputs =
            [
              buildTc.nodejs
              buildTc.typescript
            ]
            ++ lib.optional bundle buildTc.esbuild
            ++ nativeBuildInputs;

          inherit nativeCheckInputs;

          buildPhase = ''
            runHook preBuild
            ${mkNodeModulesShellSetup {
              nodeModulesTree = nodeModules;
              workDir = "work";
              writableNodeModules = true;
            }}
            ${preBuild}
            ${mkBuildWorkspaceScript effectiveWs}

            ${
              if bundle then
                ''
                  ${lib.optionalString (typescript && typecheck) ''
                    if [ -n ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} ]; then
                      "${buildTc.typescript}/bin/tsc" -p ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} --noEmit ${tscFlagsStr}
                    elif [ -f tsconfig.json ]; then
                      "${buildTc.typescript}/bin/tsc" -p tsconfig.json --noEmit ${tscFlagsStr}
                    else
                      "${buildTc.typescript}/bin/tsc" --noEmit --target ES2022 --module NodeNext --moduleResolution NodeNext --strict --skipLibCheck ${tscFlagsStr} ${lib.escapeShellArg entry}
                    fi
                  ''}
                  mkdir -p "$TMPDIR/bundled"
                  "${buildTc.esbuild}/bin/esbuild" ${lib.escapeShellArg entry} \
                    --bundle \
                    --platform=node \
                    --format=${lib.escapeShellArg bundleFormat} \
                    ${esbuildFlagsStr} \
                    --outfile="$TMPDIR/bundled/index.${bundleExt}"
                ''
              else if typescript then
                ''
                  if [ -n ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} ]; then
                    "${buildTc.typescript}/bin/tsc" -p ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} ${tscFlagsStr}
                  elif [ -f tsconfig.json ]; then
                    "${buildTc.typescript}/bin/tsc" -p tsconfig.json ${tscFlagsStr}
                  else
                    "${buildTc.typescript}/bin/tsc" \
                      --target ES2022 \
                      --module NodeNext \
                      --moduleResolution NodeNext \
                      --strict \
                      --skipLibCheck \
                      --outDir ${lib.escapeShellArg outDir} \
                      ${tscFlagsStr} \
                      ${lib.escapeShellArg entry}
                  fi
                ''
              else
                ''
                  "${buildTc.nodejs}/bin/node" --check ${lib.escapeShellArg entry}
                ''
            }
            ${postBuild}
            runHook postBuild
          '';

          checkPhase = ''
            runHook preCheck
            cd "$TMPDIR/work"
            ${preCheck}
            ${mkRunJsTestsScript {
              inherit testFiles;
              extraFlags = checkFlags;
            }}
            ${postCheck}
            runHook postCheck
          '';

          installPhase = ''
            runHook preInstall
            mkdir -p "$out/bin" "$out/lib"
            cd "$TMPDIR/work"
            ${
              if bundle then
                ''
                  cp "$TMPDIR/bundled/index.${bundleExt}" "$out/lib/index.${bundleExt}"
                  _run_entry="$out/lib/index.${bundleExt}"
                ''
              else
                ''
                  if [ -f package.json ]; then
                    cp package.json "$out/lib/package.json"
                  fi
                  ${
                    if typescript then
                      ''
                        cp -r "${outDir}/." "$out/lib/"
                        _run_entry=""
                        for _cand in \
                          "$out/lib/${entryWithoutSrc}.js" \
                          "$out/lib/${entryNoExt}.js" \
                          "$out/lib/${entryBaseNoExt}.js" \
                          "$out/lib/${entryWithoutSrc}.mjs" \
                          "$out/lib/${entryBaseNoExt}.mjs"; do
                          if [ -f "$_cand" ]; then
                            _run_entry="$_cand"
                            break
                          fi
                        done
                        if [ -z "$_run_entry" ]; then
                          echo "nixpm.lib.js: could not locate compiled JS entry in $out/lib (from ${entry})" >&2
                          find "$out/lib" -maxdepth 4 >&2
                          exit 1
                        fi
                      ''
                    else
                      ''
                        cp -r . "$out/lib/"
                        rm -rf "$out/lib/node_modules"
                        _run_entry="$out/lib/${cleanRelPath entry}"
                      ''
                  }
                  # Link runtime-only node_modules (+ compiled local workspace packages) into $out/lib/node_modules
                  mkdir -p "$out/lib/node_modules"
                  for _nm_entry in "${nodeModulesRuntime}"/*; do
                    [ -e "$_nm_entry" ] || [ -L "$_nm_entry" ] || continue
                    _nm_base="$(basename "$_nm_entry")"
                    if [ "''${_nm_base#@}" != "$_nm_base" ] && [ -d "$_nm_entry" ]; then
                      mkdir -p "$out/lib/node_modules/$_nm_base"
                      for _scoped in "$_nm_entry"/*; do
                        [ -e "$_scoped" ] || [ -L "$_scoped" ] || continue
                        ln -s "$_scoped" "$out/lib/node_modules/$_nm_base/$(basename "$_scoped")"
                      done
                    else
                      ln -s "$_nm_entry" "$out/lib/node_modules/$_nm_base"
                    fi
                  done
                  ${lib.concatMapStringsSep "\n" (
                    m:
                    let
                      wsSrcRel = if m.typescript then "${m.path}/${m.outDir}" else m.path;
                    in
                    ''
                      mkdir -p "$out/lib/node_modules/${m.name}"
                      cp -r "$TMPDIR/work/${wsSrcRel}/." "$out/lib/node_modules/${m.name}/"
                    ''
                  ) (topoSortWorkspace effectiveWs)}
                ''
            }
            cat > "$out/bin/${binName}" <<EOF
            #!${pkgs.runtimeShell}
            exec "${targetTc.nodejs}/bin/node" "$_run_entry" "\$@"
            EOF
            chmod +x "$out/bin/${binName}"
            test -x "$out/bin/${binName}"
            ${postInstall}
            runHook postInstall
          '';

          passthru = {
            inherit (scopedResult) localDirs;
          };
        };

      mkTestCheck =
        {
          name ? "js-test",
          src ? defaultSrc,
          testFiles ? null,
          testNamePattern ? "",
          extraFlags ? [ ],
          workspace ? defaultWorkspace,
          autoScope ? false,
          autoScoper ? null,
          scopeTargets ? null,
          extraSrcPaths ? [ ],
          nativeBuildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.js.mkTestCheck (${name}): `src` is required (pass `src = ./js;` here or on `mkEnv`)";
          normWsAll = map (normalizeWorkspaceMember defaultTypescript) workspace;
          useAutoScope = autoScope || autoScoper != null || scopeTargets != null;
          scopedResult =
            if useAutoScope then
              let
                scoper =
                  if autoScoper != null then
                    autoScoper
                  else if defaultAutoScoper != null && baseSrc == defaultSrc && workspace == defaultWorkspace then
                    defaultAutoScoper
                  else
                    mkAutoScoper {
                      src = baseSrc;
                      inherit workspace;
                      typescript = defaultTypescript;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${name}-src";
                targets = if scopeTargets != null then scopeTargets else [ "." ];
                entries = if testFiles != null then testFiles else [ ];
                extraPaths = extraSrcPaths;
              }
            else
              {
                src =
                  if defaultCleanSrc != null && baseSrc == defaultSrc then
                    defaultCleanSrc
                  else
                    mkCleanSrc {
                      src = baseSrc;
                      name = "${name}-src";
                    };
                workspace = normWsAll;
              };
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            env
            ;
          src = scopedResult.src;
          dontUnpack = true;
          dontConfigure = true;
          dontInstall = true;

          nativeBuildInputs = [
            buildTc.nodejs
            buildTc.typescript
          ] ++ nativeBuildInputs;

          buildPhase = ''
            ${mkNodeModulesShellSetup {
              nodeModulesTree = nodeModules;
              workDir = "work";
              writableNodeModules = true;
            }}
            ${preCheck}
            ${mkBuildWorkspaceScript scopedResult.workspace}
            ${mkRunJsTestsScript {
              inherit testFiles testNamePattern extraFlags;
            }}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      mkLintCheck =
        {
          name ? "js-lint",
          src ? defaultSrc,
          entry ? null,
          checkTypecheck ? true,
          checkEslint ? false,
          eslint ? null,
          eslintArgs ? [ "." ],
          tsconfig ? null,
          tscFlags ? [ ],
          workspace ? defaultWorkspace,
          autoScope ? false,
          autoScoper ? null,
          scopeTargets ? null,
          extraSrcPaths ? [ ],
          extraChecks ? "",
          nativeBuildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.js.mkLintCheck (${name}): `src` is required (pass `src = ./js;` here or on `mkEnv`)";
          normWsAll = map (normalizeWorkspaceMember defaultTypescript) workspace;
          useAutoScope = autoScope || autoScoper != null || scopeTargets != null;
          scopedResult =
            if useAutoScope then
              let
                scoper =
                  if autoScoper != null then
                    autoScoper
                  else if defaultAutoScoper != null && baseSrc == defaultSrc && workspace == defaultWorkspace then
                    defaultAutoScoper
                  else
                    mkAutoScoper {
                      src = baseSrc;
                      inherit workspace;
                      typescript = defaultTypescript;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${name}-src";
                targets = if scopeTargets != null then scopeTargets else [ ];
                entries = lib.optional (entry != null) entry;
                extraPaths = extraSrcPaths;
              }
            else
              {
                src =
                  if defaultCleanSrc != null && baseSrc == defaultSrc then
                    defaultCleanSrc
                  else
                    mkCleanSrc {
                      src = baseSrc;
                      name = "${name}-src";
                    };
                workspace = normWsAll;
              };
          tscFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg tscFlags;
          eslintArgsStr = lib.concatMapStringsSep " " lib.escapeShellArg eslintArgs;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            env
            ;
          src = scopedResult.src;
          dontUnpack = true;
          dontConfigure = true;
          dontInstall = true;

          nativeBuildInputs =
            [
              buildTc.nodejs
              buildTc.typescript
            ]
            ++ lib.optional (checkEslint && eslint != null) eslint
            ++ nativeBuildInputs;

          buildPhase = ''
            ${mkNodeModulesShellSetup {
              nodeModulesTree = nodeModules;
              workDir = "work";
              writableNodeModules = true;
            }}
            ${preCheck}
            ${mkBuildWorkspaceScript scopedResult.workspace}

            ${lib.optionalString checkTypecheck ''
              if [ -n ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} ]; then
                "${buildTc.typescript}/bin/tsc" -p ${lib.escapeShellArg (if tsconfig != null then toString tsconfig else "")} --noEmit ${tscFlagsStr}
              elif [ -f tsconfig.json ]; then
                "${buildTc.typescript}/bin/tsc" -p tsconfig.json --noEmit ${tscFlagsStr}
              elif [ -n ${lib.escapeShellArg (if entry != null then entry else "")} ]; then
                "${buildTc.typescript}/bin/tsc" --noEmit --target ES2022 --module NodeNext --moduleResolution NodeNext --strict --skipLibCheck ${tscFlagsStr} ${lib.escapeShellArg (if entry != null then entry else "")}
              else
                mapfile -t _nixpm_ts_files < <(
                  find . \
                    \( -name node_modules -o -name .git -o -name .nixpm -o -name dist -o -name build \) -prune -o \
                    -type f \( -name '*.ts' -o -name '*.tsx' \) ! -name '*.d.ts' \
                    -print | sort
                )
                if [ "''${#_nixpm_ts_files[@]}" -gt 0 ]; then
                  "${buildTc.typescript}/bin/tsc" --noEmit --target ES2022 --module NodeNext --moduleResolution NodeNext --strict --skipLibCheck ${tscFlagsStr} "''${_nixpm_ts_files[@]}"
                fi
              fi
            ''}

            ${lib.optionalString checkEslint ''
              ${if eslint != null then ''"${eslint}/bin/eslint"'' else "eslint"} ${eslintArgsStr}
            ''}

            ${extraChecks}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      devShellPackages = [
        nixpmPkg
        buildTc.nodejs
        buildTc.typescript
        buildTc.esbuild
      ];

      # Zero-config shellHook for offline local `node`, `tsc`, `esbuild`, and TypeScript LSP
      # without running `npm install`!
      mkDevShellHook =
        rawArg:
        let
          hookArgs =
            if rawArg == null then
              { }
            else if builtins.isAttrs rawArg then
              rawArg
            else
              { jsDir = rawArg; };
          jsDir = cleanRelPath (hookArgs.jsDir or ".");
          nmTree = hookArgs.nodeModules or nodeModules;
          addBinToPath = hookArgs.addBinToPath or true;
        in
        ''
          _nixpm_repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
          _nixpm_js_dir="$_nixpm_repo_root${lib.optionalString (jsDir != ".") "/${jsDir}"}"
          if [ -d "$_nixpm_js_dir" ]; then
            if [ -L "$_nixpm_js_dir/node_modules" ] || [ ! -e "$_nixpm_js_dir/node_modules" ]; then
              rm -f "$_nixpm_js_dir/node_modules"
              ln -s "${nmTree}" "$_nixpm_js_dir/node_modules"
            fi
          fi
          ${lib.optionalString addBinToPath ''
            if [ -d "${nmTree}/.bin" ]; then
              export PATH="${nmTree}/.bin:$PATH"
            fi
          ''}
          unset _nixpm_repo_root _nixpm_js_dir
        '';
    in
    {
      inherit
        buildSystem
        targetSystem
        toolchain
        lockedPackages
        directPackages
        nodeModules
        nodeModulesRuntime
        mkNodeModules
        tsconfigBase
        mkNodeModulesShellSetup
        mkAutoScoper
        scopeSrc
        buildApplication
        mkTestCheck
        mkLintCheck
        devShellPackages
        mkDevShellHook
        ;
      lockfile = lock;
      nodeTrack = effectiveNodeTrack;
      typescriptTrack = effectiveTypescriptTrack;
      autoScoper = defaultAutoScoper;
      wasmEnabled = effectiveUseWasm;
      cleanSrc = defaultCleanSrc;
      mkCleanSrc = mkEnvCleanSrc;
    };
in
{
  inherit
    mkEnv
    mkAutoScoper
    mkCleanSrc
    scopeSrc
    ;
}
