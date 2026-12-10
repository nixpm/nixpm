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

  toCrateIdent = name: builtins.replaceStrings [ "-" ] [ "_" ] name;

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

  # Split `<name>@<version>` lockfile v3 keys into `{ name, version }`.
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

  # Clean Rust source tree filter dropping `.git`, `.nixpm`, `target`, `vendor`, `node_modules`, and `result*`.
  mkCleanSrc =
    rawArg:
    let
      cleanArgs = if builtins.isAttrs rawArg then rawArg else { src = rawArg; };
      src = cleanArgs.src;
      name = cleanArgs.name or "rust-clean-src";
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
            || base == "target"
            || base == "vendor"
            || base == "node_modules"
            || lib.hasPrefix "result" base
          )
        else
          !(base == ".DS_Store");
    };

  # Pure-Nix per-target source scoping helper for multi-crate Rust workspaces.
  scopeSrc =
    {
      src,
      dirs ? [ ],
      extraPaths ? [ ],
      name ? "rust-scoped-src",
    }:
    let
      allDirs = lib.unique (map cleanRelPath dirs);
      allExtraPaths = lib.unique (map cleanRelPath extraPaths);
      keepPrefixes = lib.unique (allDirs ++ allExtraPaths);
      traverseDirSet = toSet (lib.concatMap ancestorsOf keepPrefixes);
      hasPrefixIn =
        prefixes: rel:
        lib.any (p: p == "." || rel == p || lib.hasPrefix "${p}/" rel) prefixes;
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
            || base == "target"
            || base == "vendor"
            || base == "node_modules"
            || lib.hasPrefix "result" base
          then
            false
          else
            (traverseDirSet ? ${rel}) || (hasPrefixIn keepPrefixes rel)
        else if base == ".DS_Store" then
          false
        else
          hasPrefixIn keepPrefixes rel;
    };

  # Collect all `.rs` files recursively inside a directory (pure Nix, zero IFD).
  collectRsFiles =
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
            || name == "target"
            || name == "vendor"
            || name == "node_modules"
            || lib.hasPrefix "result" name
          then
            [ ]
          else
            collectRsFiles root rel
        else if (ftype == "regular" || ftype == "symlink") && lib.hasSuffix ".rs" name then
          [ rel ]
        else
          [ ]
      ) entries
    );

  # Pure-Nix scanner finding referenced crate identifiers in a `.rs` file.
  # Matches `use <ident>`, `extern crate <ident>`, `<ident>::`, and `<ident>!(`.
  extractRustCrateRefs =
    content:
    let
      tokens = builtins.split "([A-Za-z_][A-Za-z0-9_]*)[[:space:]]*(::|!\\()" content;
      useTokens = builtins.split "(^|[\n;[:space:]])(use|extern[[:space:]]+crate)[[:space:]]+([A-Za-z_][A-Za-z0-9_]*)" content;
      fromPath = builtins.concatMap (
        x: if builtins.isList x then [ (builtins.elemAt x 0) ] else [ ]
      ) tokens;
      fromUse = builtins.concatMap (
        x: if builtins.isList x then [ (builtins.elemAt x 2) ] else [ ]
      ) useTokens;
    in
    lib.unique (fromPath ++ fromUse);

  # Infer a crate's root directory from an entry path (e.g. `crates/foo/src/main.rs` -> `crates/foo`).
  crateDirFromEntry =
    entry:
    let
      clean = cleanRelPath entry;
      d = builtins.dirOf clean;
      dClean = if d == "" then "." else cleanRelPath d;
    in
    if builtins.baseNameOf dClean == "src" then
      let
        parent = builtins.dirOf dClean;
      in
      if parent == "" then "." else cleanRelPath parent
    else
      dClean;

  # Normalize a workspace member attrset.
  normalizeWorkspaceMember =
    defaultEdition: m:
    let
      ident = toCrateIdent m.name;
    in
    {
      name = m.name;
      inherit ident;
      path = cleanRelPath (m.path or m.name);
      entry = m.entry or "src/lib.rs";
      edition = toString (m.edition or defaultEdition);
      crateType = m.crateType or "rlib";
      features = m.features or [ ];
      deps = map toCrateIdent (m.deps or [ ]);
    };

  # Topologically sort workspace crates (dependencies before dependents).
  topoSortWorkspace =
    members:
    let
      byIdent = builtins.listToAttrs (map (m: { name = m.ident; value = m; }) members);
      visit =
        acc: m:
        if acc.visited ? ${m.ident} then
          acc
        else
          let
            afterDeps = lib.foldl' (
              a: depIdent:
              if byIdent ? ${depIdent} then visit a byIdent.${depIdent} else a
            ) (acc // { visited = acc.visited // { ${m.ident} = true; }; }) m.deps;
          in
          afterDeps // { ordered = afterDeps.ordered ++ [ m ]; };
    in
    (lib.foldl' visit { visited = { }; ordered = [ ]; } members).ordered;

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

  # Pure-Nix / Wasm-accelerated zero-IFD auto-scoper for multi-crate Rust workspaces.
  # Computes the transitive closure of local workspace crates reachable from target crate dirs
  # using both explicit `deps` and static `.rs` identifier references (memoized per workspace
  # crate so each crate is scanned at most once across any number of binaries). When
  # `builtins.wasm` is available (`useWasm ? (builtins ? wasm)`), file lexing runs in compiled
  # Wasm (real nested-comment and raw-string lexer).
  mkAutoScoper =
    {
      src,
      workspace ? [ ],
      edition ? "2021",
      useWasm ? (builtins ? wasm),
    }:
    let
      effectiveUseWasm = resolveUseWasm "nixpm.lib.rust.mkAutoScoper" useWasm;
      rustScanFilesWasm =
        if effectiveUseWasm then
          builtins.wasm {
            path = wasmEvalPath;
            function = "rust_scan_files";
          }
        else
          null;
      normWs = map (normalizeWorkspaceMember edition) workspace;
      wsByIdent = builtins.listToAttrs (map (m: { name = m.ident; value = m; }) normWs);
      wsIdents = builtins.attrNames wsByIdent;

      scanDirRaw =
        relDir:
        let
          files = collectRsFiles src relDir;
        in
        if files == [ ] || wsIdents == [ ] then
          [ ]
        else if effectiveUseWasm then
          rustScanFilesWasm {
            inherit src files wsIdents;
          }
        else
          let
            allRefs = toSet (
              lib.concatMap (f: extractRustCrateRefs (builtins.readFile (src + "/${f}"))) files
            );
          in
          builtins.filter (id: allRefs ? ${id}) wsIdents;

      # Lazily memoize scans per workspace crate directory so shared crates are read
      # and parsed AT MOST ONCE across any number of binaries!
      wsScanByIdent = builtins.listToAttrs (
        map (m: {
          name = m.ident;
          value = scanDirRaw m.path;
        }) normWs
      );
      wsScanByDir = builtins.listToAttrs (
        map (m: {
          name = m.path;
          value = wsScanByIdent.${m.ident};
        }) normWs
      );
      scanDirForWs =
        relDir:
        if wsScanByDir ? ${relDir} then wsScanByDir.${relDir} else scanDirRaw relDir;

      closureFor =
        {
          targetDirs ? [ ],
          entries ? [ ],
        }:
        let
          rootDirs = lib.unique (
            (map cleanRelPath targetDirs) ++ (map crateDirFromEntry entries)
          );
          initialWs = lib.unique (lib.concatMap scanDirForWs rootDirs);
          closureNodes = builtins.genericClosure {
            startSet = map (id: { key = id; }) initialWs;
            operator =
              node:
              let
                m = wsByIdent.${node.key};
                scanned = scanDirForWs m.path;
                next = lib.unique (
                  builtins.filter (d: d != node.key && wsByIdent ? ${d}) (m.deps ++ scanned)
                );
              in
              map (d: { key = d; }) next;
          };
          usedIdents = toSet (map (n: n.key) closureNodes);
          usedWorkspace = topoSortWorkspace (
            builtins.filter (m: usedIdents ? ${m.ident}) normWs
          );
          dirs = lib.unique (rootDirs ++ (map (m: m.path) usedWorkspace));
        in
        {
          inherit dirs usedWorkspace;
        };

      scopeFor =
        {
          targetDirs ? [ ],
          entries ? [ ],
          extraPaths ? [ ],
          name ? "rust-scoped-src",
        }:
        let
          c = closureFor { inherit targetDirs entries; };
        in
        {
          src = scopeSrc {
            inherit src name extraPaths;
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
    };

  # Shrinkwrap ELF DT_NEEDED rewriting helper (matches registry/lib/ecosystems/rust.nix).
  shrinkwrapElfShellFn = ''
    _nixpm_shrinkwrap_elf() {
      local BIN="$1"
      [ -f "$BIN" ] || return 0
      local RPATH
      RPATH="$(patchelf --print-rpath "$BIN" 2>/dev/null || true)"
      local ALL_RESOLVED=1
      while IFS= read -r need; do
        [ -z "$need" ] && continue
        case "$need" in /*|ld-linux*|ld-musl*) continue ;; esac
        local FOUND=""
        IFS=':' read -ra RDIRS <<< "$RPATH"
        for d in "''${RDIRS[@]}"; do
          if [ -n "$d" ] && [ -e "$d/$need" ]; then
            FOUND="$(readlink -f "$d/$need")"
            break
          fi
        done
        if [ -n "$FOUND" ]; then
          patchelf --replace-needed "$need" "$FOUND" "$BIN"
        else
          ALL_RESOLVED=0
        fi
      done < <(patchelf --print-needed "$BIN" 2>/dev/null || true)
      if [ "$ALL_RESOLVED" = "1" ]; then
        patchelf --remove-rpath "$BIN" 2>/dev/null || true
      fi
    }
  '';

  mkEnv =
    {
      pkgs,
      registry,
      lockfile,
      targetSystem ? pkgs.stdenv.hostPlatform.system,
      registryName ? "default",
      checkRegistryRev ? true,
      src ? null,
      edition ? "2021",
      rustTrack ? null,
      workspace ? [ ],
      app ? null,
      useWasm ? (builtins ? wasm),
      nixpm ? null,
    }:
    let
      buildSystem = pkgs.stdenv.buildPlatform.system;
      nixpmPkg = if nixpm != null then nixpm else self.packages.${buildSystem}.nixpm;
      defaultSrc = src;
      defaultEdition = toString edition;
      defaultWorkspace = workspace;
      effectiveUseWasm = resolveUseWasm "nixpm.lib.rust.mkEnv" useWasm;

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
            nixpm.lib.rust.mkEnv: unsupported lockfile schema `${rawLock.schema or ""}` (expected `nixpm.lock/v3`).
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
            nixpm.lib.rust.mkEnv: registry revision mismatch between nixpm.lock and flake input `registry`!
              nixpm.lock (${registryName}): ${lockRev}
              flake input `registry`:       ${regRev}
            Fix:
              - Sync nixpm.lock to flake.lock:  nixpm lock --sync-flake ./flake.lock
              - Or update flake.lock input:     nix flake update nixpm-registry
              - Or bypass during local dev:     checkRegistryRev = false
          ''
        else
          registry;

      effectiveRustTrack =
        if rustTrack != null then
          toString rustTrack
        else if (lock.toolchainTracks or { }) ? rust && lock.toolchainTracks.rust != "" then
          toString lock.toolchainTracks.rust
        else
          null;

      resolveRustTrackSet =
        sys:
        let
          rustTracks = (checkedRegistry.tracks or { }).${sys}.rust or null;
        in
        if effectiveRustTrack == null then
          null
        else if rustTracks == null then
          throw ''
            nixpm.lib.rust.mkEnv: `rustTrack = "${effectiveRustTrack}"` requested, but the pinned registry does not export `tracks.${sys}.rust`.
            Update your `nixpm-registry` input or omit `rustTrack` / `[toolchain].rust`.
          ''
        else if rustTracks ? ${effectiveRustTrack} then
          rustTracks.${effectiveRustTrack}
        else
          throw ''
            nixpm.lib.rust.mkEnv: unknown Rust toolchain track `${effectiveRustTrack}` for `${sys}`.
            Supported Rust tracks: ${builtins.concatStringsSep ", " (builtins.attrNames rustTracks)}
          '';

      buildTrackSet = resolveRustTrackSet buildSystem;
      targetTrackSet = resolveRustTrackSet targetSystem;

      buildTc =
        if buildTrackSet != null then
          buildTrackSet.toolchainPackages
        else
          checkedRegistry.toolchainPackages.${buildSystem}
            or (throw "nixpm.lib.rust.mkEnv: registry has no toolchainPackages for buildSystem `${buildSystem}`");
      targetPkgs =
        if targetTrackSet != null then
          targetTrackSet.packages
        else
          checkedRegistry.packages.${targetSystem}
            or (throw "nixpm.lib.rust.mkEnv: registry has no packages for targetSystem `${targetSystem}`");

      toolchain = {
        rustc = buildTc.rustc;
        cc = buildTc.cc;
        nixpm = nixpmPkg;
      };

      appScope =
        if app != null then
          if lock ? apps && lock.apps ? ${app} then
            lock.apps.${app}
          else
            throw "nixpm.lib.rust.mkEnv: app `${app}` not found in nixpm.lock"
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

      # Parse compact nixpm.lock/v3 (`lock.rust = { "name@ver" = { d, a, ... }; }`).
      rawRustPkgs = lib.mapAttrsToList (
        key: entry:
        let
          sp = splitPkgKey key;
          id = "rust/${sp.name}@${sp.version}";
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
      ) (lock.rust or { });

      filteredRustPkgs =
        if appPkgSet != null then
          builtins.filter (p: appPkgSet ? ${p.id}) rawRustPkgs
        else
          rawRustPkgs;

      lockedPackages = map (
        p:
        let
          attr = "rust/${p.name}";
          drv =
            if targetPkgs ? ${attr} then
              targetPkgs.${attr}
            else
              throw ''
                nixpm.lib.rust.mkEnv: locked Rust crate `${attr}` (${p.version or "unknown"}) not found in registry.packages.${targetSystem}.
                Ensure `nixpm.lock` and your `nixpm-registry` flake input are synced (`nixpm lock --sync-flake ./flake.lock`).
              '';
          pm = drv.passthru.nixpm or { };
          crateName = pm.crateName or (toCrateIdent (builtins.head (lib.splitString "@" p.name)));
          rawAlias = if p.alias != "" then p.alias else (pm.defaultAlias or crateName);
        in
        {
          inherit (p) name direct;
          version = p.version or (drv.version or "0.0.0");
          inherit drv crateName;
          alias = toCrateIdent rawAlias;
          crateType = pm.crateType or "rlib";
          edition = toString (pm.edition or "2021");
          features = pm.features or [ ];
          nativeDeps = pm.nativeDeps or [ ];
          nativeLibs = pm.nativeLibs or [ ];
        }
      ) filteredRustPkgs;

      directPackages = builtins.filter (p: p.direct) lockedPackages;
      nativeDeps = lib.unique (lib.concatMap (p: p.nativeDeps) lockedPackages);
      nativeLibDirs = lib.unique (map (d: "${lib.getLib d}/lib") nativeDeps);
      nativeLibs = lib.unique (lib.concatMap (p: p.nativeLibs) lockedPackages);

      # Flat O(1) symlink farm for all transitive Rust crate artifacts (`.rlib`, `.rmeta`, `.so`, `.dylib`).
      # Because every registry crate artifact carries its unique `-<crateHash>` suffix, diamond deps coexist cleanly.
      allPkgDirsFile = pkgs.writeText "nixpm-rust-all-pkgs.txt" (
        lib.concatMapStrings (p: "${p.drv}\n") lockedPackages
      );

      depsFarm = pkgs.runCommand "nixpm-rust-deps-farm" { } ''
        mkdir -p "$out"
        while IFS= read -r pkg || [ -n "$pkg" ]; do
          [ -z "$pkg" ] && continue
          if [ -d "$pkg/lib" ]; then
            for f in "$pkg/lib"/*.rlib "$pkg/lib"/*.rmeta "$pkg/lib"/*.so "$pkg/lib"/*.dylib; do
              [ -e "$f" ] || continue
              base="$(basename "$f")"
              if [ ! -e "$out/$base" ]; then
                ln -s "$f" "$out/$base"
              fi
            done
          fi
        done < "${allPkgDirsFile}"
      '';

      directPkgListFile = pkgs.writeText "nixpm-rust-direct-pkgs.txt" (
        lib.concatMapStrings (p: "${p.alias}\t${p.drv}\n") directPackages
      );

      # Native `rustc @rustc.args` response file (zero Cargo, zero IFD!).
      rustcArgs = pkgs.runCommand "nixpm-rustc.args" {
        nativeBuildInputs = [ pkgs.jq ];
      } ''
        {
          printf '%s\n' "-C" "linker=${buildTc.cc}/bin/cc"
          while IFS=$'\t' read -r alias pkg || [ -n "$alias" ]; do
            [ -z "$alias" ] && continue
            lib_rel="$(jq -r '.artifacts.lib // empty' "$pkg/nixpm-pkg.json")"
            if [ -n "$lib_rel" ] && [ -e "$pkg/$lib_rel" ]; then
              printf '%s\n' "--extern" "$alias=$pkg/$lib_rel"
            fi
          done < "${directPkgListFile}"
          ${lib.optionalString (lockedPackages != [ ]) ''
            printf '%s\n' "-L" "dependency=${depsFarm}"
          ''}
          ${lib.concatMapStrings (d: ''
            printf '%s\n' "-L" "native=${d}" "-C" "link-arg=-Wl,-rpath,${d}"
          '') nativeLibDirs}
          ${lib.concatMapStrings (l: ''
            printf '%s\n' "-l" "${l}"
          '') nativeLibs}
        } > "$out"
      '';

      # Generate `rust-project.json` for `rust-analyzer` with zero `Cargo.toml` and zero IFD!
      # Uses `${drv.source}` outputs so jump-to-definition works straight into `/nix/store/...-source`.
      mkRustProjectJson =
        {
          crates ? [ ],
          workspace ? defaultWorkspace,
          projectDir ? ".",
          name ? "rust-project.json",
        }:
        let
          normWs = topoSortWorkspace (map (normalizeWorkspaceMember defaultEdition) workspace);
          pkgMetaList = pkgs.writeText "nixpm-ra-pkgs.tsv" (
            lib.concatMapStrings (
              p:
              let
                srcOut = p.drv.source or p.drv;
              in
              "${p.drv}\t${srcOut}\t${if p.direct then "1" else "0"}\t${p.alias}\n"
            ) lockedPackages
          );
          wsJsonFile = pkgs.writeText "nixpm-ra-workspace.json" (
            builtins.toJSON (
              map (m: {
                display_name = m.ident;
                root_module =
                  let
                    base = if projectDir == "." then "" else "${cleanRelPath projectDir}/";
                  in
                  "${base}${m.path}/${m.entry}";
                edition = m.edition;
                is_proc_macro = m.crateType == "proc-macro";
                cfg = map (f: ''feature="${f}"'') m.features;
                ws_deps = m.deps;
              }) normWs
            )
          );
          userCratesJsonFile = pkgs.writeText "nixpm-ra-user-crates.json" (
            builtins.toJSON (
              map (c: {
                display_name = toCrateIdent (c.name or "app");
                root_module = c.rootModule or (c.entry or "src/main.rs");
                edition = toString (c.edition or defaultEdition);
                cfg = map (f: ''feature="${f}"'') (c.features or [ ]);
              }) crates
            )
          );
        in
        pkgs.runCommand name {
          nativeBuildInputs = [ pkgs.jq ];
        } ''
          pkgs_json="$TMPDIR/pkgs.json"
          printf '[]\n' > "$pkgs_json"
          while IFS=$'\t' read -r pkg src_out is_direct alias || [ -n "$pkg" ]; do
            [ -z "$pkg" ] && continue
            entry="$(jq -n \
              --arg store "$pkg" \
              --arg srcOut "$src_out" \
              --argjson isDirect "$([ "$is_direct" = "1" ] && echo true || echo false)" \
              --arg alias "$alias" \
              --slurpfile meta "$pkg/nixpm-pkg.json" '
              ($meta[0]) as $m |
              ($m.ecosystemMeta // {}) as $em |
              ($em.sourceEntry // "lib.rs") as $rawEntry |
              (if $rawEntry == "" or $rawEntry == "src/lib.rs" then "lib.rs" else $rawEntry end) as $se |
              {
                storePath: $store,
                isDirect: $isDirect,
                alias: $alias,
                display_name: ($em.crateName // $m.name),
                root_module: ($srcOut + "/" + $se),
                edition: ($em.edition // "2021"),
                is_proc_macro: (($em.crateType // "rlib") == "proc-macro"),
                proc_macro_dylib_path: (if ($em.crateType // "rlib") == "proc-macro" then ($store + "/" + ($m.artifacts.lib // "")) else null end),
                cfg: (($em.features // []) | map("feature=\"" + . + "\"")),
                rawDeps: ($m.deps // [])
              }
            ')"
            jq --argjson e "$entry" '. + [$e]' "$pkgs_json" > "$pkgs_json.next"
            mv "$pkgs_json.next" "$pkgs_json"
          done < "${pkgMetaList}"

          jq -n \
            --slurpfile pkgs "$pkgs_json" \
            --slurpfile ws "${wsJsonFile}" \
            --slurpfile user "${userCratesJsonFile}" '
            ($pkgs[0]) as $P |
            (reduce range(0; $P | length) as $i ({}; .[$P[$i].storePath] = $i)) as $idx |
            ([ range(0; $P | length) | select($P[.].isDirect) | { crate: ., name: $P[.].alias } ]) as $directDeps |
            ([
              range(0; $P | length) | ($P[.]) as $p |
              ({
                display_name: $p.display_name,
                root_module: $p.root_module,
                edition: $p.edition,
                deps: ([ $p.rawDeps[] | select($idx[.storePath] != null) | { crate: $idx[.storePath], name: (.alias // "" | gsub("-"; "_")) } ]),
                cfg: $p.cfg
              } + (if $p.is_proc_macro then { is_proc_macro: true, proc_macro_dylib_path: $p.proc_macro_dylib_path } else {} end))
            ]) as $extCrates |
            ($extCrates | length) as $wsOffset |
            ($ws[0]) as $W |
            (reduce range(0; $W | length) as $i ({}; .[$W[$i].display_name] = ($wsOffset + $i))) as $wsIdx |
            ([
              range(0; $W | length) | ($W[.]) as $w |
              ({
                display_name: $w.display_name,
                root_module: $w.root_module,
                edition: $w.edition,
                deps: ($directDeps + [ $w.ws_deps[] | select($wsIdx[.] != null) | { crate: $wsIdx[.], name: . } ]),
                cfg: $w.cfg
              } + (if $w.is_proc_macro then { is_proc_macro: true } else {} end))
            ]) as $wsCrates |
            ([ $W[] | { crate: $wsIdx[.display_name], name: .display_name } ]) as $allWsDeps |
            ([
              $user[0][] | {
                display_name: .display_name,
                root_module: .root_module,
                edition: .edition,
                deps: ($directDeps + $allWsDeps),
                cfg: .cfg
              }
            ]) as $userCrates |
            { crates: ($extCrates + $wsCrates + $userCrates) }
          ' > "$out"
        '';

      rustProjectJson = mkRustProjectJson { };

      # Emit bash snippet compiling local workspace crates in topological order into `$ws_dir`,
      # populating `WS_RUSTC_ARGS` (`-L dependency=$ws_dir` + `--extern <ident>=<artifact>`).
      mkCompileWorkspaceScript =
        {
          wsMembers,
          optLevel ? "2",
          extraFlags ? [ ],
          emitMetadataOnly ? false,
          denyWarnings ? false,
        }:
        let
          ordered = topoSortWorkspace wsMembers;
          dylibExt = if pkgs.stdenv.hostPlatform.isDarwin then ".dylib" else ".so";
          extraFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg extraFlags;
        in
        ''
          _nixpm_ws_dir="$TMPDIR/nixpm-rust-ws"
          mkdir -p "$_nixpm_ws_dir"
          WS_RUSTC_ARGS=()
          ${lib.optionalString (ordered != [ ]) ''
            WS_RUSTC_ARGS+=(-L "dependency=$_nixpm_ws_dir")
          ''}
          ${lib.concatMapStringsSep "\n" (
            m:
            let
              ext =
                if m.crateType == "proc-macro" then
                  dylibExt
                else if emitMetadataOnly then
                  ".rmeta"
                else
                  ".rlib";
              artPath = "$_nixpm_ws_dir/lib${m.ident}${ext}";
              featArgs = lib.concatMapStringsSep " " (
                f: ''--cfg ${lib.escapeShellArg ''feature="${f}"''}''
              ) m.features;
              depArgs = lib.concatMapStringsSep " " (
                d:
                let
                  depMem = lib.findFirst (x: x.ident == d) null ordered;
                  depExt =
                    if depMem != null && depMem.crateType == "proc-macro" then
                      dylibExt
                    else if emitMetadataOnly then
                      ".rmeta"
                    else
                      ".rlib";
                in
                ''--extern "${d}=$_nixpm_ws_dir/lib${d}${depExt}"''
              ) m.deps;
              entryPath = if m.path == "." then m.entry else "${m.path}/${m.entry}";
            in
            ''
              "${buildTc.rustc}/bin/rustc" \
                "@${rustcArgs}" \
                --crate-name "${m.ident}" \
                --crate-type "${m.crateType}" \
                --edition "${m.edition}" \
                -C "opt-level=${optLevel}" \
                -L "dependency=$_nixpm_ws_dir" \
                ${lib.optionalString (emitMetadataOnly && m.crateType != "proc-macro") "--emit=metadata"} \
                ${lib.optionalString denyWarnings "-D warnings"} \
                ${lib.optionalString (m.crateType == "proc-macro") "--extern proc_macro"} \
                ${featArgs} \
                ${depArgs} \
                ${extraFlagsStr} \
                --out-dir "$_nixpm_ws_dir" \
                ${lib.escapeShellArg entryPath}
              WS_RUSTC_ARGS+=(--extern "${m.ident}=${artPath}")
            ''
          ) ordered}
        '';

      # Emit bash snippet compiling & running Rust test targets via `rustc --test`.
      mkRunRustTestsScript =
        {
          wsMembers,
          testWorkspace ? true,
          entry ? null,
          testEntries ? null,
          edition ? defaultEdition,
          features ? [ ],
          filter ? "",
          skip ? "",
          extraFlags ? [ ],
          rustcFlags ? [ ],
        }:
        let
          ordered = topoSortWorkspace wsMembers;
          dylibExt = if pkgs.stdenv.hostPlatform.isDarwin then ".dylib" else ".so";
          featArgs = lib.concatMapStringsSep " " (
            f: ''--cfg ${lib.escapeShellArg ''feature="${f}"''}''
          ) features;
          rustcFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg rustcFlags;
          runnerArgs =
            lib.optional (skip != "") "--skip"
            ++ lib.optional (skip != "") skip
            ++ lib.optional (filter != "") filter
            ++ extraFlags;
          runnerArgsStr = lib.concatMapStringsSep " " lib.escapeShellArg runnerArgs;
          explicitEntries =
            if testEntries != null then
              testEntries
            else if entry != null then
              [ entry ]
            else
              null;
        in
        ''
          _nixpm_test_tmp="$TMPDIR/nixpm-rust-tests"
          mkdir -p "$_nixpm_test_tmp"
          _nixpm_test_count=0

          ${mkCompileWorkspaceScript {
            inherit wsMembers;
            optLevel = "0";
          }}

          ${lib.optionalString testWorkspace (
            lib.concatMapStringsSep "\n" (
              m:
              if m.crateType == "proc-macro" then
                ""
              else
                let
                  mFeatArgs = lib.concatMapStringsSep " " (
                    f: ''--cfg ${lib.escapeShellArg ''feature="${f}"''}''
                  ) m.features;
                  mDepArgs = lib.concatMapStringsSep " " (
                    d:
                    let
                      depMem = lib.findFirst (x: x.ident == d) null ordered;
                      depExt = if depMem != null && depMem.crateType == "proc-macro" then dylibExt else ".rlib";
                    in
                    ''--extern "${d}=$_nixpm_ws_dir/lib${d}${depExt}"''
                  ) m.deps;
                  entryPath = if m.path == "." then m.entry else "${m.path}/${m.entry}";
                in
                ''
                  echo "nixpm.lib.rust: testing workspace crate ${m.name} (${entryPath})"
                  "${buildTc.rustc}/bin/rustc" --test "@${rustcArgs}" \
                    --crate-name "${m.ident}" \
                    --edition "${m.edition}" \
                    -L "dependency=$_nixpm_ws_dir" \
                    ${mFeatArgs} \
                    ${mDepArgs} \
                    ${rustcFlagsStr} \
                    ${lib.escapeShellArg entryPath} \
                    -o "$_nixpm_test_tmp/test-ws-${m.ident}"
                  (cd ${lib.escapeShellArg m.path} && "$_nixpm_test_tmp/test-ws-${m.ident}" ${runnerArgsStr})
                  _nixpm_test_count=$((_nixpm_test_count + 1))
                ''
            ) ordered
          )}

          _nixpm_run_test_entry() {
            local rel="$1"
            local idx="$2"
            [ -f "$rel" ] || { echo "nixpm.lib.rust: test entry not found: $rel" >&2; exit 1; }
            local base
            base="$(basename "$rel" .rs | tr '-' '_')"
            echo "nixpm.lib.rust: testing $rel"
            "${buildTc.rustc}/bin/rustc" --test "@${rustcArgs}" \
              --crate-name "$base" \
              --edition "${toString edition}" \
              "''${WS_RUSTC_ARGS[@]}" \
              ${featArgs} \
              ${rustcFlagsStr} \
              "$rel" \
              -o "$_nixpm_test_tmp/test-entry-$idx-$base"
            "$_nixpm_test_tmp/test-entry-$idx-$base" ${runnerArgsStr}
            _nixpm_test_count=$((_nixpm_test_count + 1))
          }

          ${
            if explicitEntries != null then
              lib.concatStringsSep "\n" (
                lib.imap1 (i: e: ''_nixpm_run_test_entry ${lib.escapeShellArg e} ${toString i}'') explicitEntries
              )
            else
              ''
                _nixpm_idx=0
                for _cand in src/lib.rs src/main.rs; do
                  if [ -f "$_cand" ]; then
                    _nixpm_idx=$((_nixpm_idx + 1))
                    _nixpm_run_test_entry "$_cand" "$_nixpm_idx"
                  fi
                done
                if [ -d tests ]; then
                  for _tf in tests/*.rs; do
                    [ -f "$_tf" ] || continue
                    _nixpm_idx=$((_nixpm_idx + 1))
                    _nixpm_run_test_entry "$_tf" "$_nixpm_idx"
                  done
                fi
              ''
          }

          if [ "$_nixpm_test_count" -eq 0 ]; then
            echo "nixpm.lib.rust: no Rust test entries found (specify \`entry\` or \`testEntries\`)" >&2
            exit 1
          fi
        '';

      defaultCleanSrc =
        if defaultSrc != null then
          mkCleanSrc {
            src = defaultSrc;
            name = "rust-clean-src";
          }
        else
          null;

      defaultAutoScoper =
        if defaultSrc != null then
          mkAutoScoper {
            src = defaultSrc;
            workspace = defaultWorkspace;
            edition = defaultEdition;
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
            throw "nixpm.lib.rust.mkCleanSrc: pass `src = ./rust;` on mkEnv or pass `{ src = ./rust; name = \"...\"; }`"
        else
          mkCleanSrc (
            (lib.optionalAttrs (defaultSrc != null) { src = defaultSrc; }) // rawArg
          );

      buildApplication =
        {
          pname,
          version ? "0.0.0",
          src ? defaultSrc,
          entry ? "src/main.rs",
          edition ? defaultEdition,
          optLevel ? "2",
          crateName ? toCrateIdent pname,
          features ? [ ],
          workspace ? defaultWorkspace,
          extraBins ? { },
          autoScope ? false,
          autoScoper ? null,
          crateDir ? null,
          extraSrcPaths ? [ ],
          rustcFlags ? [ ],
          strip ? true,
          shrinkwrapElf ? true,
          stripToolchainRefs ? true,
          env ? { },
          doCheck ? false,
          checkFlags ? [ ],
          checkEntries ? null,
          checkWorkspace ? true,
          nativeBuildInputs ? [ ],
          nativeCheckInputs ? [ ],
          buildInputs ? [ ],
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
              throw "nixpm.lib.rust.buildApplication (${pname}): `src` is required (pass `src = ./rust;` here or on `mkEnv`)";

          allBinEntries =
            [
              {
                name = pname;
                crateName = toCrateIdent crateName;
                entry = entry;
              }
            ]
            ++ lib.mapAttrsToList (bName: bEntry: {
              name = bName;
              crateName = toCrateIdent bName;
              entry = bEntry;
            }) extraBins;

          normWsAll = map (normalizeWorkspaceMember edition) workspace;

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
                      inherit workspace edition;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${pname}-src";
                targetDirs = lib.optional (crateDir != null) crateDir;
                entries = map (b: b.entry) allBinEntries;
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
          doShrinkwrap = shrinkwrapElf && pkgs.stdenv.hostPlatform.isLinux;
          featArgs = lib.concatMapStringsSep " " (
            f: ''--cfg ${lib.escapeShellArg ''feature="${f}"''}''
          ) features;
          rustcFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg rustcFlags;

          compileBinsScript = lib.concatMapStringsSep "\n" (b: ''
            "${buildTc.rustc}/bin/rustc" \
              "@${rustcArgs}" \
              --crate-name "${b.crateName}" \
              --crate-type bin \
              --edition "${toString edition}" \
              -C "opt-level=${toString optLevel}" \
              ${lib.optionalString strip "-C strip=symbols"} \
              "''${WS_RUSTC_ARGS[@]}" \
              ${featArgs} \
              ${rustcFlagsStr} \
              ${lib.escapeShellArg b.entry} \
              -o "$out/bin/${b.name}"
            ${lib.optionalString doShrinkwrap ''
              _nixpm_shrinkwrap_elf "$out/bin/${b.name}"
            ''}
            ${lib.optionalString stripToolchainRefs ''
              remove-references-to -t "${buildTc.rustc}" "$out/bin/${b.name}"
              remove-references-to -t "${buildTc.cc}" "$out/bin/${b.name}"
            ''}
          '') allBinEntries;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            pname
            version
            env
            doCheck
            ;
          src = scopedResult.src;
          meta =
            (lib.optionalAttrs (builtins.length allBinEntries == 1) {
              mainProgram = pname;
            })
            // meta;
          dontConfigure = true;
          dontPatchELF = doShrinkwrap;
          dontStrip = strip;

          nativeBuildInputs =
            [
              buildTc.rustc
              buildTc.cc
            ]
            ++ lib.optional doShrinkwrap pkgs.patchelf
            ++ lib.optional stripToolchainRefs pkgs.removeReferencesTo
            ++ nativeBuildInputs;

          inherit nativeCheckInputs;
          buildInputs = nativeDeps ++ buildInputs;

          buildPhase = ''
            runHook preBuild
            export HOME="$TMPDIR/home"
            mkdir -p "$HOME" "$out/bin"
            ${lib.optionalString doShrinkwrap shrinkwrapElfShellFn}
            ${preBuild}
            ${mkCompileWorkspaceScript {
              wsMembers = effectiveWs;
              optLevel = toString optLevel;
            }}
            ${compileBinsScript}
            ${postBuild}
            runHook postBuild
          '';

          checkPhase = ''
            runHook preCheck
            export HOME="$TMPDIR/home"
            mkdir -p "$HOME"
            ${preCheck}
            ${mkRunRustTestsScript {
              wsMembers = effectiveWs;
              testWorkspace = checkWorkspace;
              entry = if checkEntries == null then entry else null;
              testEntries = checkEntries;
              inherit edition features rustcFlags;
              extraFlags = checkFlags;
            }}
            ${postCheck}
            runHook postCheck
          '';

          installPhase = ''
            runHook preInstall
            ${lib.concatMapStringsSep "\n" (b: ''test -x "$out/bin/${b.name}"'') allBinEntries}
            ${postInstall}
            runHook postInstall
          '';

          passthru = {
            inherit (scopedResult) localDirs;
          };
        };

      mkTestCheck =
        {
          name ? "rust-test",
          src ? defaultSrc,
          entry ? null,
          testEntries ? null,
          edition ? defaultEdition,
          features ? [ ],
          workspace ? defaultWorkspace,
          testWorkspace ? true,
          autoScope ? false,
          autoScoper ? null,
          crateDir ? null,
          extraSrcPaths ? [ ],
          filter ? "",
          skip ? "",
          extraFlags ? [ ],
          rustcFlags ? [ ],
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.rust.mkTestCheck (${name}): `src` is required (pass `src = ./rust;` here or on `mkEnv`)";
          normWsAll = map (normalizeWorkspaceMember edition) workspace;
          entriesForScope =
            if testEntries != null then
              testEntries
            else if entry != null then
              [ entry ]
            else
              [ ];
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
                      inherit workspace edition;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${name}-src";
                targetDirs = lib.optional (crateDir != null) crateDir;
                entries = entriesForScope;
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
          dontConfigure = true;
          dontInstall = true;

          nativeBuildInputs = [
            buildTc.rustc
            buildTc.cc
          ] ++ nativeBuildInputs;

          buildInputs = nativeDeps ++ buildInputs;

          buildPhase = ''
            export HOME="$TMPDIR/home"
            mkdir -p "$HOME"
            ${preCheck}
            ${mkRunRustTestsScript {
              wsMembers = scopedResult.workspace;
              inherit
                testWorkspace
                entry
                testEntries
                edition
                features
                filter
                skip
                extraFlags
                rustcFlags
                ;
            }}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      mkLintCheck =
        {
          name ? "rust-lint",
          src ? defaultSrc,
          entry ? "src/main.rs",
          edition ? defaultEdition,
          features ? [ ],
          workspace ? defaultWorkspace,
          autoScope ? false,
          autoScoper ? null,
          crateDir ? null,
          extraSrcPaths ? [ ],
          checkWarnings ? true,
          checkRustfmt ? false,
          checkClippy ? false,
          rustfmt ? pkgs.rustfmt,
          clippy ? pkgs.clippy,
          rustcFlags ? [ ],
          extraClippyFlags ? [ ],
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.rust.mkLintCheck (${name}): `src` is required (pass `src = ./rust;` here or on `mkEnv`)";
          normWsAll = map (normalizeWorkspaceMember edition) workspace;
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
                      inherit workspace edition;
                      useWasm = effectiveUseWasm;
                    };
              in
              scoper.scopeFor {
                name = "${name}-src";
                targetDirs = lib.optional (crateDir != null) crateDir;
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
          featArgs = lib.concatMapStringsSep " " (
            f: ''--cfg ${lib.escapeShellArg ''feature="${f}"''}''
          ) features;
          rustcFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg rustcFlags;
          clippyFlagsStr = lib.concatMapStringsSep " " lib.escapeShellArg extraClippyFlags;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            env
            ;
          src = scopedResult.src;
          dontConfigure = true;
          dontInstall = true;

          nativeBuildInputs =
            [
              buildTc.rustc
              buildTc.cc
            ]
            ++ lib.optional checkRustfmt rustfmt
            ++ lib.optional checkClippy clippy
            ++ nativeBuildInputs;

          buildInputs = nativeDeps ++ buildInputs;

          buildPhase = ''
            export HOME="$TMPDIR/home"
            mkdir -p "$HOME" "$TMPDIR/meta"
            ${preCheck}

            ${lib.optionalString checkRustfmt ''
              _nixpm_rs_files="$(find . -name '*.rs' -not -path './target/*' -not -path './.git/*')"
              if [ -n "$_nixpm_rs_files" ]; then
                # shellcheck disable=SC2086
                rustfmt --edition "${toString edition}" --check $_nixpm_rs_files
              fi
            ''}

            ${lib.optionalString (checkWarnings || checkClippy) ''
              ${mkCompileWorkspaceScript {
                wsMembers = scopedResult.workspace;
                optLevel = "0";
                emitMetadataOnly = !checkClippy;
                denyWarnings = checkWarnings;
              }}
            ''}

            ${lib.optionalString (checkWarnings && entry != null) ''
              "${buildTc.rustc}/bin/rustc" \
                "@${rustcArgs}" \
                --crate-type bin \
                --edition "${toString edition}" \
                --emit=metadata \
                -D warnings \
                "''${WS_RUSTC_ARGS[@]}" \
                ${featArgs} \
                ${rustcFlagsStr} \
                --out-dir "$TMPDIR/meta" \
                ${lib.escapeShellArg entry}
            ''}

            ${lib.optionalString (checkClippy && entry != null) ''
              clippy-driver \
                "@${rustcArgs}" \
                --crate-type bin \
                --edition "${toString edition}" \
                --emit=metadata \
                "''${WS_RUSTC_ARGS[@]}" \
                ${featArgs} \
                ${rustcFlagsStr} \
                ${clippyFlagsStr} \
                --out-dir "$TMPDIR/meta" \
                ${lib.escapeShellArg entry}
            ''}

            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      devShellPackages = [
        nixpmPkg
        buildTc.rustc
        buildTc.cc
      ];

      # Zero-config shellHook for offline local `rustc` and `rust-analyzer` without Cargo.toml!
      mkDevShellHook =
        rawArg:
        let
          hookArgs =
            if rawArg == null then
              { }
            else if builtins.isAttrs rawArg then
              rawArg
            else
              { rustDir = rawArg; };
          rustDir = cleanRelPath (hookArgs.rustDir or ".");
          linkRustProject = hookArgs.linkRustProject or true;
          projectJson =
            if hookArgs ? rustProjectJson then
              hookArgs.rustProjectJson
            else if hookArgs ? crates || hookArgs ? workspace then
              mkRustProjectJson {
                crates = hookArgs.crates or [ ];
                workspace = hookArgs.workspace or defaultWorkspace;
                projectDir = ".";
              }
            else
              rustProjectJson;
        in
        ''
          _nixpm_repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
          _nixpm_rust_dir="$_nixpm_repo_root${lib.optionalString (rustDir != ".") "/${rustDir}"}"
          ${lib.optionalString linkRustProject ''
            if [ -d "$_nixpm_rust_dir" ]; then
              if [ -L "$_nixpm_rust_dir/rust-project.json" ] || [ ! -e "$_nixpm_rust_dir/rust-project.json" ]; then
                rm -f "$_nixpm_rust_dir/rust-project.json"
                ln -s "${projectJson}" "$_nixpm_rust_dir/rust-project.json"
              fi
            fi
          ''}
          export NIXPM_RUSTC_ARGS="${rustcArgs}"
          unset _nixpm_repo_root _nixpm_rust_dir
        '';
    in
    {
      inherit
        buildSystem
        targetSystem
        toolchain
        lockedPackages
        directPackages
        nativeDeps
        nativeLibDirs
        nativeLibs
        depsFarm
        rustcArgs
        rustProjectJson
        mkRustProjectJson
        mkAutoScoper
        scopeSrc
        buildApplication
        mkTestCheck
        mkLintCheck
        devShellPackages
        mkDevShellHook
        ;
      lockfile = lock;
      rustTrack = effectiveRustTrack;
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
