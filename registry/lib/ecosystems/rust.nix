# Minimal Rust Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO Cargo, ZERO crates.io, ZERO build.rs host execution!
# - Invokes `rustc` directly inside the Nix sandbox to produce pre-compiled
#   `.rlib` + `.rmeta` (or `.so` for `proc-macro` crates) cached in the shared
#   Nix binary cache.
# - Uses the Nix store path hash prefix for `-C metadata` and `-C extra-filename`
#   so multiple versions / diamond dependencies coexist natively in `rustc`.
# - Propagates native C library dependencies (`nativeDeps` + `config.nativeLibs`)
#   via `nixpm-pkg.json` so downstream Rust binaries link against C libs cleanly.
{ pkgs }:

let
  inherit (pkgs) lib rustc stdenv jq;

  ccPath = "${stdenv.cc}/bin/cc";

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (keeps crate Nix closures ~100 KiB
  # instead of dragging in 1+ GiB of rustc/llvm/gcc!)
  pkgToolchainMeta = {
    compiler = "rustc";
    version = rustc.version;
    abi = pkgs.stdenv.hostPlatform.rust.rustcTarget;
  };

  toolchainInfo = pkgToolchainMeta // {
    rustcPath = "${rustc}/bin/rustc";
    linkerPath = ccPath;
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
      crateName = config.crateName or (builtins.replaceStrings [ "-" ] [ "_" ] pname);
      crateType = config.crateType or "rlib"; # "rlib" | "proc-macro"
      edition = config.edition or "2021";
      entry = config.entry or "src/lib.rs";
      optLevel = toString (config.optLevel or 2);
      features = config.features or [ ];
      directNativeLibs = config.nativeLibs or [ ];
      bins = config.bins or [ ];

      # Collect transitive native -l flags from transitive Rust deps
      allNativeLibs = lib.unique (
        directNativeLibs
        ++ lib.concatMap (p: p.passthru.nixpm.nativeLibs or [ ]) transitiveDeps
      );

      nativeLibDirs = map (n: "${lib.getLib n}/lib") allNativeDeps;

      depsMetaJson = builtins.toJSON (
        map (d: {
          name = d.name;
          id = "rust/${d.name}@${d.pkg.version}";
          storePath = "${d.pkg}";
          alias = builtins.replaceStrings [ "-" ] [ "_" ] d.alias;
        }) resolvedDeps
      );

      transitivePathsJson = builtins.toJSON (map (p: "${p}") transitiveDeps);
      nativeDepsJson = builtins.toJSON (
        map (n: {
          name = n.pname or n.name;
          storePath = "${lib.getLib n}";
          libDir = "${lib.getLib n}/lib";
        }) allNativeDeps
      );

      featureFlags = lib.concatMapStringsSep " " (f: ''--cfg 'feature="${f}"' '') features;

      # Read each direct dependency's compiled artifact from its universal nixpm-pkg.json!
      externArgsScript = lib.concatMapStringsSep "\n" (d:
        let
          aliasIdent = builtins.replaceStrings [ "-" ] [ "_" ] d.alias;
        in
        ''
          dep_rel="$(jq -r '.artifacts.lib' "${d.pkg}/nixpm-pkg.json")"
          RUSTC_ARGS+=(--extern "${aliasIdent}=${d.pkg}/$dep_rel")
        ''
      ) resolvedDeps;

      depSearchArgsScript = lib.concatMapStringsSep "\n" (p: ''
        RUSTC_ARGS+=(-L "dependency=${p}/lib")
      '') transitiveDeps;

      nativeSearchArgsScript = lib.concatMapStringsSep "\n" (dir: ''
        RUSTC_ARGS+=(-L "native=${dir}")
      '') nativeLibDirs;

      nativeLinkArgsScript = lib.concatMapStringsSep "\n" (l: ''
        RUSTC_ARGS+=(-l "${l}")
      '') allNativeLibs;

      nativeRpathArgsScript = lib.concatMapStringsSep "\n" (dir: ''
        BIN_ARGS+=(-C "link-arg=-Wl,-rpath,${dir}")
      '') nativeLibDirs;

      buildBinsScript = lib.concatMapStringsSep "\n" (b: ''
        mkdir -p "$out/bin"
        BIN_ARGS=("''${RUSTC_ARGS[@]}")
        BIN_ARGS+=(--extern "${crateName}=$out/$ARTIFACT_REL")
        BIN_ARGS+=(-L "dependency=$out/lib")
        BIN_ARGS+=(-C "linker=${ccPath}")
        ${nativeRpathArgsScript}
        ${rustc}/bin/rustc \
          --crate-name "${builtins.replaceStrings [ "-" ] [ "_" ] b.name}" \
          --crate-type bin \
          --edition "${edition}" \
          -C "opt-level=${optLevel}" \
          ${featureFlags} \
          "''${BIN_ARGS[@]}" \
          "${b.entry}" \
          -o "$out/bin/${b.name}"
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
      pname = "nixpm-rust-${pname}";
      inherit version src;

      nativeBuildInputs = [ rustc jq ];
      dontConfigure = true;

      buildPhase = ''
        runHook preBuild

        HASH="$(basename "$out" | cut -c1-8)"
        export NIXPM_CRATE_HASH="$HASH"

        RUSTC_ARGS=()
        ${externArgsScript}
        ${depSearchArgsScript}
        ${nativeSearchArgsScript}
        ${nativeLinkArgsScript}

        mkdir -p "$TMPDIR/out_lib"

        ENTRY="${entry}"
        if [ ! -f "$ENTRY" ] && [ -f "lib.rs" ]; then
          ENTRY="lib.rs"
        fi
        export NIXPM_RUST_ENTRY="$ENTRY"

        ${
          if crateType == "proc-macro" then
            ''
              ${rustc}/bin/rustc \
                --crate-name "${crateName}" \
                --crate-type proc-macro \
                --edition "${edition}" \
                -C "opt-level=${optLevel}" \
                -C "metadata=$HASH" \
                -C "extra-filename=-$HASH" \
                -C "linker=${ccPath}" \
                --extern proc_macro \
                ${featureFlags} \
                "''${RUSTC_ARGS[@]}" \
                --out-dir "$TMPDIR/out_lib" \
                "$ENTRY"
            ''
          else
            ''
              ${rustc}/bin/rustc \
                --crate-name "${crateName}" \
                --crate-type rlib \
                --edition "${edition}" \
                -C "opt-level=${optLevel}" \
                -C "metadata=$HASH" \
                -C "extra-filename=-$HASH" \
                --emit=metadata,link \
                ${featureFlags} \
                "''${RUSTC_ARGS[@]}" \
                --out-dir "$TMPDIR/out_lib" \
                "$ENTRY"
            ''
        }

        runHook postBuild
      '';

      installPhase = ''
        runHook preInstall

        HASH="$NIXPM_CRATE_HASH"
        mkdir -p "$out/lib" "$out/src" "$out/include"

        cp -r "$TMPDIR/out_lib"/. "$out/lib/"

        # Copy canonical sources for rust-analyzer (rust-project.json) & debugging
        if [ -d src ]; then
          cp -r src/. "$out/src/"
        else
          cp -r . "$out/src/"
        fi

        ${
          if crateType == "proc-macro" then
            ''
              ARTIFACT_REL="lib/lib${crateName}-$HASH.so"
              META_REL=""
            ''
          else
            ''
              ARTIFACT_REL="lib/lib${crateName}-$HASH.rlib"
              META_REL="lib/lib${crateName}-$HASH.rmeta"
            ''
        }

        test -f "$out/$ARTIFACT_REL"

        # Rebuild RUSTC_ARGS for optional bin targets
        RUSTC_ARGS=()
        ${externArgsScript}
        ${depSearchArgsScript}
        ${nativeSearchArgsScript}
        ${nativeLinkArgsScript}
        ${buildBinsScript}

        # Emit Universal Package ABI v1 manifest ($out/nixpm-pkg.json)
        jq -n \
          --arg schema "nixpm.pkg/v1" \
          --arg id "rust/${pname}@${version}" \
          --arg ecosystem "rust" \
          --arg name "${pname}" \
          --arg version "${version}" \
          --arg storePath "$out" \
          --argjson toolchain '${builtins.toJSON pkgToolchainMeta}' \
          --arg libFile "$ARTIFACT_REL" \
          --arg metaFile "$META_REL" \
          --argjson binaries '${binsManifestJson}' \
          --arg crateName "${crateName}" \
          --arg crateType "${crateType}" \
          --arg edition "${edition}" \
          --arg crateHash "$HASH" \
          --arg entry "${entry}" \
          --argjson features '${builtins.toJSON features}' \
          --argjson nativeLibDirs '${builtins.toJSON nativeLibDirs}' \
          --argjson nativeLibs '${builtins.toJSON allNativeLibs}' \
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
            artifacts: ({
              lib: $libFile,
              entry: $libFile,
              binaries: $binaries
            } + (if $metaFile != "" then { meta: $metaFile } else {} end)),
            ecosystemMeta: {
              crateName: $crateName,
              crateType: $crateType,
              edition: $edition,
              crateHash: $crateHash,
              sourceEntry: $entry,
              features: $features,
              nativeLibDirs: $nativeLibDirs,
              nativeLibs: $nativeLibs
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
          crateName
          crateType
          edition
          features
          ;
        name = pname;
        defaultAlias = crateName;
        nativeDeps = allNativeDeps;
        nativeLibs = allNativeLibs;
        binaries = map (b: b.name) bins;
        description = meta.description or "";
        license = meta.license or "";
      };

      meta = meta;
    };
in
{
  inherit buildPackage toolchainInfo;
}
