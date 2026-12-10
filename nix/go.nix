{ self, nixpkgs }:
let
  inherit (nixpkgs) lib;

  supportedSystems = [
    "x86_64-linux"
    "aarch64-linux"
    "x86_64-darwin"
    "aarch64-darwin"
  ];

  platformForSystem =
    system:
    {
      "x86_64-linux" = {
        goos = "linux";
        goarch = "amd64";
      };
      "aarch64-linux" = {
        goos = "linux";
        goarch = "arm64";
      };
      "x86_64-darwin" = {
        goos = "darwin";
        goarch = "amd64";
      };
      "aarch64-darwin" = {
        goos = "darwin";
        goarch = "arm64";
      };
    }
    .${system} or (throw "nixpm.lib.go.mkEnv: unsupported targetSystem `${system}`");

  cleanRelPath =
    raw:
    let
      s1 = lib.removePrefix "./" (lib.removePrefix "/" raw);
      s2 = lib.removeSuffix "/" s1;
    in
    if s2 == "" then "." else s2;

  # Compute all ancestor directory paths for a relative path (e.g. "a/b/c" -> [ "a" "a/b" "a/b/c" ]).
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

  # Clean Go source tree filter dropping `.git`, `.nixpm`, `vendor`, `node_modules`, and `result*`.
  mkCleanSrc =
    rawArg:
    let
      cleanArgs = if builtins.isAttrs rawArg then rawArg else { src = rawArg; };
      src = cleanArgs.src;
      name = cleanArgs.name or "go-clean-src";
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
            || base == "vendor"
            || base == "node_modules"
            || lib.hasPrefix "result" base
          )
        else
          !(base == ".DS_Store");
    };

  # Pure-Nix per-binary source scoping helper for large Go monorepos.
  # Keeps ONLY the transitive local package dirs (and their //go:embed asset dirs)
  # so editing an unrelated service or package does not invalidate unchanged binaries.
  scopeSrc =
    {
      src,
      dirs ? [ ],
      embedDirs ? [ ],
      closures ? null,
      target ? null,
      targets ? null,
      extraPaths ? [ ],
      includeTests ? false,
      excludeTestDirs ? [ ],
      testAllowedDirs ? null,
      name ? "go-scoped-src",
    }:
    let
      parsedClosures =
        if closures == null then
          null
        else if builtins.isAttrs closures then
          closures
        else
          builtins.fromJSON (builtins.readFile closures);

      targetList =
        if targets != null then
          map cleanRelPath targets
        else if target != null then
          [ (cleanRelPath target) ]
        else
          [ ];

      closureTargetDirs =
        if parsedClosures != null && targetList != [ ] then
          lib.unique (
            lib.concatMap (
              t:
              if (parsedClosures.targets or { }) ? ${t} then
                parsedClosures.targets.${t}
              else
                throw ''
                  nixpm.lib.go.scopeSrc: target `${t}` not found in closures graph.
                  Regenerate with: nixpm go-closures -out <closures.json>
                ''
            ) targetList
          )
        else
          [ ];

      closureEmbedMap = if parsedClosures != null then (parsedClosures.embedDirs or { }) else { };
      allPkgDirs = lib.unique (map cleanRelPath (dirs ++ closureTargetDirs));
      allEmbedDirs = lib.unique (
        map cleanRelPath (
          embedDirs ++ lib.concatMap (d: closureEmbedMap.${d} or [ ]) allPkgDirs
        )
      );
      allExtraPaths = lib.unique (map cleanRelPath extraPaths);

      pkgDirSet = toSet allPkgDirs;
      embedDirSet = toSet allEmbedDirs;
      extraSet = toSet allExtraPaths;
      excludeTestDirSet = toSet (map cleanRelPath excludeTestDirs);
      testAllowedSet =
        if testAllowedDirs == null then
          null
        else
          toSet (map cleanRelPath testAllowedDirs);

      isTestAllowedInDir =
        dir:
        includeTests
        && !(excludeTestDirSet ? ${dir})
        && (testAllowedSet == null || testAllowedSet ? ${dir});

      # When includeTests = true, automatically keep `<pkgDir>/testdata/**` for every
      # test-enabled package directory!
      testdataDirs =
        if includeTests then
          map (d: if d == "." then "testdata" else "${d}/testdata") (
            builtins.filter isTestAllowedInDir allPkgDirs
          )
        else
          [ ];

      traverseDirSet = toSet (
        lib.concatMap ancestorsOf (allPkgDirs ++ allEmbedDirs ++ allExtraPaths ++ testdataDirs)
      );

      hasPrefixIn =
        prefixes: rel:
        lib.any (p: p == "." || rel == p || lib.hasPrefix "${p}/" rel) prefixes;

      srcRootStr = toString src;
      srcPrefix = "${srcRootStr}/";

      filter =
        path: type:
        let
          rel = lib.removePrefix srcPrefix (toString path);
          base = builtins.baseNameOf rel;
          parentDir =
            let
              d = builtins.dirOf rel;
            in
            if d == "" then "." else d;
        in
        if rel == srcRootStr || rel == "" then
          true
        else if type == "directory" then
          if base == ".git" || base == ".nixpm" || base == "vendor" || base == "node_modules" || lib.hasPrefix "result" base then
            false
          else
            (traverseDirSet ? ${rel})
            || (hasPrefixIn allEmbedDirs rel)
            || (hasPrefixIn allExtraPaths rel)
            || (includeTests && hasPrefixIn testdataDirs rel)
        else if rel == "go.mod" || rel == "go.sum" then
          true
        else if (extraSet ? ${rel}) || (hasPrefixIn allExtraPaths rel) then
          true
        else if includeTests && hasPrefixIn testdataDirs parentDir then
          true
        else if pkgDirSet ? ${parentDir} then
          if lib.hasSuffix "_test.go" base then isTestAllowedInDir parentDir else true
        else if (embedDirSet ? ${parentDir}) || (hasPrefixIn allEmbedDirs parentDir) then
          if lib.hasSuffix "_test.go" base then
            isTestAllowedInDir parentDir
          else if lib.hasSuffix ".go" base then
            pkgDirSet ? ${parentDir}
          else
            true
        else
          false;
    in
    builtins.path {
      inherit name filter;
      path = src;
    };

  nl = "\n";
  tab = "\t";
  cr = "\r";

  escapeRegex = builtins.replaceStrings
    [ "\\" "." "+" "*" "?" "(" ")" "[" "]" "{" "}" "^" "$" "|" ]
    [ "\\\\" "\\." "\\+" "\\*" "\\?" "\\(" "\\)" "\\[" "\\]" "\\{" "\\}" "\\^" "\\$" "\\|" ];

  isIgnoredGoDir =
    name:
    name == ".git"
    || name == ".nixpm"
    || name == "vendor"
    || name == "node_modules"
    || name == "testdata"
    || lib.hasPrefix "." name
    || lib.hasPrefix "_" name
    || lib.hasPrefix "result" name;

  # Pure-Nix `module <path>` extractor from `<src>/go.mod` (zero IFD).
  readModuleFromGoMod =
    src:
    let
      goModPath = src + "/go.mod";
      content =
        if builtins.pathExists goModPath then
          builtins.readFile goModPath
        else
          throw "nixpm.lib.go.mkAutoScoper: ${toString goModPath} not found (pass `module = \"...\";` explicitly)";
      matches = builtins.filter builtins.isList (
        builtins.split "(^|${nl})module[ ${tab}]+([^ ${tab}${nl}${cr}]+)" content
      );
    in
    if matches == [ ] then
      throw "nixpm.lib.go.mkAutoScoper: could not find `module` directive in ${toString goModPath}"
    else
      lib.removePrefix "\"" (lib.removeSuffix "\"" (builtins.elemAt (builtins.head matches) 1));

  hasGlobChar =
    s:
    lib.hasInfix "*" s || lib.hasInfix "?" s || lib.hasInfix "[" s;

  takeWhile =
    pred: xs:
    if xs == [ ] || !(pred (builtins.head xs)) then
      [ ]
    else
      [ (builtins.head xs) ] ++ takeWhile pred (builtins.tail xs);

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

  # Pure-Nix / Wasm-accelerated zero-IFD Go import & //go:embed closure scanner.
  # Builds a lazily-memoized trie mirroring `src`: each directory's `.go` files are
  # parsed AT MOST ONCE across any number of binaries, and untouched directories are
  # never read at all! When `builtins.wasm` is available (`useWasm ? (builtins ? wasm)`),
  # file lexing runs in compiled Wasm (real comment/string lexer, ~5-15x faster).
  mkAutoScoper =
    rawArg:
    let
      scoperArgs = if builtins.isAttrs rawArg then rawArg else { src = rawArg; };
      src = scoperArgs.src;
      effectiveUseWasm = resolveUseWasm "nixpm.lib.go.mkAutoScoper" (
        scoperArgs.useWasm or (builtins ? wasm)
      );
      goScanFilesWasm =
        if effectiveUseWasm then
          builtins.wasm {
            path = wasmEvalPath;
            function = "go_scan_files";
          }
        else
          null;
      modPath =
        if (scoperArgs.module or null) != null then
          scoperArgs.module
        else
          readModuleFromGoMod src;
      escapedMod = escapeRegex modPath;
      importRe = ''"${escapedMod}(/[^"${nl}${cr}${tab} \\]+)?"'';
      pkgRe = "(^|${nl})package[ ${tab}]+";
      declRe = "${nl}(func|type|var|const)[ ${tab}(]";
      embedRe = "(^|${nl})//go:embed[ ${tab}]+([^${nl}${cr}]+)";
      lineCommentRe = "//[^${nl}]*";
      wsRe = "[ ${tab}]+";

      parseGoFile =
        filePath:
        let
          content = builtins.readFile filePath;
          pkgSplit = builtins.split pkgRe content;
          afterPkg = if builtins.length pkgSplit >= 3 then builtins.elemAt pkgSplit 2 else content;
          header = builtins.head (builtins.split declRe afterPkg);
          cleanHeader = builtins.concatStringsSep "" (
            builtins.filter builtins.isString (builtins.split lineCommentRe header)
          );
          impMatches = builtins.filter builtins.isList (builtins.split importRe cleanHeader);
          localDeps = map (
            m:
            let
              sub = builtins.elemAt m 0;
            in
            if sub == null || sub == "" then "." else lib.removePrefix "/" sub
          ) impMatches;

          embedMatches = builtins.filter builtins.isList (builtins.split embedRe content);
          embedPatterns = lib.concatMap (
            m:
            let
              rawLine = builtins.elemAt m 1;
              toks = builtins.filter (x: builtins.isString x && x != "") (builtins.split wsRe rawLine);
            in
            map (t: lib.removePrefix "\"" (lib.removeSuffix "\"" t)) toks
          ) embedMatches;
        in
        {
          inherit localDeps embedPatterns;
        };

      mkLazyDirNode =
        absDir: relDir:
        let
          entries = builtins.readDir absDir;
          isNestedSubmod = relDir != "." && (entries ? "go.mod");

          # Subdirectory trie nodes (completely lazy until navigated!)
          subdirs =
            if isNestedSubmod then
              { }
            else
              lib.mapAttrs (
                name: _:
                mkLazyDirNode (absDir + "/${name}") (if relDir == "." then name else "${relDir}/${name}")
              ) (lib.filterAttrs (name: type: type == "directory" && !isIgnoredGoDir name) entries);

          goFiles = builtins.attrNames (
            lib.filterAttrs (
              name: type:
              (type == "regular" || type == "symlink")
              && lib.hasSuffix ".go" name
              && !lib.hasPrefix "." name
              && !lib.hasPrefix "_" name
            ) entries
          );
          prodGoFiles = builtins.filter (f: !lib.hasSuffix "_test.go" f) goFiles;
          testGoFiles = builtins.filter (f: lib.hasSuffix "_test.go" f) goFiles;

          resolvePatternDirs =
            pat:
            let
              p1 = lib.removePrefix "./" (lib.removePrefix "all:" pat);
              segs = builtins.filter (s: s != "" && s != ".") (lib.splitString "/" p1);
              staticSegs = takeWhile (s: !hasGlobChar s) segs;
              hasGlob = builtins.length staticSegs < builtins.length segs;
              staticRel = lib.concatStringsSep "/" staticSegs;
              fullRel =
                if staticRel == "" then
                  relDir
                else if relDir == "." then
                  staticRel
                else
                  "${relDir}/${staticRel}";
            in
            if staticSegs == [ ] then
              if builtins.length segs > 1 then
                # Pattern like `*/*.sql`: conservatively include immediate subdirs
                map (n: if relDir == "." then n else "${relDir}/${n}") (builtins.attrNames subdirs)
              else
                [ ]
            else if hasGlob then
              [ fullRel ]
            else if lookupNode fullRel != null then
              [ fullRel ]
            else
              let
                parent =
                  let
                    d = builtins.dirOf fullRel;
                  in
                  if d == "" then "." else d;
              in
              lib.optional (parent != relDir) parent;

          scanFiles =
            files:
            if files == [ ] then
              {
                localDeps = [ ];
                embedDirs = [ ];
              }
            else
              let
                raw =
                  if effectiveUseWasm then
                    goScanFilesWasm {
                      dir = absDir;
                      inherit files;
                      module = modPath;
                    }
                  else
                    let
                      parsed = map (f: parseGoFile (absDir + "/${f}")) files;
                    in
                    {
                      localDeps = lib.unique (lib.concatMap (p: p.localDeps) parsed);
                      embedPatterns = lib.unique (lib.concatMap (p: p.embedPatterns) parsed);
                    };
                # Keep only dirs that actually exist inside `src` (eliminates comment/doc false positives!)
                localDeps = builtins.filter (d: lookupNode d != null) raw.localDeps;
                embedDirs = lib.unique (lib.concatMap resolvePatternDirs raw.embedPatterns);
              in
              {
                inherit localDeps embedDirs;
              };

          prodScan = scanFiles prodGoFiles;
          testScan = scanFiles testGoFiles;
          allScan = {
            localDeps = lib.unique (prodScan.localDeps ++ testScan.localDeps);
            embedDirs = lib.unique (prodScan.embedDirs ++ testScan.embedDirs);
          };
        in
        {
          inherit
            relDir
            subdirs
            prodGoFiles
            testGoFiles
            prodScan
            allScan
            ;
          hasAnyGo = goFiles != [ ];
        };

      rootNode = mkLazyDirNode src ".";

      lookupNode =
        relDir:
        let
          clean = cleanRelPath relDir;
          parts = if clean == "." then [ ] else lib.splitString "/" clean;
        in
        lib.foldl' (
          node: part:
          if node != null && node.subdirs ? ${part} then node.subdirs.${part} else null
        ) rootNode parts;

      collectSubtreeDirs =
        node:
        (lib.optional node.hasAnyGo node.relDir)
        ++ lib.concatMap collectSubtreeDirs (builtins.attrValues node.subdirs);

      expandPatterns =
        patterns:
        lib.unique (
          lib.concatMap (
            raw:
            let
              p = lib.removePrefix "./" raw;
            in
            if raw == "./..." || raw == "..." then
              collectSubtreeDirs rootNode
            else if lib.hasSuffix "/..." p then
              let
                base = cleanRelPath (lib.removeSuffix "/..." p);
                n = lookupNode base;
              in
              if n != null then collectSubtreeDirs n else [ ]
            else
              let
                clean = cleanRelPath (lib.removePrefix "${modPath}/" (if raw == modPath then "." else raw));
              in
              lib.optional (lookupNode clean != null) clean
          ) patterns
        );

      closureFor =
        {
          targets,
          includeTests ? false,
          excludeTestDirs ? [ ],
          compileOnlyTargets ? [ ],
          extraTestTargets ? [ ],
        }:
        let
          excludeSet = toSet (map cleanRelPath excludeTestDirs);
          cleanPrimaryTargets = lib.unique (map cleanRelPath (targets ++ extraTestTargets));
          cleanCompileOnly = lib.unique (map cleanRelPath compileOnlyTargets);

          primaryNodes = builtins.genericClosure {
            startSet = map (t: { key = t; }) cleanPrimaryTargets;
            operator =
              item:
              let
                node = lookupNode item.key;
                useTests = includeTests && !(excludeSet ? ${item.key});
                scan =
                  if node == null then
                    {
                      localDeps = [ ];
                      embedDirs = [ ];
                    }
                  else if useTests then
                    node.allScan
                  else
                    node.prodScan;
              in
              map (d: { key = d; }) scan.localDeps;
          };
          primaryDirs = map (n: n.key) primaryNodes;

          compileOnlyNodes =
            if cleanCompileOnly == [ ] then
              [ ]
            else
              builtins.genericClosure {
                startSet = map (t: { key = t; }) cleanCompileOnly;
                operator =
                  item:
                  let
                    node = lookupNode item.key;
                  in
                  if node == null then [ ] else map (d: { key = d; }) node.prodScan.localDeps;
              };
          compileOnlyDirs = map (n: n.key) compileOnlyNodes;

          dirs = lib.unique (primaryDirs ++ compileOnlyDirs);
          testAllowedDirs =
            if includeTests then
              builtins.filter (d: !(excludeSet ? ${d})) primaryDirs
            else
              [ ];
          testAllowedSet = toSet testAllowedDirs;

          embedDirs = lib.unique (
            lib.concatMap (
              d:
              let
                node = lookupNode d;
              in
              if node == null then
                [ ]
              else if testAllowedSet ? ${d} then
                node.allScan.embedDirs
              else
                node.prodScan.embedDirs
            ) dirs
          );
        in
        {
          inherit
            dirs
            embedDirs
            testAllowedDirs
            ;
        };

      scopeFor =
        {
          targets,
          extraPaths ? [ ],
          includeTests ? false,
          excludeTestDirs ? [ ],
          compileOnlyTargets ? [ ],
          extraTestTargets ? [ ],
          name ? "go-scoped-src",
        }:
        let
          c = closureFor {
            inherit
              targets
              includeTests
              excludeTestDirs
              compileOnlyTargets
              extraTestTargets
              ;
          };
        in
        scopeSrc {
          inherit
            src
            name
            extraPaths
            includeTests
            excludeTestDirs
            ;
          inherit (c) dirs embedDirs;
          testAllowedDirs = if includeTests then c.testAllowedDirs else null;
        };
    in
    {
      module = modPath;
      backend = if effectiveUseWasm then "wasm" else "nix";
      inherit
        src
        closureFor
        scopeFor
        expandPatterns
        ;
    };

  mkEnv =
    args@{
      pkgs,
      registry,
      lockfile,
      targetSystem ? pkgs.stdenv.hostPlatform.system,
      registryName ? "default",
      checkRegistryRev ? true,
      module ? null,
      src ? null,
      srcGoMod ? null,
      goVersion ? null,
      goTrack ? null,
      defaultCgoEnabled ? "native",
      useWasm ? (builtins ? wasm),
      nixpm ? null,
      _sharedAutoScoper ? null,
    }:
    let
      buildSystem = pkgs.stdenv.buildPlatform.system;
      targetPlat = platformForSystem targetSystem;
      nixpmPkg = if nixpm != null then nixpm else self.packages.${buildSystem}.nixpm;
      defaultSrc = src;
      effectiveUseWasm = resolveUseWasm "nixpm.lib.go.mkEnv" useWasm;
      effectiveSrcGoMod =
        if srcGoMod != null then
          srcGoMod
        else if src != null && builtins.pathExists (src + "/go.mod") then
          src + "/go.mod"
        else
          null;
      defaultAutoScoper =
        if _sharedAutoScoper != null then
          _sharedAutoScoper
        else if src != null then
          mkAutoScoper {
            inherit src module;
            useWasm = effectiveUseWasm;
          }
        else
          null;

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
            nixpm.lib.go.mkEnv: unsupported lockfile schema `${rawLock.schema or ""}` (expected `nixpm.lock/v3`).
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
            nixpm.lib.go.mkEnv: registry revision mismatch between nixpm.lock and flake input `registry`!
              nixpm.lock (${registryName}): ${lockRev}
              flake input `registry`:       ${regRev}
            Fix:
              - Sync nixpm.lock to flake.lock:  nixpm lock --sync-flake ./flake.lock
              - Or update flake.lock input:     nix flake update nixpm-registry
              - Or bypass during local dev:     checkRegistryRev = false
          ''
        else
          registry;

      effectiveGoTrack =
        if goTrack != null then
          toString goTrack
        else if (lock.toolchainTracks or { }) ? go && lock.toolchainTracks.go != "" then
          toString lock.toolchainTracks.go
        else
          null;

      resolveGoTrackSet =
        sys:
        let
          goTracks = (checkedRegistry.tracks or { }).${sys}.go or null;
        in
        if effectiveGoTrack == null then
          null
        else if goTracks == null then
          throw ''
            nixpm.lib.go.mkEnv: `goTrack = "${effectiveGoTrack}"` requested, but the pinned registry does not export `tracks.${sys}.go`.
            Update your `nixpm-registry` input or omit `goTrack` / `[toolchain].go`.
          ''
        else if goTracks ? ${effectiveGoTrack} then
          goTracks.${effectiveGoTrack}
        else
          throw ''
            nixpm.lib.go.mkEnv: unknown Go toolchain track `${effectiveGoTrack}` for `${sys}`.
            Supported Go tracks: ${builtins.concatStringsSep ", " (builtins.attrNames goTracks)}
          '';

      buildTrackSet = resolveGoTrackSet buildSystem;
      targetTrackSet = resolveGoTrackSet targetSystem;

      buildTc =
        if buildTrackSet != null then
          buildTrackSet.toolchainPackages
        else
          checkedRegistry.toolchainPackages.${buildSystem}
            or (throw "nixpm.lib.go.mkEnv: registry has no toolchainPackages for buildSystem `${buildSystem}`");
      targetTc =
        if targetTrackSet != null then
          targetTrackSet.toolchainPackages
        else
          checkedRegistry.toolchainPackages.${targetSystem}
            or (throw "nixpm.lib.go.mkEnv: registry has no toolchainPackages for targetSystem `${targetSystem}`");
      targetPkgs =
        if targetTrackSet != null then
          targetTrackSet.packages
        else
          checkedRegistry.packages.${targetSystem}
            or (throw "nixpm.lib.go.mkEnv: registry has no packages for targetSystem `${targetSystem}`");

      stdlibCache = targetTc.go-stdlib-cache;
      stdlibCacheCgo = targetTc.go-stdlib-cache-cgo;

      defaultGoCC =
        if buildTc ? go-cc then
          buildTc.go-cc
        else
          pkgs.stdenv.cc;

      toolchain = {
        go = buildTc.go;
        goCompile = buildTc.go-compile;
        goCC = defaultGoCC;
        nixpm = nixpmPkg;
        targetGo = targetTc.go;
      };

      # Parse compact nixpm.lock/v3 (`lock.go = { "name@ver" = ...; }`).
      rawGoPkgs = lib.mapAttrsToList (
        key: _:
        let
          parts = lib.splitString "@" key;
          hasAt = builtins.length parts >= 2;
          ver = if hasAt then lib.last parts else "0.0.0";
          name = if hasAt then lib.concatStringsSep "@" (lib.init parts) else key;
        in
        {
          inherit name;
          version = ver;
        }
      ) (lock.go or { });

      lockedPackages = map (
        p:
        let
          attr = "go/${p.name}";
          drv =
            if targetPkgs ? ${attr} then
              targetPkgs.${attr}
            else
              throw ''
                nixpm.lib.go.mkEnv: locked Go package `${attr}` (${p.version or "unknown"}) not found in registry.packages.${targetSystem}.
                Ensure `nixpm.lock` and your `nixpm-registry` flake input are synced (`nixpm lock --sync-flake ./flake.lock`).
              '';
          pm = drv.passthru.nixpm or { };
        in
        {
          name = p.name;
          version = p.version or (drv.version or "0.0.0");
          inherit drv;
          importPath = pm.importPath or (builtins.head (lib.splitString "#" p.name));
          cgo = pm.cgo or (drv.dontStrip or false);
          nativeDeps = pm.nativeDeps or [ ];
          nativeLibs = pm.nativeLibs or [ ];
        }
      ) rawGoPkgs;

      hasCgoDeps = lib.any (p: p.cgo) lockedPackages;

      nativeDeps = lib.unique (lib.concatMap (p: p.nativeDeps) lockedPackages);
      nativeLibDirs = lib.unique (map (d: "${lib.getLib d}/lib") nativeDeps);
      nativeLibs = lib.unique (lib.concatMap (p: p.nativeLibs) lockedPackages);

      depStoreListFile = pkgs.writeText "nixpm-go-deps-list.txt" (
        lib.concatMapStrings (p: "${p.drv}\t${p.importPath}\n") lockedPackages
      );

      # Deduplicated pure-Go importcfg: target stdlibCache + every locked Go package's lib/importcfg.
      depsImportcfgNocgo =
        pkgs.runCommand "nixpm-go-deps-nocgo.importcfg" { } ''
          {
            cat "${stdlibCache}/stdlib.importcfg"
            printf '\n'
            while IFS=$'\t' read -r d imp || [ -n "$d" ]; do
              [ -z "$d" ] && continue
              if [ -f "$d/lib/importcfg" ]; then
                cat "$d/lib/importcfg"
                printf '\n'
              elif [ -f "$d/lib/pkg.a" ]; then
                printf 'packagefile %s=%s/lib/pkg.a\n' "$imp" "$d"
              fi
            done < "${depStoreListFile}"
          } | awk '
            /^packagefile / {
              line = $0
              sub(/^packagefile /, "", line)
              eq = index(line, "=")
              if (eq > 0) {
                key = substr(line, 1, eq - 1)
                if (!(key in seen)) {
                  seen[key] = 1
                  print $0
                }
              }
            }
          ' > "$out"
        '';

      # Deduplicated hybrid CGO importcfg: starts from pure-Go stdlibCache (matching precompiled
      # pure-Go deps' export fingerprints), layers in CGO-only stdlib packages (e.g. runtime/cgo)
      # from stdlibCacheCgo, then appends every locked Go package's lib/importcfg.
      depsImportcfg =
        pkgs.runCommand "nixpm-go-deps-cgo.importcfg" { } ''
          {
            cat "${stdlibCache}/stdlib.importcfg"
            printf '\n'
            cat "${stdlibCacheCgo}/stdlib.importcfg"
            printf '\n'
            while IFS=$'\t' read -r d imp || [ -n "$d" ]; do
              [ -z "$d" ] && continue
              if [ -f "$d/lib/importcfg" ]; then
                cat "$d/lib/importcfg"
                printf '\n'
              elif [ -f "$d/lib/pkg.a" ]; then
                printf 'packagefile %s=%s/lib/pkg.a\n' "$imp" "$d"
              fi
            done < "${depStoreListFile}"
          } | awk '
            /^packagefile / {
              line = $0
              sub(/^packagefile /, "", line)
              eq = index(line, "=")
              if (eq > 0) {
                key = substr(line, 1, eq - 1)
                if (!(key in seen)) {
                  seen[key] = 1
                  print $0
                }
              }
            }
          ' > "$out"
        '';

      vendorSpecFile = pkgs.writeText "nixpm-go-vendor-spec.json" (
        builtins.toJSON (
          map (p: {
            importPath = p.importPath;
            version = p.version;
            out = "${p.drv}";
            source = "${p.drv.source}";
          }) lockedPackages
        )
      );

      mkVendor =
        {
          module ? null,
          srcGoMod ? null,
          goVersion ? null,
        }:
        pkgs.runCommand "nixpm-go-vendor"
          {
            nativeBuildInputs = [ nixpmPkg ];
          }
          ''
            ${nixpmPkg}/bin/nixpm go-vendor \
              -out "$out" \
              -spec "${vendorSpecFile}" \
              -go "${buildTc.go}/bin/go" \
              ${lib.optionalString (module != null) "-module ${lib.escapeShellArg module}"} \
              ${lib.optionalString (srcGoMod != null) "-src-gomod ${lib.escapeShellArg "${srcGoMod}"}"} \
              ${lib.optionalString (goVersion != null) "-go-version ${lib.escapeShellArg goVersion}"}
          '';

      defaultVendor = mkVendor {
        inherit module goVersion;
        srcGoMod = effectiveSrcGoMod;
      };

      defaultModule = module;

      # Memoized per-target environments so a single `goEnv` serves native + Linux cross-builds
      # without each monorepo writing its own `mkGoEnvFor` cache (and shares `defaultAutoScoper`!).
      envByTarget = lib.genAttrs supportedSystems (
        sys:
        if sys == targetSystem then
          selfEnv
        else
          mkEnv (
            args
            // {
              targetSystem = sys;
              _sharedAutoScoper = defaultAutoScoper;
            }
          )
      );

      forTarget =
        sys:
        if envByTarget ? ${sys} then
          envByTarget.${sys}
        else
          mkEnv (
            args
            // {
              targetSystem = sys;
              _sharedAutoScoper = defaultAutoScoper;
            }
          );

      resolveCgoSetting =
        raw:
        if raw == "native" then
          buildSystem == targetSystem
        else if raw == "auto" then
          (buildSystem == targetSystem) && hasCgoDeps
        else if raw == null then
          if buildSystem == targetSystem then
            resolveCgoSetting defaultCgoEnabled
          else
            false
        else
          raw;

      resolveCCPkg =
        cc:
        if cc != null then
          cc
        else if buildSystem == targetSystem then
          defaultGoCC
        else
          pkgs.stdenv.cc;

      resolveCCBin =
        cc:
        if builtins.isString cc then
          cc
        else
          "${resolveCCPkg cc}/bin/cc";

      mkExtLdFlagsStr =
        extraExtLdFlags:
        lib.concatStringsSep " " (
          (lib.concatMap (d: [
            "-L${d}"
            "-Wl,-rpath,${d}"
          ]) nativeLibDirs)
          ++ (map (l: "-l${l}") nativeLibs)
          ++ extraExtLdFlags
        );

      # Shared `nixpm go-test` invocation used by both `mkTestCheck` and `buildApplication` (`doCheck = true`).
      mkGoTestCommand =
        {
          module ? defaultModule,
          packages ? [ "./..." ],
          cgoEnabled ? hasCgoDeps,
          tags ? [ ],
          run ? "",
          skip ? "",
          timeout ? "",
          count ? "1",
          short ? false,
          verbose ? false,
          race ? false,
          jobs ? 1,
          vendor ? null,
          cc ? null,
          extraExtLdFlags ? [ ],
          extraFlags ? [ ],
        }:
        let
          needCgo = cgoEnabled || race;
          importCfg = if cgoEnabled then depsImportcfg else depsImportcfgNocgo;
          vendorTree = if vendor != null then vendor else defaultVendor;
          tagsStr = if builtins.isList tags then lib.concatStringsSep "," tags else tags;
          ccBin = resolveCCBin cc;
          extLdFlagsStr = mkExtLdFlagsStr extraExtLdFlags;
          extraFlagArgs = lib.concatMapStringsSep " " lib.escapeShellArg extraFlags;
          pkgArgs = lib.concatMapStringsSep " " lib.escapeShellArg packages;
        in
        ''
          ${nixpmPkg}/bin/nixpm go-test \
            -go "${buildTc.go}/bin/go" \
            -src "$PWD" \
            -j "${toString jobs}" \
            ${lib.optionalString (!race) "-importcfg ${lib.escapeShellArg "${importCfg}"}"} \
            ${lib.optionalString (module != null) "-module ${lib.escapeShellArg module}"} \
            ${lib.optionalString needCgo "-cc ${lib.escapeShellArg ccBin}"} \
            ${lib.optionalString cgoEnabled "-cgo"} \
            ${lib.optionalString (cgoEnabled && extLdFlagsStr != "") "-extldflags ${lib.escapeShellArg extLdFlagsStr}"} \
            ${lib.optionalString (tagsStr != "") "-tags ${lib.escapeShellArg tagsStr}"} \
            ${lib.optionalString (run != "") "-run ${lib.escapeShellArg run}"} \
            ${lib.optionalString (skip != "") "-skip ${lib.escapeShellArg skip}"} \
            ${lib.optionalString (timeout != "") "-timeout ${lib.escapeShellArg timeout}"} \
            ${lib.optionalString (count != "") "-count ${lib.escapeShellArg count}"} \
            ${lib.optionalString short "-short"} \
            ${lib.optionalString verbose "-v"} \
            ${lib.optionalString race "-race -vendor ${lib.escapeShellArg "${vendorTree}"}"} \
            ${extraFlagArgs} \
            ${pkgArgs}
        '';

      # Reusable shell setup snippet for offline vendor-based Go tooling (golangci-lint, go vet, go build).
      mkVendorShellSetup =
        {
          vendor ? null,
          cc ? null,
          cgoEnabled ? true,
          copyGoMod ? true,
          workDir ? "work",
        }:
        let
          vendorTree = if vendor != null then vendor else defaultVendor;
          ccBin = resolveCCBin cc;
        in
        ''
          cp -r "$src" ${lib.escapeShellArg workDir}
          chmod -R u+w ${lib.escapeShellArg workDir}
          cd ${lib.escapeShellArg workDir}
          rm -rf vendor
          ln -s "${vendorTree}/vendor" vendor
          ${lib.optionalString copyGoMod ''cp "${vendorTree}/go.mod" go.mod''}
          export HOME="$TMPDIR/home"
          export GOCACHE="$TMPDIR/go-build"
          export GOPATH="$TMPDIR/gopath"
          export GOLANGCI_LINT_CACHE="$TMPDIR/golangci-lint-cache"
          export GOPROXY=off
          export GOWORK=off
          export GOTOOLCHAIN=local
          export GOTELEMETRY=off
          export GOFLAGS="-mod=vendor"
          export CGO_ENABLED=${if cgoEnabled then "1" else "0"}
          ${lib.optionalString cgoEnabled ''export CC="${ccBin}"''}
          mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$GOLANGCI_LINT_CACHE"
        '';

      buildApplication =
        appArgs@{
          pname,
          version ? "0.0.0",
          src ? defaultSrc,
          module ? defaultModule,
          subPackages ? [ "." ],
          targetSystem ? null,
          cgoEnabled ? null,
          ldflags ? [
            "-s"
            "-w"
          ],
          tags ? [ ],
          extraBinaries ? { },
          skip ? [ ],
          closures ? null,
          autoScope ? false,
          autoScoper ? null,
          extraSrcPaths ? [ ],
          cc ? null,
          extraExtLdFlags ? [ ],
          stripToolchainRefs ? true,
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          doCheck ? false,
          nativeCheckInputs ? [ ],
          checkFlags ? [ ],
          checkPackages ? [ "./..." ],
          checkTags ? null,
          checkTimeout ? "",
          checkSkip ? "",
          checkRun ? "",
          checkCount ? "1",
          checkShort ? false,
          checkVerbose ? false,
          checkRace ? false,
          checkJobs ? 1,
          checkVendor ? null,
          preBuild ? "",
          postBuild ? "",
          preCheck ? "",
          postCheck ? "",
          postInstall ? "",
          meta ? { },
        }:
        if targetSystem != null && targetSystem != targetSystemCurrent then
          (forTarget targetSystem).buildApplication (builtins.removeAttrs appArgs [ "targetSystem" ])
        else
          let
            effectiveCgo = resolveCgoSetting cgoEnabled;
            importCfg = if effectiveCgo then depsImportcfg else depsImportcfgNocgo;
            ldflagsStr =
              if builtins.isList ldflags then
                lib.concatStringsSep " " ldflags
              else
                ldflags;
            tagsStr =
              if builtins.isList tags then
                lib.concatStringsSep "," tags
              else
                tags;
            skipStr =
              if builtins.isList skip then
                lib.concatStringsSep "," skip
              else
                skip;
            ccPkg = resolveCCPkg cc;
            ccBin = resolveCCBin cc;
            extLdFlagsStr = mkExtLdFlagsStr extraExtLdFlags;

            subPkgEntries = map (
              sp:
              let
                cleanSp = cleanRelPath sp;
                binName =
                  if cleanSp == "." then
                    pname
                  else
                    builtins.baseNameOf cleanSp;
              in
              {
                dir = cleanSp;
                name = binName;
              }
            ) subPackages;

            extraBinEntries = lib.mapAttrsToList (name: dir: {
              inherit name;
              dir = cleanRelPath dir;
            }) extraBinaries;

            allBinEntries = subPkgEntries ++ extraBinEntries;

            scopedResult =
              let
                baseSrc =
                  if src != null then
                    src
                  else
                    throw "nixpm.lib.go.buildApplication (${pname}): `src` is required (pass `src = ./go;` here or on `mkEnv`)";
              in
              if autoScope || autoScoper != null then
                let
                  scoper =
                    if autoScoper != null then
                      autoScoper
                    else if defaultAutoScoper != null && baseSrc == defaultSrc then
                      defaultAutoScoper
                    else
                      mkAutoScoper {
                        src = baseSrc;
                        inherit module;
                        useWasm = effectiveUseWasm;
                      };
                  binTargets = map (b: b.dir) allBinEntries;
                  testTargets = if doCheck then scoper.expandPatterns checkPackages else [ ];
                  c = scoper.closureFor {
                    targets = binTargets ++ testTargets;
                    includeTests = doCheck;
                  };
                in
                {
                  src = scopeSrc {
                    src = baseSrc;
                    name = "${pname}-src";
                    inherit (c) dirs embedDirs;
                    extraPaths = extraSrcPaths;
                    includeTests = doCheck;
                  };
                  localDirs = c.dirs;
                  embedDirs = c.embedDirs;
                }
              else if closures != null then
                let
                  parsedClosures =
                    if builtins.isAttrs closures then
                      closures
                    else
                      builtins.fromJSON (builtins.readFile closures);
                  tList = map (b: b.dir) allBinEntries;
                  dirs = lib.unique (
                    lib.concatMap (t: (parsedClosures.targets or { }).${t} or [ ]) tList
                  );
                  embedDirs = lib.unique (
                    lib.concatMap (d: (parsedClosures.embedDirs or { }).${d} or [ ]) dirs
                  );
                in
                {
                  src = scopeSrc {
                    src = baseSrc;
                    closures = parsedClosures;
                    name = "${pname}-src";
                    targets = tList;
                    extraPaths = extraSrcPaths;
                    includeTests = doCheck;
                  };
                  localDirs = dirs;
                  inherit embedDirs;
                }
              else
                {
                  src = baseSrc;
                  localDirs = null;
                  embedDirs = null;
                };

            effectiveSrc = scopedResult.src;

            compileAllScript = lib.concatMapStringsSep "\n" (
              b:
              let
                safeId = builtins.replaceStrings [ "/" "." "@" ":" " " ] [ "_" "_" "_" "_" "_" ] b.name;
              in
              ''
                ${nixpmPkg}/bin/nixpm go-compile \
                  -go "${buildTc.go}/bin/go" \
                  -src "$PWD" \
                  -out-lib "$TMPDIR/obj-${safeId}" \
                  -importcfg "${importCfg}" \
                  -goos "${targetPlat.goos}" \
                  -goarch "${targetPlat.goarch}" \
                  -ldflags ${lib.escapeShellArg ldflagsStr} \
                  ${lib.optionalString (module != null) "-module ${lib.escapeShellArg module}"} \
                  ${lib.optionalString (tagsStr != "") "-tags ${lib.escapeShellArg tagsStr}"} \
                  ${lib.optionalString (skipStr != "") "-skip ${lib.escapeShellArg skipStr}"} \
                  ${lib.optionalString effectiveCgo ''-cgo -extld ${lib.escapeShellArg ccBin}''} \
                  ${lib.optionalString (effectiveCgo && extLdFlagsStr != "") "-extldflags ${lib.escapeShellArg extLdFlagsStr}"} \
                  -link-main ${lib.escapeShellArg b.dir} \
                  -link-out "$out/bin/${b.name}"
                ${lib.optionalString stripToolchainRefs ''
                  remove-references-to -t "${buildTc.go}" "$out/bin/${b.name}"
                  remove-references-to -t "${nixpmPkg}" "$out/bin/${b.name}"
                ''}
              ''
            ) allBinEntries;

            effectiveCheckTags = if checkTags != null then checkTags else tags;
            needCheckCgo = effectiveCgo || checkRace;
          in
          pkgs.stdenvNoCC.mkDerivation {
            inherit
              pname
              version
              env
              doCheck
              ;
            src = effectiveSrc;
            meta =
              (lib.optionalAttrs (builtins.length allBinEntries == 1) {
                mainProgram = (builtins.head allBinEntries).name;
              })
              // meta;
            dontConfigure = true;
            dontFixup = (buildSystem != targetSystemCurrent) || (stripToolchainRefs && !effectiveCgo);

            nativeBuildInputs =
              [
                buildTc.go
                nixpmPkg
              ]
              ++ lib.optional stripToolchainRefs pkgs.removeReferencesTo
              ++ lib.optional (effectiveCgo && !builtins.isString cc) ccPkg
              ++ nativeBuildInputs;

            nativeCheckInputs =
              lib.optional (doCheck && needCheckCgo && !effectiveCgo && !builtins.isString cc) ccPkg
              ++ nativeCheckInputs;

            buildInputs = lib.optionals (effectiveCgo || (doCheck && needCheckCgo)) nativeDeps ++ buildInputs;

            buildPhase = ''
              runHook preBuild
              export HOME="$TMPDIR/home"
              export GOCACHE="$TMPDIR/go-build"
              export GOPATH="$TMPDIR/gopath"
              export GOPROXY=off
              export GOWORK=off
              export GOTELEMETRY=off
              export CGO_ENABLED=${if effectiveCgo then "1" else "0"}
              export GOOS="${targetPlat.goos}"
              export GOARCH="${targetPlat.goarch}"
              mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/bin"
              ${preBuild}
              ${compileAllScript}
              ${postBuild}
              runHook postBuild
            '';

            checkPhase = ''
              runHook preCheck
              export HOME="$TMPDIR/home"
              export GOCACHE="$TMPDIR/go-build"
              export GOPATH="$TMPDIR/gopath"
              export GOPROXY=off
              export GOWORK=off
              export GOTELEMETRY=off
              export CGO_ENABLED=${if needCheckCgo then "1" else "0"}
              mkdir -p "$HOME" "$GOCACHE" "$GOPATH"
              ${preCheck}
              ${mkGoTestCommand {
                inherit module cc extraExtLdFlags;
                packages = checkPackages;
                cgoEnabled = effectiveCgo;
                tags = effectiveCheckTags;
                run = checkRun;
                skip = checkSkip;
                timeout = checkTimeout;
                count = checkCount;
                short = checkShort;
                verbose = checkVerbose;
                race = checkRace;
                jobs = checkJobs;
                vendor = checkVendor;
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
              inherit (scopedResult) localDirs embedDirs;
            };
          };

      targetSystemCurrent = targetSystem;

      mkTestCheck =
        {
          name ? "go-test",
          src ? defaultSrc,
          module ? defaultModule,
          packages ? [ "./..." ],
          cgoEnabled ? hasCgoDeps,
          autoScope ? false,
          autoScoper ? null,
          scopeTargets ? null,
          excludeTestDirs ? [ ],
          compileOnlyTargets ? [ ],
          extraTestTargets ? [ ],
          extraSrcPaths ? [ ],
          tags ? [ ],
          run ? "",
          skip ? "",
          timeout ? "",
          count ? "1",
          short ? false,
          verbose ? false,
          race ? false,
          jobs ? 1,
          vendor ? null,
          cc ? null,
          extraExtLdFlags ? [ ],
          extraFlags ? [ ],
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          needCgo = cgoEnabled || race;
          ccPkg = resolveCCPkg cc;
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.go.mkTestCheck (${name}): `src` is required (pass `src = ./go;` here or on `mkEnv`)";
          effectiveTestSrc =
            if autoScope || autoScoper != null || scopeTargets != null then
              let
                scoper =
                  if autoScoper != null then
                    autoScoper
                  else if defaultAutoScoper != null && baseSrc == defaultSrc then
                    defaultAutoScoper
                  else
                    mkAutoScoper {
                      src = baseSrc;
                      inherit module;
                      useWasm = effectiveUseWasm;
                    };
                rawTargets =
                  if scopeTargets != null then
                    scoper.expandPatterns scopeTargets
                  else
                    scoper.expandPatterns packages;
              in
              scoper.scopeFor {
                name = "${name}-src";
                targets = rawTargets;
                inherit
                  excludeTestDirs
                  compileOnlyTargets
                  extraTestTargets
                  ;
                extraPaths = extraSrcPaths;
                includeTests = true;
              }
            else
              baseSrc;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            env
            ;
          src = effectiveTestSrc;
          dontConfigure = true;
          dontInstall = true;

          nativeBuildInputs =
            [
              buildTc.go
              nixpmPkg
            ]
            ++ lib.optional (needCgo && !builtins.isString cc) ccPkg
            ++ nativeBuildInputs;

          buildInputs = lib.optionals needCgo nativeDeps ++ buildInputs;

          buildPhase = ''
            export HOME="$TMPDIR/home"
            export GOCACHE="$TMPDIR/go-build"
            export GOPATH="$TMPDIR/gopath"
            export GOPROXY=off
            export GOWORK=off
            export GOTELEMETRY=off
            export CGO_ENABLED=${if needCgo then "1" else "0"}
            mkdir -p "$HOME" "$GOCACHE" "$GOPATH"
            ${preCheck}
            ${mkGoTestCommand {
              inherit
                module
                packages
                cgoEnabled
                tags
                run
                skip
                timeout
                count
                short
                verbose
                race
                jobs
                vendor
                cc
                extraExtLdFlags
                extraFlags
                ;
            }}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      mkLintCheck =
        {
          name ? "golangci-lint",
          src ? defaultSrc,
          module ? defaultModule,
          packages ? [ "./..." ],
          lintPackages ? null,
          autoScope ? false,
          autoScoper ? null,
          scopeTargets ? null,
          excludeTestDirs ? [ ],
          compileOnlyTargets ? [ ],
          extraTestTargets ? [ ],
          extraSrcPaths ? [ ],
          golangciLint ? pkgs.golangci-lint,
          config ? null,
          configFile ? null,
          checkGofmt ? false,
          runGoBuild ? false,
          extraFlags ? [ ],
          extraArgs ? [ ],
          vendor ? null,
          cgoEnabled ? (buildSystem == targetSystem),
          cc ? null,
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          ccPkg = resolveCCPkg cc;
          baseSrc =
            if src != null then
              src
            else
              throw "nixpm.lib.go.mkLintCheck (${name}): `src` is required (pass `src = ./go;` here or on `mkEnv`)";
          useAutoScope = autoScope || autoScoper != null || scopeTargets != null;
          lintSrc =
            if useAutoScope then
              let
                scoper =
                  if autoScoper != null then
                    autoScoper
                  else if defaultAutoScoper != null && baseSrc == defaultSrc then
                    defaultAutoScoper
                  else
                    mkAutoScoper {
                      src = baseSrc;
                      inherit module;
                      useWasm = effectiveUseWasm;
                    };
                rawTargets =
                  if scopeTargets != null then
                    scoper.expandPatterns scopeTargets
                  else
                    scoper.expandPatterns packages;
              in
              scoper.scopeFor {
                name = "${name}-src";
                targets = rawTargets;
                inherit
                  excludeTestDirs
                  compileOnlyTargets
                  extraTestTargets
                  ;
                extraPaths = extraSrcPaths;
                includeTests = true;
              }
            else if defaultCleanSrc != null && baseSrc == defaultSrc then
              defaultCleanSrc
            else
              mkCleanSrc {
                src = baseSrc;
                name = "${name}-src";
              };
          effectiveConfig = if config != null then config else configFile;
          effectiveLintPackages =
            if lintPackages != null then
              lintPackages
            else if useAutoScope then
              [ "./..." ]
            else
              packages;
          lintArgs =
            [
              "run"
              "--modules-download-mode=vendor"
            ]
            ++ lib.optionals (effectiveConfig != null) [
              "-c"
              "${effectiveConfig}"
            ]
            ++ extraFlags
            ++ extraArgs
            ++ effectiveLintPackages;
          goBuildArgs = lib.concatMapStringsSep " " lib.escapeShellArg effectiveLintPackages;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            env
            ;
          src = lintSrc;
          dontConfigure = true;
          dontUnpack = true;
          dontInstall = true;

          nativeBuildInputs =
            [
              buildTc.go
              golangciLint
            ]
            ++ lib.optional (cgoEnabled && !builtins.isString cc) ccPkg
            ++ nativeBuildInputs;

          buildInputs = lib.optionals cgoEnabled nativeDeps ++ buildInputs;

          buildPhase = ''
            ${mkVendorShellSetup {
              inherit vendor cc cgoEnabled;
              copyGoMod = true;
            }}
            ${preCheck}
            ${lib.optionalString checkGofmt ''
              _nixpm_unformatted="$(find . -name '*.go' -not -path './vendor/*' -not -path './.git/*' -exec "${buildTc.go}/bin/gofmt" -l {} +)"
              if [ -n "$_nixpm_unformatted" ]; then
                echo "gofmt check failed on the following file(s):" >&2
                echo "$_nixpm_unformatted" >&2
                exit 1
              fi
            ''}
            golangci-lint ${lib.concatMapStringsSep " " lib.escapeShellArg lintArgs}
            ${lib.optionalString runGoBuild ''
              go build ${goBuildArgs}
            ''}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

      defaultCleanSrc =
        if defaultSrc != null then
          mkCleanSrc {
            src = defaultSrc;
            name = "go-clean-src";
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
            throw "nixpm.lib.go.mkCleanSrc: pass `src = ./go;` on mkEnv or pass an attrset `{ src = ./go; name = \"...\"; }`"
        else
          mkCleanSrc (
            (lib.optionalAttrs (defaultSrc != null) { src = defaultSrc; }) // rawArg
          );

      devShellPackages = [
        nixpmPkg
        buildTc.go
      ];

      # Zero-config shellHook for offline local `go build`, `go test`, and `gopls`
      # without checked-in `go.mod` / `go.sum`!
      mkDevShellHook =
        rawArg:
        let
          hookArgs =
            if rawArg == null then
              { }
            else if builtins.isAttrs rawArg then
              rawArg
            else
              { goDir = rawArg; };
          goDir = cleanRelPath (hookArgs.goDir or ".");
          vendorTree = hookArgs.vendor or defaultVendor;
          exportGoFlags = hookArgs.exportGoFlags or true;
          exportGoproxyOff = hookArgs.exportGoproxyOff or true;
        in
        ''
          _nixpm_repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
          _nixpm_go_dir="$_nixpm_repo_root${lib.optionalString (goDir != ".") "/${goDir}"}"
          if [ -d "$_nixpm_go_dir" ]; then
            if [ -L "$_nixpm_go_dir/vendor" ] || [ ! -e "$_nixpm_go_dir/vendor" ]; then
              rm -f "$_nixpm_go_dir/vendor"
              ln -s "${vendorTree}/vendor" "$_nixpm_go_dir/vendor"
            fi
            if [ -L "$_nixpm_go_dir/go.mod" ] || [ ! -e "$_nixpm_go_dir/go.mod" ]; then
              rm -f "$_nixpm_go_dir/go.mod"
              ln -s "${vendorTree}/go.mod" "$_nixpm_go_dir/go.mod"
            fi
          fi
          ${lib.optionalString exportGoFlags ''
            case " ''${GOFLAGS:-} " in
              *" -mod=vendor "*) ;;
              *) export GOFLAGS="-mod=vendor''${GOFLAGS:+ $GOFLAGS}" ;;
            esac
          ''}
          ${lib.optionalString exportGoproxyOff ''
            export GOPROXY=off
            export GOTOOLCHAIN=local
          ''}
          unset _nixpm_repo_root _nixpm_go_dir
        '';

      selfEnv = {
        inherit
          buildSystem
          targetSystem
          stdlibCache
          stdlibCacheCgo
          toolchain
          lockedPackages
          hasCgoDeps
          nativeDeps
          nativeLibDirs
          nativeLibs
          depsImportcfg
          depsImportcfgNocgo
          mkVendor
          mkVendorShellSetup
          mkAutoScoper
          scopeSrc
          forTarget
          buildApplication
          mkTestCheck
          mkLintCheck
          devShellPackages
          mkDevShellHook
          ;
        inherit (targetPlat) goos goarch;
        lockfile = lock;
        goTrack = effectiveGoTrack;
        vendor = defaultVendor;
        autoScoper = defaultAutoScoper;
        wasmEnabled = effectiveUseWasm;
        cleanSrc = defaultCleanSrc;
        mkCleanSrc = mkEnvCleanSrc;
      };
    in
    selfEnv;
in
{
  inherit
    mkEnv
    mkAutoScoper
    mkCleanSrc
    scopeSrc
    ;
}
