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
      traverseDirSet = toSet (
        lib.concatMap ancestorsOf (allPkgDirs ++ allEmbedDirs ++ allExtraPaths)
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
        else if rel == "go.mod" || rel == "go.sum" then
          true
        else if (extraSet ? ${rel}) || (hasPrefixIn allExtraPaths rel) then
          true
        else if pkgDirSet ? ${parentDir} then
          if lib.hasSuffix "_test.go" base then includeTests else true
        else if (embedDirSet ? ${parentDir}) || (hasPrefixIn allEmbedDirs parentDir) then
          if lib.hasSuffix "_test.go" base then
            includeTests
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

  mkEnv =
    args@{
      pkgs,
      registry,
      lockfile,
      targetSystem ? pkgs.stdenv.hostPlatform.system,
      registryName ? "default",
      checkRegistryRev ? true,
      module ? null,
      srcGoMod ? null,
      goVersion ? null,
      defaultCgoEnabled ? false,
      nixpm ? null,
    }:
    let
      buildSystem = pkgs.stdenv.buildPlatform.system;
      targetPlat = platformForSystem targetSystem;
      nixpmPkg = if nixpm != null then nixpm else self.packages.${buildSystem}.nixpm;

      lock =
        if builtins.isAttrs lockfile then
          lockfile
        else
          builtins.fromJSON (builtins.readFile lockfile);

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

      buildTc =
        checkedRegistry.toolchainPackages.${buildSystem}
          or (throw "nixpm.lib.go.mkEnv: registry has no toolchainPackages for buildSystem `${buildSystem}`");
      targetTc =
        checkedRegistry.toolchainPackages.${targetSystem}
          or (throw "nixpm.lib.go.mkEnv: registry has no toolchainPackages for targetSystem `${targetSystem}`");
      targetPkgs =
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

      # Support both compact nixpm.lock/v3 (`lock.go = { "name@ver" = ...; }`)
      # and legacy nixpm.lock/v2 (`lock.packages = [ { ecosystem = "go"; name = ...; } ]`).
      rawGoPkgs =
        if lock ? go && builtins.isAttrs lock.go then
          lib.mapAttrsToList (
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
          ) lock.go
        else
          builtins.filter (p: (p.ecosystem or "") == "go") (lock.packages or [ ]);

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
        inherit module srcGoMod goVersion;
      };

      defaultModule = module;

      # Memoized per-target environments so a single `goEnv` serves native + Linux cross-builds
      # without each monorepo writing its own `mkGoEnvFor` cache!
      envByTarget = lib.genAttrs supportedSystems (
        sys:
        if sys == targetSystem then
          selfEnv
        else
          mkEnv (args // { targetSystem = sys; })
      );

      forTarget =
        sys:
        if envByTarget ? ${sys} then
          envByTarget.${sys}
        else
          mkEnv (args // { targetSystem = sys; });

      resolveCgoSetting =
        raw:
        if raw == "auto" then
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
          src,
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

            effectiveSrc =
              if closures != null then
                scopeSrc {
                  inherit src closures;
                  name = "${pname}-src";
                  targets = map (b: b.dir) allBinEntries;
                  extraPaths = extraSrcPaths;
                  includeTests = doCheck;
                }
              else
                src;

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
          };

      targetSystemCurrent = targetSystem;

      mkTestCheck =
        {
          name ? "go-test",
          src,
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
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          needCgo = cgoEnabled || race;
          ccPkg = resolveCCPkg cc;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            src
            env
            ;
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
          src,
          packages ? [ "./..." ],
          golangciLint ? pkgs.golangci-lint,
          configFile ? null,
          extraArgs ? [ ],
          vendor ? null,
          cgoEnabled ? true,
          cc ? null,
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          ccPkg = resolveCCPkg cc;
          lintArgs =
            [
              "run"
              "--modules-download-mode=vendor"
            ]
            ++ lib.optionals (configFile != null) [
              "-c"
              "${configFile}"
            ]
            ++ extraArgs
            ++ packages;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit
            name
            src
            env
            ;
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
            golangci-lint ${lib.concatMapStringsSep " " lib.escapeShellArg lintArgs}
            ${postCheck}
            echo "passed" > "$out"
          '';
        };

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
          scopeSrc
          forTarget
          buildApplication
          mkTestCheck
          mkLintCheck
          ;
        inherit (targetPlat) goos goarch;
        lockfile = lock;
        vendor = defaultVendor;
      };
    in
    selfEnv;
in
{
  inherit mkEnv scopeSrc;
}
