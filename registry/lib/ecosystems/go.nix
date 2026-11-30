# Minimal Go Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO `go get`, ZERO `GOPROXY`, ZERO `go.sum`, ZERO `go mod download`.
# - Pre-builds a single cached Go standard-library archive set (`stdlibCache`)
#   once per Go toolchain version and caches it in the shared Nix binary cache.
# - Compiles every Go library directly into a pre-compiled `.a` package archive
#   via `go tool compile -importcfg` so downstream projects NEVER recompile
#   dependencies — they compile only their own `.go` files and link directly
#   against pre-compiled `/nix/store/.../lib/pkg.a` archives!
{ pkgs }:

let
  inherit (pkgs) lib go jq;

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

      ${go}/bin/go list -export -f '{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}' std > "$TMPDIR/std.list"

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

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (keeps library Nix closures ~50 KiB!)
  pkgToolchainMeta = {
    compiler = "go";
    version = go.version;
    abi = "${pkgs.go.GOOS}/${pkgs.go.GOARCH}";
  };

  toolchainInfo = pkgToolchainMeta // {
    goPath = "${go}/bin/go";
    stdlibCache = "${stdlibCache}";
  };

  buildPackage =
    {
      pname,
      version,
      ecosystem,
      src,
      resolvedDeps,
      transitiveDeps,
      allNativeDeps,
      config,
      meta,
    }:
    let
      importPath = config.importPath or "nixpm.dev/${pname}";
      packageName = config.packageName or (builtins.replaceStrings [ "-" ] [ "" ] pname);
      srcDir = config.srcDir or ".";
      bins = config.bins or [ ];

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
        printf 'packagefile %s=%s/lib/pkg.a\n' "${p.passthru.nixpm.importPath}" "${p}" >> "$TMPDIR/compile.importcfg"
      '') transitiveDeps;

      buildBinsScript = lib.concatMapStringsSep "\n" (b: ''
        mkdir -p "$out/bin" "$TMPDIR/bin_${b.name}"
        cp "$TMPDIR/compile.importcfg" "$TMPDIR/bin_${b.name}.importcfg"
        chmod u+w "$TMPDIR/bin_${b.name}.importcfg"
        printf 'packagefile %s=%s/lib/pkg.a\n' "${importPath}" "$out" >> "$TMPDIR/bin_${b.name}.importcfg"
        mapfile -t bin_files < <(find "${b.dir}" -maxdepth 1 -name '*.go' ! -name '*_test.go' | sort)
        if [ "''${#bin_files[@]}" -eq 0 ]; then
          echo "nixpm-go: no .go files found in ${b.dir} for bin ${b.name}" >&2
          exit 1
        fi
        ${go}/bin/go tool compile \
          -p main \
          -complete \
          -pack \
          -importcfg "$TMPDIR/bin_${b.name}.importcfg" \
          -o "$TMPDIR/bin_${b.name}/main.a" \
          "''${bin_files[@]}"
        ${go}/bin/go tool link \
          -importcfg "$TMPDIR/bin_${b.name}.importcfg" \
          -o "$out/bin/${b.name}" \
          "$TMPDIR/bin_${b.name}/main.a"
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
    pkgs.stdenvNoCC.mkDerivation {
      pname = "nixpm-go-${pname}";
      inherit version src;

      nativeBuildInputs = [ go jq ];
      dontConfigure = true;

      buildPhase = ''
        runHook preBuild

        export HOME="$TMPDIR/home"
        export GOCACHE="$TMPDIR/gocache"
        export GOPATH="$TMPDIR/gopath"
        export GOPROXY=off
        export CGO_ENABLED=0
        mkdir -p "$HOME" "$GOCACHE" "$GOPATH"

        cp "${stdlibCache}/stdlib.importcfg" "$TMPDIR/compile.importcfg"
        chmod u+w "$TMPDIR/compile.importcfg"
        ${depImportCfgLines}

        mapfile -t go_files < <(find "${srcDir}" -maxdepth 1 -name '*.go' ! -name '*_test.go' | sort)
        if [ "''${#go_files[@]}" -eq 0 ]; then
          echo "nixpm-go: no .go source files found in ${srcDir}" >&2
          exit 1
        fi

        mkdir -p "$TMPDIR/built"
        ${go}/bin/go tool compile \
          -p "${importPath}" \
          -complete \
          -pack \
          -importcfg "$TMPDIR/compile.importcfg" \
          -o "$TMPDIR/built/pkg.a" \
          "''${go_files[@]}"

        runHook postBuild
      '';

      installPhase = ''
        runHook preInstall

        mkdir -p "$out/lib" "$out/src" "$out/include"
        cp "$TMPDIR/built/pkg.a" "$out/lib/pkg.a"

        # Copy canonical sources for IDE (gopls) / offline vendor mirror / debugging
        cp -r "${srcDir}"/. "$out/src/"

        # Build any declared CLI executables
        ${buildBinsScript}

        # Emit Universal Package ABI v1 manifest ($out/nixpm-pkg.json)
        jq -n \
          --arg schema "nixpm.pkg/v1" \
          --arg id "go/${pname}@${version}" \
          --arg ecosystem "go" \
          --arg name "${pname}" \
          --arg version "${version}" \
          --arg storePath "$out" \
          --argjson toolchain '${builtins.toJSON pkgToolchainMeta}' \
          --arg libArchive "lib/pkg.a" \
          --argjson binaries '${binsManifestJson}' \
          --arg importPath "${importPath}" \
          --arg packageName "${packageName}" \
          --argjson deps '${depsMetaJson}' \
          --argjson transitiveClosure '${transitivePathsJson}' \
          --argjson nativeDeps '${nativeDepsJson}' \
          --arg description "${meta.description or ""}" \
          --arg license "${meta.license or ""}" \
          '{
            schema: $schema,
            id: $id,
            ecosystem: $ecosystem,
            name: $name,
            version: $version,
            storePath: $storePath,
            toolchain: $toolchain,
            artifacts: {
              lib: $libArchive,
              entry: $libArchive,
              binaries: $binaries
            },
            ecosystemMeta: {
              importPath: $importPath,
              packageName: $packageName
            },
            deps: $deps,
            transitiveClosure: $transitiveClosure,
            nativeDeps: $nativeDeps,
            meta: {
              description: $description,
              license: $license
            }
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
        binaries = map (b: b.name) bins;
        description = meta.description or "";
        license = meta.license or "";
      };

      meta = meta;
    };
in
{
  inherit buildPackage toolchainInfo stdlibCache;
}
