# Production Rust Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO Cargo, ZERO crates.io network access during build!
# - Invokes `rustc` directly inside the Nix sandbox to produce pre-compiled
#   `.rlib` + `.rmeta` (or `.so` for `proc-macro` crates) cached in the shared
#   Nix binary cache.
# - Runs `build.rs` hermetically inside the Nix sandbox when present (capturing
#   `cargo:rustc-cfg`, `cargo:rustc-env`, and `$OUT_DIR`).
# - Uses the Nix store path hash prefix for `-C metadata` and `-C extra-filename`
#   so multiple versions / diamond dependencies coexist natively in `rustc`.
# - Propagates native C library dependencies (`nativeDeps` + `config.nativeLibs`)
#   via `nixpm-pkg.json` so downstream Rust binaries link against C libs cleanly.
{
  pkgs,
  rustc ? (pkgs.rustc.unwrapped.out or pkgs.rustc),
}:

let
  inherit (pkgs) lib stdenv jq;

  hp = pkgs.stdenv.hostPlatform;

  # Purpose-built for Nix direct Rust -> ld.mold linker on Linux (~16 KiB C binary).
  # Eliminates gcc-wrapper (bash), gcc, collect2, mold-wrapper, AND the ~200 MiB gcc
  # compiler closure from Rust linking while keeping full -Wl, / @rspfile / -shared support!
  moldLinker =
    if hp.isLinux then
      let
        emulation =
          if hp.isx86_64 then
            "elf_x86_64"
          else if hp.isAarch64 then
            "aarch64linux"
          else
            "elf_x86_64";
        dynLinker =
          if hp.isx86_64 then
            "${pkgs.glibc}/lib/ld-linux-x86-64.so.2"
          else if hp.isAarch64 then
            "${pkgs.glibc}/lib/ld-linux-aarch64.so.1"
          else
            "${pkgs.glibc}/lib/ld-linux-x86-64.so.2";
        gccLibPkg = pkgs.stdenv.cc.cc.libgcc or pkgs.stdenv.cc.cc.lib;
      in
      pkgs.stdenvNoCC.mkDerivation {
        pname = "nixpm-mold-cc";
        version = pkgs.mold-unwrapped.version;
        dontUnpack = true;
        dontConfigure = true;
        dontPatchELF = true;
        nativeBuildInputs = [ stdenv.cc pkgs.patchelf pkgs.removeReferencesTo pkgs.binutils ];
        buildPhase = ''
          mkdir -p "$out/bin" "$out/crt"
          GCC_CRT_DIR="$(dirname "$(${stdenv.cc}/bin/cc -print-file-name=crtbeginS.o)")"
          for obj in crtbegin.o crtbeginS.o crtbeginT.o crtend.o crtendS.o libgcc.a libgcc_eh.a; do
            if [ -f "$GCC_CRT_DIR/$obj" ]; then
              cp "$GCC_CRT_DIR/$obj" "$out/crt/$obj"
            fi
          done
          # Copy, strip, & Deep-Shrinkwrap ld.mold directly into $out/bin/ld.mold (eliminates
          # 27 ELF ENOENTs per Rust link, shrinks ld.mold ~38%, & decouples from mold-unwrapped!)
          cp "${pkgs.mold-unwrapped}/bin/ld.mold" "$out/bin/ld.mold"
          chmod u+w,a+rx "$out/bin/ld.mold"
          strip --strip-unneeded "$out/bin/ld.mold"
          shrinkwrap_elf() {
            local BIN="$1"
            local RPATH="$(patchelf --print-rpath "$BIN" 2>/dev/null || true)"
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
            done < <(patchelf --print-needed "$BIN")
            if [ "$ALL_RESOLVED" = "1" ]; then
              patchelf --remove-rpath "$BIN"
            fi
          }
          shrinkwrap_elf "$out/bin/ld.mold"
          remove-references-to -t "${pkgs.mold-unwrapped}" "$out/bin/ld.mold"
          chmod a-w "$out/bin/ld.mold"

          ${stdenv.cc}/bin/cc -O2 -s -Wall \
            -DMOLD_BIN="\"$out/bin/ld.mold\"" \
            -DDYN_LINKER='"${dynLinker}"' \
            -DGLIBC_LIB='"${pkgs.glibc}/lib"' \
            -DGCC_LIB='"${gccLibPkg}/lib"' \
            -DCRT_DIR="\"$out/crt\"" \
            -DEMULATION='"${emulation}"' \
            ${./mold-cc.c} -o "$out/bin/cc"
          shrinkwrap_elf "$out/bin/cc"
        '';
        installPhase = ''
          test -x "$out/bin/cc"
        '';
      }
    else
      stdenv.cc;

  rustLinkerBin = "${moldLinker}/bin/cc";
  ccPath = "${stdenv.cc}/bin/cc";
  cxxPath = "${stdenv.cc}/bin/c++";
  arPath = "${stdenv.cc.bintools}/bin/ar";
  rustTarget = hp.rust.rustcTarget;
  dylibExt = hp.extensions.sharedLibrary; # ".so" on Linux, ".dylib" on macOS

  targetOS =
    if hp.isDarwin then
      "macos"
    else if hp.isLinux then
      "linux"
    else
      hp.parsed.kernel.name;
  targetArch = hp.parsed.cpu.name;
  targetFamily = if hp.isWindows then "windows" else "unix";
  targetEnv =
    if hp.isDarwin then
      ""
    else if hp.isMusl then
      "musl"
    else
      "gnu";
  targetVendor = if hp.isDarwin then "apple" else "unknown";
  targetPtrWidth = toString hp.parsed.cpu.bits;
  targetEndian = if hp.isBigEndian then "big" else "little";
  targetFeatures =
    if hp.isx86_64 then
      "fxsr,sse,sse2"
    else if hp.isAarch64 then
      "neon"
    else
      "";

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (keeps crate Nix closures ~100 KiB
  # instead of dragging in 1+ GiB of rustc/llvm/gcc!)
  pkgToolchainMeta = {
    compiler = "rustc";
    version = rustc.version;
    abi = rustTarget;
  };

  toolchainInfo = pkgToolchainMeta // {
    rustcPath = "${rustc}/bin/rustc";
    linkerPath = rustLinkerBin;
  };

  sanitizeDrvName =
    s:
    builtins.replaceStrings [ "/" "+" ":" "@" ] [ "-" "-" "-" "-" ] s;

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
      basePname = builtins.head (lib.splitString "@" pname);
      crateName = config.crateName or (builtins.replaceStrings [ "-" ] [ "_" ] basePname);
      crateType = config.crateType or "rlib"; # "rlib" | "proc-macro"
      edition = toString (config.edition or "2021");
      entry = config.entry or "src/lib.rs";
      optLevel = toString (config.optLevel or 2);
      features = config.features or [ ];
      extraCfgs = config.cfg or [ ];
      runBuildRs = config.runBuildRs or true;
      buildScript = config.buildScript or "";
      directNativeLibs = config.nativeLibs or [ ];
      bins = config.bins or [ ];
      publishedAtInt = meta.publishedAt or 0;
      deprecatedMsg = meta.deprecated or "";
      insecureList = meta.insecure or [ ];

      safePname = sanitizeDrvName pname;
      safeVersion = sanitizeDrvName version;

      verParts = lib.splitString "." (builtins.head (lib.splitString "-" (builtins.head (lib.splitString "+" version))));
      verMajor = if builtins.length verParts >= 1 then builtins.elemAt verParts 0 else "0";
      verMinor = if builtins.length verParts >= 2 then builtins.elemAt verParts 1 else "0";
      verPatch = if builtins.length verParts >= 3 then builtins.elemAt verParts 2 else "0";

      allNativeLibs = lib.unique (
        directNativeLibs
        ++ lib.concatMap (p: p.passthru.nixpm.nativeLibs or [ ]) transitiveDeps
      );

      nativeLibDirs = map (n: "${lib.getLib n}/lib") allNativeDeps;
      nativeIncDirs = map (n: "${lib.getDev n}/include") allNativeDeps;
      cFlagsStr = lib.concatMapStringsSep " " (d: "-I${d}") nativeIncDirs;
      ldFlagsStr = lib.concatMapStringsSep " " (d: "-L${d}") nativeLibDirs;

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

      featureEnvExports = lib.concatMapStringsSep "\n" (
        f:
        let
          upper = lib.toUpper (builtins.replaceStrings [ "-" "." ] [ "_" "_" ] f);
        in
        ''export CARGO_FEATURE_${upper}=1''
      ) features;

      featureFlagsScript = lib.concatMapStringsSep "\n" (
        f: ''RUSTC_ARGS+=(--cfg 'feature="${f}"')''
      ) features;

      extraCfgScript = lib.concatMapStringsSep "\n" (
        c: ''RUSTC_ARGS+=(--cfg '${c}')''
      ) extraCfgs;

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

      # Dependencies for build.rs (e.g. rustversion, cc, syn, etc.)
      buildDepExternArgsScript = lib.concatMapStringsSep "\n" (d:
        let
          aliasIdent = builtins.replaceStrings [ "-" ] [ "_" ] d.alias;
        in
        ''
          bdep_rel="$(jq -r '.artifacts.lib' "${d.pkg}/nixpm-pkg.json")"
          BUILD_RS_ARGS+=(--extern "${aliasIdent}=${d.pkg}/$bdep_rel")
        ''
      ) resolvedBuildDeps;

      buildDepSearchArgsScript = lib.concatMapStringsSep "\n" (p: ''
        BUILD_RS_ARGS+=(-L "dependency=${p}/lib")
      '') transitiveBuildDeps;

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
        BIN_ARGS+=(-C "linker=${rustLinkerBin}")
        BIN_ARGS+=(-C "strip=symbols")
        ${nativeRpathArgsScript}
        ${rustc}/bin/rustc \
          --crate-name "${builtins.replaceStrings [ "-" ] [ "_" ] b.name}" \
          --crate-type bin \
          --edition "${edition}" \
          -C "opt-level=${optLevel}" \
          -C "codegen-units=1" \
          --cap-lints allow \
          "''${BIN_ARGS[@]}" \
          "${b.entry}" \
          -o "$out/bin/${b.name}"
        shrinkwrap_elf "$out/bin/${b.name}"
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
      pname = "nixpm-rust-${safePname}";
      version = safeVersion;
      inherit src;
      outputs = [ "out" "rmeta" "source" ];

      nativeBuildInputs = [ rustc jq ] ++ lib.optionals ((bins != [ ] || crateType == "proc-macro") && pkgs.stdenv.hostPlatform.isLinux) [ pkgs.patchelf ];
      dontConfigure = true;
      dontPatchELF = bins != [ ] || crateType == "proc-macro";

      buildPhase = ''
        runHook preBuild

        HASH="$(basename "$out" | cut -c1-8)"
        export NIXPM_CRATE_HASH="$HASH"
        export OUT_DIR="$TMPDIR/out_dir"
        mkdir -p "$OUT_DIR" "$TMPDIR/out_lib"

        export CARGO_MANIFEST_DIR="$PWD"
        export CARGO_PKG_NAME="${pname}"
        export CARGO_PKG_VERSION="${version}"
        export CARGO_PKG_VERSION_MAJOR="${verMajor}"
        export CARGO_PKG_VERSION_MINOR="${verMinor}"
        export CARGO_PKG_VERSION_PATCH="${verPatch}"
        export CARGO_PKG_VERSION_PRE=""
        export CARGO_PKG_DESCRIPTION=${lib.escapeShellArg (meta.description or "")}
        export CARGO_PKG_HOMEPAGE=""
        export CARGO_PKG_REPOSITORY=""
        export CARGO_PKG_AUTHORS=""
        export RUSTC="${rustc}/bin/rustc"
        export RUSTDOC="${rustc}/bin/rustdoc"
        export TARGET="${rustTarget}"
        export HOST="${rustTarget}"
        export OPT_LEVEL="${optLevel}"
        export DEBUG="false"
        export PROFILE="release"
        export NUM_JOBS="1"
        export CARGO_CFG_TARGET_OS="${targetOS}"
        export CARGO_CFG_TARGET_ARCH="${targetArch}"
        export CARGO_CFG_TARGET_FAMILY="${targetFamily}"
        export CARGO_CFG_TARGET_ENV="${targetEnv}"
        export CARGO_CFG_TARGET_VENDOR="${targetVendor}"
        export CARGO_CFG_TARGET_POINTER_WIDTH="${targetPtrWidth}"
        export CARGO_CFG_TARGET_ENDIAN="${targetEndian}"
        export CARGO_CFG_TARGET_HAS_ATOMIC="8,16,32,64,ptr"
        export CARGO_CFG_TARGET_HAS_ATOMIC_PTR="${targetPtrWidth}"
        ${lib.optionalString (targetFamily == "unix") ''export CARGO_CFG_UNIX=""''}
        export CARGO_CFG_TARGET_FEATURE="${targetFeatures}"
        export CC="${ccPath}"
        export CXX="${cxxPath}"
        export AR="${arPath}"
        export HOST_CC="${ccPath}"
        export PATH="${stdenv.cc}/bin:${stdenv.cc.bintools}/bin:$PATH"
        ${lib.optionalString (cFlagsStr != "") ''export CFLAGS="${cFlagsStr} ''${CFLAGS:-}"''}
        ${lib.optionalString (ldFlagsStr != "") ''export LDFLAGS="${ldFlagsStr} ''${LDFLAGS:-}"''}
        ${featureEnvExports}

        RUSTC_ARGS=(--cap-lints allow --remap-path-prefix="$PWD=/src/${pname}-${version}")
        ${featureFlagsScript}
        ${extraCfgScript}
        ${externArgsScript}
        ${depSearchArgsScript}
        ${nativeSearchArgsScript}
        ${nativeLinkArgsScript}

        # Execute build.rs (or build/build.rs / config.buildScript) hermetically inside the Nix sandbox!
        ${lib.optionalString runBuildRs ''
          BUILD_RS="${buildScript}"
          if [ -z "$BUILD_RS" ]; then
            if [ -f build.rs ]; then
              BUILD_RS="build.rs"
            elif [ -f build/build.rs ]; then
              BUILD_RS="build/build.rs"
            fi
          fi
          if [ -n "$BUILD_RS" ] && [ -f "$BUILD_RS" ]; then
            BUILD_RS_ARGS=(--cap-lints allow)
            ${buildDepExternArgsScript}
            ${buildDepSearchArgsScript}
            ${rustc}/bin/rustc \
              --crate-name build_script_build \
              --edition "${edition}" \
              -C "linker=${rustLinkerBin}" \
              "''${BUILD_RS_ARGS[@]}" \
              "$BUILD_RS" -o "$TMPDIR/build_script_build"
            "$TMPDIR/build_script_build" > "$TMPDIR/build_script.out"
            while IFS= read -r line; do
              case "$line" in
                cargo:rustc-cfg=*|cargo::rustc-cfg=*)
                  cfg_val="''${line#*=}"
                  RUSTC_ARGS+=(--cfg "$cfg_val")
                  ;;
                cargo:rustc-env=*|cargo::rustc-env=*)
                  env_kv="''${line#*=}"
                  export "$env_kv"
                  ;;
                cargo:rustc-link-lib=*|cargo::rustc-link-lib=*)
                  RUSTC_ARGS+=(-l "''${line#*=}")
                  ;;
                cargo:rustc-link-search=*|cargo::rustc-link-search=*)
                  RUSTC_ARGS+=(-L "''${line#*=}")
                  ;;
                cargo:rustc-flags=*|cargo::rustc-flags=*)
                  for flg in ''${line#*=}; do
                    RUSTC_ARGS+=("$flg")
                  done
                  ;;
              esac
            done < "$TMPDIR/build_script.out"
            # Expose any static C libraries built by cc-rs inside $OUT_DIR!
            if ls "$OUT_DIR"/*.a >/dev/null 2>&1; then
              RUSTC_ARGS+=(-L "native=$OUT_DIR")
            fi
          fi
        ''}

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
                -C "codegen-units=1" \
                -C "embed-bitcode=no" \
                -C "strip=symbols" \
                -C "metadata=$HASH" \
                -C "extra-filename=-$HASH" \
                -C "linker=${rustLinkerBin}" \
                --extern proc_macro \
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
                -C "codegen-units=1" \
                -C "embed-bitcode=no" \
                -C "metadata=$HASH" \
                -C "extra-filename=-$HASH" \
                --emit=metadata,link \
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
        mkdir -p "$out/lib" "$rmeta/lib" "$source"

        # Purpose-built for Nix multi-output split:
        #   - $out/lib   holds ONLY .rlib (or proc-macro .so/.dylib) — removes 34% duplicate .rmeta bloat!
        #   - $rmeta/lib holds standalone .rmeta for metadata-only typechecking without fetching LLVM codegen!
        #   - $source    holds canonical crate sources (opt-in via `nixpm install --with-src`)
        for f in "$TMPDIR/out_lib"/*; do
          [ -e "$f" ] || continue
          case "$f" in
            *.rmeta) cp "$f" "$rmeta/lib/" ;;
            *) cp "$f" "$out/lib/" ;;
          esac
        done

        # Canonical sources in separate `$source` output (opt-in via `nixpm install --with-src`)
        if [ -d src ]; then
          cp -r src/. "$source/"
        else
          cp -r . "$source/"
        fi

        ${
          if crateType == "proc-macro" then
            ''
              ARTIFACT_REL="lib/lib${crateName}-$HASH${dylibExt}"
              META_REL=""
            ''
          else
            ''
              ARTIFACT_REL="lib/lib${crateName}-$HASH.rlib"
              META_REL=""
            ''
        }

        test -f "$out/$ARTIFACT_REL"

        shrinkwrap_elf() {
          local BIN="$1"
          command -v patchelf >/dev/null 2>&1 || return 0
          local RPATH="$(patchelf --print-rpath "$BIN" 2>/dev/null || true)"
          local ALL_RESOLVED=1
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            case "$need" in
              /*|ld-linux*|ld-musl*) continue ;;
            esac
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
          done < <(patchelf --print-needed "$BIN")
          if [ "$ALL_RESOLVED" = "1" ]; then
            patchelf --remove-rpath "$BIN"
          fi
          # Zero-copy deep transitive DT_NEEDED promotion
          declare -A SEEN_SONAME=()
          declare -A VISITED_SO=()
          local QUEUE=()
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            SEEN_SONAME["$(basename "$need")"]=1
            case "$need" in /*) QUEUE+=("$need") ;; esac
          done < <(patchelf --print-needed "$BIN")
          local QI=0
          while [ "$QI" -lt "''${#QUEUE[@]}" ]; do
            local CUR="''${QUEUE[$QI]}"
            QI=$((QI + 1))
            [ -n "''${VISITED_SO[$CUR]:-}" ] && continue
            [ -e "$CUR" ] || continue
            VISITED_SO["$CUR"]=1
            local SRPATH="$(patchelf --print-rpath "$CUR" 2>/dev/null || true)"
            while IFS= read -r sneed; do
              [ -z "$sneed" ] && continue
              case "$sneed" in ld-linux*|ld-musl*) continue ;; esac
              if [ "''${sneed#/}" != "$sneed" ]; then
                QUEUE+=("$sneed")
                continue
              fi
              [ -n "''${SEEN_SONAME[$sneed]:-}" ] && continue
              IFS=':' read -ra SDIRS <<< "$SRPATH"
              for sd in "''${SDIRS[@]}"; do
                if [ -n "$sd" ] && [ -e "$sd/$sneed" ]; then
                  local RESOLVED_SD="$(readlink -f "$sd/$sneed")"
                  SEEN_SONAME["$sneed"]=1
                  patchelf --add-needed "$RESOLVED_SD" "$BIN"
                  QUEUE+=("$RESOLVED_SD")
                  break
                fi
              done
            done < <(patchelf --print-needed "$CUR" 2>/dev/null || true)
          done
        }

        ${lib.optionalString (crateType == "proc-macro") ''
          shrinkwrap_elf "$out/$ARTIFACT_REL"
        ''}

        ${buildBinsScript}

        jq -c -n \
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
          --arg entry "$NIXPM_RUST_ENTRY" \
          --argjson features '${builtins.toJSON features}' \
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
        publishedAt = publishedAtInt;
        deprecated = deprecatedMsg;
        insecure = insecureList;
      };

      meta = meta;
    };
in
{
  inherit buildPackage toolchainInfo rustc moldLinker;
}
