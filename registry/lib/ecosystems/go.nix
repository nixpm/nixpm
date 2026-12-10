# Production Go Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO `go get`, ZERO `GOPROXY`, ZERO `go.sum`, ZERO `go mod download`.
# - Pre-builds a single cached Go standard-library archive set (`stdlibCache`)
#   once per Go toolchain version and caches it in the shared Nix binary cache.
# - Compiles multi-package Go modules (with full build tags, `.s` assembly via
#   `go tool asm`, and `//go:embed` via `-embedcfg`) directly into pre-compiled
#   `$out/lib/*.a` archives + `$out/lib/importcfg`!
{ pkgs, go ? pkgs.go }:

let
  inherit (pkgs) lib jq;

  # Built ONCE per Go compiler version and cached in the shared Nix binary cache.
  stdlibCache = pkgs.stdenvNoCC.mkDerivation {
    pname = "nixpm-go-stdlib-cache";
    version = go.version;
    dontUnpack = true;
    dontConfigure = true;

    buildPhase = ''
      export HOME="$TMPDIR/home"
      export GOCACHE="$TMPDIR/gocache"
      export GOPATH="$TMPDIR/gopath"
      export GOPROXY=off
      export CGO_ENABLED=0
      mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/pkg"

      ${go}/bin/go list -gcflags="all=-dwarf=false" -export -f '{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}' std > "$TMPDIR/std.list"

      : > "$out/stdlib.importcfg"
      while IFS='=' read -r imp path; do
        [ -z "$imp" ] && continue
        [ -z "$path" ] && continue
        [ ! -f "$path" ] && continue
        safe="$(printf '%s' "$imp" | sed 's|/|__|g')"
        cp "$path" "$out/pkg/$safe.a"
        printf 'packagefile %s=%s/pkg/%s.a\n' "$imp" "$out" "$safe" >> "$out/stdlib.importcfg"
      done < "$TMPDIR/std.list"
    '';

    installPhase = ''
      test -s "$out/stdlib.importcfg"
    '';
  };

  # Built ONCE per Go compiler version with CGO_ENABLED=1 for CGO-enabled packages & binaries.
  stdlibCacheCgo = pkgs.stdenv.mkDerivation {
    pname = "nixpm-go-stdlib-cache-cgo";
    version = go.version;
    dontUnpack = true;
    dontConfigure = true;
    dontStrip = true;

    buildPhase = ''
      export HOME="$TMPDIR/home"
      export GOCACHE="$TMPDIR/gocache"
      export GOPATH="$TMPDIR/gopath"
      export GOPROXY=off
      export GOWORK=off
      export CGO_ENABLED=1
      export CC="${pkgs.stdenv.cc}/bin/cc"
      mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/pkg"

      ${go}/bin/go list -tags netgo,osusergo -gcflags="all=-dwarf=false" -export -f '{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}' std > "$TMPDIR/std.list"

      : > "$out/stdlib.importcfg"
      while IFS='=' read -r imp path; do
        [ -z "$imp" ] && continue
        [ -z "$path" ] && continue
        [ ! -f "$path" ] && continue
        safe="$(printf '%s' "$imp" | sed 's|/|__|g')"
        cp "$path" "$out/pkg/$safe.a"
        printf 'packagefile %s=%s/pkg/%s.a\n' "$imp" "$out" "$safe" >> "$out/stdlib.importcfg"
      done < "$TMPDIR/std.list"
    '';

    installPhase = ''
      test -s "$out/stdlib.importcfg"
    '';
  };

  # Pure-stdlib Go multi-package compiler helper (built ONCE per Go version!)
  goCompileHelper = pkgs.stdenvNoCC.mkDerivation {
    pname = "nixpm-go-compile";
    version = go.version;
    dontUnpack = true;
    dontConfigure = true;
    nativeBuildInputs = [ pkgs.removeReferencesTo ];

    buildPhase = ''
      export HOME="$TMPDIR/home"
      export GOCACHE="$TMPDIR/gocache"
      export GOPATH="$TMPDIR/gopath"
      export GOPROXY=off
      export CGO_ENABLED=0
      mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/bin"
      cp ${./go-compile.go} "$TMPDIR/go-compile.go"
      ${go}/bin/go build -trimpath -ldflags="-s -w" -o "$out/bin/nixpm-go-compile" "$TMPDIR/go-compile.go"
      remove-references-to -t "${go}" "$out/bin/nixpm-go-compile"
    '';

    installPhase = ''
      test -x "$out/bin/nixpm-go-compile"
    '';
  };

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (keeps library Nix closures tiny!)
  pkgToolchainMeta = {
    compiler = "go";
    version = go.version;
    abi = "${go.GOOS}/${go.GOARCH}";
  };

  toolchainInfo = pkgToolchainMeta // {
    goPath = "${go}/bin/go";
    stdlibCache = "${stdlibCache}";
    stdlibCacheCgo = "${stdlibCacheCgo}";
    goCompilePath = "${goCompileHelper}/bin/nixpm-go-compile";
    goCCPath = "${pkgs.stdenv.cc}/bin/cc";
  };

  # Sanitize Go module path for Nix derivation pname (slashes/plus not allowed in store names)
  sanitizeDrvName =
    s:
    builtins.replaceStrings [ "/" "+" ":" "@" "#" ] [ "-" "-" "-" "-" "-" ] s;

  buildPackage =
    {
      pname,
      version,
      ecosystem,
      src,
      resolvedDeps,
      transitiveDeps,
      resolvedBuildDeps ? [ ],
      transitiveBuildDeps ? [ ],
      allNativeDeps,
      config,
      meta,
    }:
    let
      hasDotHost = lib.hasInfix "." (builtins.head (lib.splitString "/" pname));
      importPath =
        config.importPath or (if hasDotHost then pname else "nixpm.dev/${pname}");
      packageName =
        config.packageName or (builtins.replaceStrings [ "-" "." ] [ "" "" ] (lib.last (lib.splitString "/" pname)));
      srcDir = config.srcDir or ".";
      srcSubdir = config.srcSubdir or "";
      onlyPkgs = config.pkgs or [ ];
      skipPkgs = config.skip or [ ];
      allowIncomplete = config.allowIncomplete or false;
      sourceOnly = config.sourceOnly or false;
      bins = config.bins or [ ];
      useCgo = config.cgo or false;
      directNativeLibs = config.nativeLibs or [ ];
      allNativeLibs = lib.unique (
        directNativeLibs
        ++ lib.concatMap (p: p.passthru.nixpm.nativeLibs or [ ]) transitiveDeps
      );
      nativeLibDirs = map (n: "${lib.getLib n}/lib") allNativeDeps;
      nativeIncDirs = map (n: "${lib.getDev n}/include") allNativeDeps;
      cgoCFlags = lib.concatMapStringsSep " " (d: "-I${d}") nativeIncDirs;
      cgoLdFlags =
        lib.concatMapStringsSep " " (d: "-L${d} -Wl,-rpath,${d}") nativeLibDirs
        + lib.optionalString (allNativeLibs != [ ]) (" " + lib.concatMapStringsSep " " (l: "-l${l}") allNativeLibs);
      publishedAtInt = meta.publishedAt or 0;
      deprecatedMsg = meta.deprecated or "";
      insecureList = meta.insecure or [ ];

      safePname = sanitizeDrvName pname;
      safeVersion = sanitizeDrvName version;

      depsMetaJson = builtins.toJSON (
        map (d: {
          name = d.name;
          id = "go/${d.name}@${d.pkg.version}";
          storePath = "${d.pkg}";
          alias = d.pkg.passthru.nixpm.importPath;
        }) resolvedDeps
      );

      transitivePathsJson = builtins.toJSON (map (p: "${p}") transitiveDeps);
      nativeDepsJson = builtins.toJSON (
        map (n: {
          name = n.pname or n.name;
          storePath = "${lib.getLib n}";
        }) allNativeDeps
      );

      depImportCfgLines = lib.concatMapStringsSep "\n" (p: ''
        if [ -f "${p}/lib/importcfg" ]; then
          cat "${p}/lib/importcfg" >> "$TMPDIR/compile.importcfg"
        elif [ -f "${p}/lib/pkg.a" ]; then
          printf 'packagefile %s=%s/lib/pkg.a\n' "${p.passthru.nixpm.importPath}" "${p}" >> "$TMPDIR/compile.importcfg"
        fi
      '') transitiveDeps;

      pkgsFlag = lib.optionalString (onlyPkgs != [ ]) ''-pkgs "${lib.concatStringsSep "," onlyPkgs}"'';
      skipFlag = lib.optionalString (skipPkgs != [ ]) ''-skip "${lib.concatStringsSep "," skipPkgs}"'';
      allowIncompleteFlag = "-allow-incomplete=${if allowIncomplete then "true" else "false"}";

      goMinorVersion =
        let
          parts = lib.splitString "." go.version;
        in
        if builtins.length parts >= 2 then
          "${builtins.elemAt parts 0}.${builtins.elemAt parts 1}"
        else
          go.version;

      cgoVendorScript = lib.concatMapStringsSep "\n" (p:
        let
          pImp = p.passthru.nixpm.importPath;
          pVer = if lib.hasPrefix "v" p.version then p.version else "v${p.version}";
        in
        ''
          if [ ! -e "$WORK_SRC/vendor/${pImp}" ]; then
            mkdir -p "$(dirname "$WORK_SRC/vendor/${pImp}")"
            ln -s "${p.source}" "$WORK_SRC/vendor/${pImp}"
          fi
          printf '# %s %s\n## explicit; go %s\n' "${pImp}" "${pVer}" "${goMinorVersion}" >> "$WORK_SRC/vendor/modules.txt"
          if [ -f "${p}/lib/importcfg" ]; then
            sed -n 's/^packagefile \([^=]*\)=.*/\1/p' "${p}/lib/importcfg" | sort -u >> "$WORK_SRC/vendor/modules.txt"
          else
            printf '%s\n' "${pImp}" >> "$WORK_SRC/vendor/modules.txt"
          fi
          printf '\t%s %s\n' "${pImp}" "${pVer}" >> "$TMPDIR/cgo_requires.txt"
        ''
      ) transitiveDeps;

      cgoListTargets =
        if onlyPkgs != [ ] then
          lib.concatMapStringsSep " " (p: if p == "." then "." else "./${p}") onlyPkgs
        else
          "./...";

      buildBinsScript = lib.concatMapStringsSep "\n" (b: ''
        mkdir -p "$out/bin"
        cp "$TMPDIR/compile.importcfg" "$TMPDIR/bin_${b.name}.importcfg"
        chmod u+w "$TMPDIR/bin_${b.name}.importcfg"
        cat "$out/lib/importcfg" >> "$TMPDIR/bin_${b.name}.importcfg"
        ${goCompileHelper}/bin/nixpm-go-compile \
          -go "${go}/bin/go" \
          -module "${importPath}" \
          -src "$WORK_SRC" \
          -out-lib "$TMPDIR/bin_work_${b.name}" \
          -importcfg "$TMPDIR/bin_${b.name}.importcfg" \
          -link-main "${b.dir}" \
          -link-out "$out/bin/${b.name}"
        remove-references-to -t "${go}" "$out/bin/${b.name}"
      '') bins;

      binsManifestJson = builtins.toJSON (
        builtins.listToAttrs (
          map (b: {
            name = b.name;
            value = "bin/${b.name}";
          }) bins
        )
      );
    in
    pkgs.stdenvNoCC.mkDerivation ({
      pname = "nixpm-go-${safePname}";
      version = safeVersion;
      inherit src;
      outputs = [ "out" "pkgdef" "source" ];

      nativeBuildInputs =
        [ go jq goCompileHelper ]
        ++ lib.optional (bins != [ ]) pkgs.removeReferencesTo
        ++ lib.optional useCgo pkgs.stdenv.cc;
      dontConfigure = true;

      # Do not run default unpack on read-only store dirs when srcSubdir exists
      unpackPhase = ''
        runHook preUnpack
        mkdir -p work_src
        if [ -n "${srcSubdir}" ] && [ -d "${src}/${srcSubdir}" ]; then
          cp -r "${src}/${srcSubdir}"/. work_src/
        elif [ -d "${src}/${srcDir}" ]; then
          cp -r "${src}/${srcDir}"/. work_src/
        else
          cp -r "${src}"/. work_src/
        fi
        chmod -R u+w work_src
        export WORK_SRC="$PWD/work_src"
        runHook postUnpack
      '';

      buildPhase = ''
        runHook preBuild

        export HOME="$TMPDIR/home"
        export GOCACHE="$TMPDIR/gocache"
        export GOPATH="$TMPDIR/gopath"
        export GOPROXY=off
        export CGO_ENABLED=${if useCgo then "1" else "0"}
        ${lib.optionalString useCgo ''
          export CC="${pkgs.stdenv.cc}/bin/cc"
          export CGO_CFLAGS="${cgoCFlags} ''${CGO_CFLAGS:-}"
          export CGO_LDFLAGS="${cgoLdFlags} ''${CGO_LDFLAGS:-}"
        ''}
        mkdir -p "$HOME" "$GOCACHE" "$GOPATH" "$out/lib" "$pkgdef/lib"

        cp "${stdlibCache}/stdlib.importcfg" "$TMPDIR/compile.importcfg"
        chmod u+w "$TMPDIR/compile.importcfg"
        ${depImportCfgLines}

        ${
          if sourceOnly then
            ''
              : > "$out/lib/importcfg"
              : > "$pkgdef/lib/importcfg"
            ''
          else if useCgo then
            ''
              # CGO-enabled Go module: assemble offline vendor from transitive deps' $source
              # and run `go list -export` with CGO_ENABLED=1 to produce pre-compiled .a archives!
              # Snapshot clean $source BEFORE synthesizing temporary vendor/ & go.mod.
              mkdir -p "$source"
              cp -r "$WORK_SRC"/. "$source/"
              (
                cd "$WORK_SRC"
                export GOWORK=off
                MOD_FLAG=""
                ${lib.optionalString (transitiveDeps != [ ]) ''
                  rm -rf "$WORK_SRC/vendor"
                  mkdir -p "$WORK_SRC/vendor"
                  : > "$WORK_SRC/vendor/modules.txt"
                  : > "$TMPDIR/cgo_requires.txt"
                  ${cgoVendorScript}
                  {
                    printf 'module %s\n\ngo %s\n\nrequire (\n' "${importPath}" "${goMinorVersion}"
                    cat "$TMPDIR/cgo_requires.txt"
                    printf ')\n'
                  } > "$WORK_SRC/go.mod"
                  rm -f "$WORK_SRC/go.sum"
                  MOD_FLAG="-mod=vendor"
                ''}
                if [ ! -f "$WORK_SRC/go.mod" ]; then
                  printf 'module %s\n\ngo %s\n' "${importPath}" "${goMinorVersion}" > "$WORK_SRC/go.mod"
                fi
                ${go}/bin/go list $MOD_FLAG -tags netgo,osusergo -gcflags="all=-dwarf=false" -export -f '{{if and .Export (ne .Name "main")}}{{.ImportPath}}={{.Export}}{{end}}' ${cgoListTargets} > "$TMPDIR/cgo.list"
                : > "$out/lib/importcfg"
                : > "$pkgdef/lib/importcfg"
                while IFS='=' read -r imp path; do
                  [ -z "$imp" ] && continue
                  [ -z "$path" ] && continue
                  [ ! -f "$path" ] && continue
                  safe="$(printf '%s' "$imp" | sed 's|/|__|g; s|\.|_d_|g; s|:|_c_|g')"
                  if [ "$(head -c 7 "$path" 2>/dev/null || true)" = "!<arch>" ]; then
                    unp="$TMPDIR/unp_$safe"
                    rm -rf "$unp"
                    mkdir -p "$unp"
                    (
                      cd "$unp"
                      ar x "$path"
                      if [ -f __.PKGDEF ]; then
                        members="__.PKGDEF"
                        [ -f _go_.o ] && members="$members _go_.o"
                        for f in *; do
                          case "$f" in
                            __.PKGDEF|_go_.o) ;;
                            *) members="$members $f" ;;
                          esac
                        done
                        ${go}/bin/go tool pack c "$out/lib/$safe.a" $members
                        ${go}/bin/go tool pack c "$pkgdef/lib/$safe.a" __.PKGDEF
                      else
                        cp "$path" "$out/lib/$safe.a"
                        cp "$path" "$pkgdef/lib/$safe.a"
                      fi
                    )
                    rm -rf "$unp"
                  else
                    cp "$path" "$out/lib/$safe.a"
                    cp "$path" "$pkgdef/lib/$safe.a"
                  fi
                  printf 'packagefile %s=%s/lib/%s.a\n' "$imp" "$out" "$safe" >> "$out/lib/importcfg"
                  printf 'packagefile %s=%s/lib/%s.a\n' "$imp" "$pkgdef" "$safe" >> "$pkgdef/lib/importcfg"
                done < "$TMPDIR/cgo.list"
                test -s "$out/lib/importcfg"
              )
            ''
          else
            ''
              ${goCompileHelper}/bin/nixpm-go-compile \
                -go "${go}/bin/go" \
                -module "${importPath}" \
                -src "$WORK_SRC" \
                -out-lib "$out/lib" \
                -out-pkgdef "$pkgdef/lib" \
                -importcfg "$TMPDIR/compile.importcfg" \
                ${allowIncompleteFlag} \
                ${pkgsFlag} \
                ${skipFlag}
            ''
        }

        runHook postBuild
      '';

      installPhase = ''
        runHook preInstall

        # Copy canonical sources into separate `$source` output (opt-in via `nixpm install --with-src`)
        if [ ! -d "$source" ]; then
          mkdir -p "$source"
          cp -r "$WORK_SRC"/. "$source/"
        fi

        # Build any declared CLI executables
        ${buildBinsScript}

        # Emit compact Universal Package ABI v1 manifest ($out/nixpm-pkg.json)
        jq -c -n \
          --arg schema "nixpm.pkg/v1" \
          --arg id "go/${pname}@${version}" \
          --arg ecosystem "go" \
          --arg name "${pname}" \
          --arg version "${version}" \
          --arg storePath "$out" \
          --argjson toolchain '${builtins.toJSON pkgToolchainMeta}' \
          --arg libImportCfg "lib/importcfg" \
          --argjson binaries '${binsManifestJson}' \
          --arg importPath "${importPath}" \
          --arg packageName "${packageName}" \
          --argjson cgo ${if useCgo then "true" else "false"} \
          --argjson nativeLibDirs '${builtins.toJSON nativeLibDirs}' \
          --argjson nativeLibs '${builtins.toJSON allNativeLibs}' \
          --argjson deps '${depsMetaJson}' \
          --argjson transitiveClosure '${transitivePathsJson}' \
          --argjson nativeDeps '${nativeDepsJson}' \
          --arg description ${lib.escapeShellArg (meta.description or "")} \
          --arg license ${lib.escapeShellArg (meta.license or "")} \
          --argjson publishedAt ${toString publishedAtInt} \
          --arg deprecated ${lib.escapeShellArg deprecatedMsg} \
          --argjson insecure ${lib.escapeShellArg (builtins.toJSON insecureList)} \
          '{
            schema: $schema,
            id: $id,
            ecosystem: $ecosystem,
            name: $name,
            version: $version,
            storePath: $storePath,
            toolchain: $toolchain,
            artifacts: {
              lib: $libImportCfg,
              entry: $libImportCfg,
              binaries: $binaries
            },
            ecosystemMeta: {
              importPath: $importPath,
              packageName: $packageName,
              cgo: $cgo,
              nativeLibDirs: $nativeLibDirs,
              nativeLibs: $nativeLibs
            },
            deps: $deps,
            transitiveClosure: $transitiveClosure,
            nativeDeps: $nativeDeps,
            meta: ({
              description: $description,
              license: $license
            }
            + (if $publishedAt > 0 then { publishedAt: $publishedAt } else {} end)
            + (if $deprecated != "" then { deprecated: $deprecated } else {} end)
            + (if ($insecure | length) > 0 then { insecure: $insecure } else {} end))
          }' > "$out/nixpm-pkg.json"

        runHook postInstall
      '';

      passthru.nixpm = {
        inherit
          ecosystem
          version
          transitiveDeps
          importPath
          packageName
          stdlibCache
          ;
        name = pname;
        defaultAlias = importPath;
        nativeDeps = allNativeDeps;
        nativeLibs = allNativeLibs;
        binaries = map (b: b.name) bins;
        description = meta.description or "";
        license = meta.license or "";
        publishedAt = publishedAtInt;
        deprecated = deprecatedMsg;
        insecure = insecureList;
      };

      meta = meta;
    } // lib.optionalAttrs useCgo {
      dontStrip = true;
    });
in
{
  inherit buildPackage toolchainInfo stdlibCache stdlibCacheCgo goCompileHelper;
}
