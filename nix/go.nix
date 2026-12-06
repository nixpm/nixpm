{ self, nixpkgs }:
let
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

  mkEnv =
    {
      pkgs,
      registry,
      lockfile,
      targetSystem ? pkgs.stdenv.hostPlatform.system,
      registryName ? "default",
      checkRegistryRev ? true,
      module ? null,
      srcGoMod ? null,
      goVersion ? null,
      nixpm ? null,
    }:
    let
      inherit (pkgs) lib;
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

      rawGoPkgs = builtins.filter (p: (p.ecosystem or "") == "go") (lock.packages or [ ]);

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

      buildApplication =
        {
          pname,
          version ? "0.0.0",
          src,
          module ? defaultModule,
          subPackages ? [ "." ],
          cgoEnabled ? false,
          ldflags ? [
            "-s"
            "-w"
          ],
          tags ? [ ],
          extraBinaries ? { },
          skip ? [ ],
          cc ? null,
          extraExtLdFlags ? [ ],
          stripToolchainRefs ? true,
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          preBuild ? "",
          postBuild ? "",
          postInstall ? "",
          meta ? { },
        }:
        let
          importCfg = if cgoEnabled then depsImportcfg else depsImportcfgNocgo;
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
          ccPkg =
            if cc != null then
              cc
            else if buildSystem == targetSystem then
              defaultGoCC
            else
              pkgs.stdenv.cc;
          ccBin =
            if builtins.isString cc then
              cc
            else
              "${ccPkg}/bin/cc";
          extLdFlagList =
            (lib.concatMap (d: [
              "-L${d}"
              "-Wl,-rpath,${d}"
            ]) nativeLibDirs)
            ++ (map (l: "-l${l}") nativeLibs)
            ++ extraExtLdFlags;
          extLdFlagsStr = lib.concatStringsSep " " extLdFlagList;

          subPkgEntries = map (
            sp:
            let
              cleanSp = lib.removePrefix "./" sp;
              binName =
                if cleanSp == "" || cleanSp == "." then
                  pname
                else
                  builtins.baseNameOf cleanSp;
            in
            {
              dir = if cleanSp == "" then "." else cleanSp;
              name = binName;
            }
          ) subPackages;

          extraBinEntries = lib.mapAttrsToList (name: dir: {
            inherit name;
            dir =
              let
                c = lib.removePrefix "./" dir;
              in
              if c == "" then "." else c;
          }) extraBinaries;

          allBinEntries = subPkgEntries ++ extraBinEntries;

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
                ${lib.optionalString cgoEnabled ''-cgo -extld ${lib.escapeShellArg ccBin}''} \
                ${lib.optionalString (cgoEnabled && extLdFlagsStr != "") "-extldflags ${lib.escapeShellArg extLdFlagsStr}"} \
                -link-main ${lib.escapeShellArg b.dir} \
                -link-out "$out/bin/${b.name}"
              ${lib.optionalString stripToolchainRefs ''
                remove-references-to -t "${buildTc.go}" "$out/bin/${b.name}"
                remove-references-to -t "${nixpmPkg}" "$out/bin/${b.name}"
              ''}
            ''
          ) allBinEntries;
        in
        pkgs.stdenvNoCC.mkDerivation {
          inherit pname version src;
          meta =
            (lib.optionalAttrs (builtins.length allBinEntries == 1) {
              mainProgram = (builtins.head allBinEntries).name;
            })
            // meta;
          dontConfigure = true;
          dontFixup = (buildSystem != targetSystem) || (stripToolchainRefs && !cgoEnabled);

          nativeBuildInputs =
            [
              buildTc.go
              nixpmPkg
            ]
            ++ lib.optional stripToolchainRefs pkgs.removeReferencesTo
            ++ lib.optional (cgoEnabled && !builtins.isString cc) ccPkg
            ++ nativeBuildInputs;

          buildInputs = lib.optionals cgoEnabled nativeDeps ++ buildInputs;

          buildPhase = ''
            runHook preBuild
            export HOME="$TMPDIR/home"
            export GOCACHE="$TMPDIR/go-build"
            export GOPATH="$TMPDIR/gopath"
            export GOPROXY=off
            export GOWORK=off
            export GOTELEMETRY=off
            export CGO_ENABLED=${if cgoEnabled then "1" else "0"}
            export GOOS="${targetPlat.goos}"
            export GOARCH="${targetPlat.goarch}"
            mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/bin"
            ${preBuild}
            ${compileAllScript}
            ${postBuild}
            runHook postBuild
          '';

          installPhase = ''
            runHook preInstall
            ${lib.concatMapStringsSep "\n" (b: ''test -x "$out/bin/${b.name}"'') allBinEntries}
            ${postInstall}
            runHook postInstall
          '';
        };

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
          nativeBuildInputs ? [ ],
          buildInputs ? [ ],
          env ? { },
          preCheck ? "",
          postCheck ? "",
        }:
        let
          needCgo = cgoEnabled || race;
          importCfg = if cgoEnabled then depsImportcfg else depsImportcfgNocgo;
          vendorTree = if vendor != null then vendor else defaultVendor;
          tagsStr =
            if builtins.isList tags then
              lib.concatStringsSep "," tags
            else
              tags;
          ccPkg =
            if cc != null then
              cc
            else if buildSystem == targetSystem then
              defaultGoCC
            else
              pkgs.stdenv.cc;
          ccBin =
            if builtins.isString cc then
              cc
            else
              "${ccPkg}/bin/cc";
          extLdFlagList =
            (lib.concatMap (d: [
              "-L${d}"
              "-Wl,-rpath,${d}"
            ]) nativeLibDirs)
            ++ (map (l: "-l${l}") nativeLibs)
            ++ extraExtLdFlags;
          extLdFlagsStr = lib.concatStringsSep " " extLdFlagList;
          pkgArgs = lib.concatMapStringsSep " " lib.escapeShellArg packages;
        in
        pkgs.stdenvNoCC.mkDerivation (
          {
            inherit name src;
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
                ${pkgArgs}
              ${postCheck}
              echo "passed" > "$out"
            '';
          }
          // env
        );
    in
    {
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
        buildApplication
        mkTestCheck
        ;
      inherit (targetPlat) goos goarch;
      lockfile = lock;
      vendor = defaultVendor;
    };
in
{
  inherit mkEnv;
}
