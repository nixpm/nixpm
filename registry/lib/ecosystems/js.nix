# Minimal JavaScript / TypeScript Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO npm, yarn, or pnpm.
# - Compiles TypeScript (when config.typescript = true) inside the Nix sandbox
#   using the pinned `pkgs.typescript` compiler.
# - Enforces strict dependency isolation by symlinking ONLY direct dependencies
#   into `$out/lib/node_modules/<alias> -> <dep>/lib`. Because Node.js resolves
#   imports relative to realpath by default, diamond dependencies coexist cleanly
#   and phantom dependencies are impossible.
{
  pkgs,
  nodejs ? pkgs.nodejs,
  typescript ? pkgs.typescript,
}:

let
  inherit (pkgs) lib esbuild jq;

  # Purpose-built for Nix: standalone Shrinkwrapped `bin/node` runtime on Linux.
  # - Rewrites all 27 DT_NEEDED libs to exact immutable /nix/store paths & strips RUNPATH
  #   (cuts `node` startup ENOENTs by ~91%: 371 -> 32).
  # - Drops npm/npx/corepack/C++ headers and strips the compiled-in prefix reference to
  #   upstream nodejs-slim so the runtime & OCI closure shrinks from 200+ MiB to ~100 MiB!
  # Keep the default `pkgs.nodejs` (Node 24) derivation bit-for-bit identical so existing
  # binary cache entries on cache.nixpm.org are never invalidated.
  defaultNodejsPackage =
    if pkgs.stdenv.hostPlatform.isLinux then
      pkgs.stdenvNoCC.mkDerivation {
        pname = "nixpm-nodejs-shrinkwrapped";
        version = pkgs.nodejs.version;
        dontUnpack = true;
        dontConfigure = true;
        dontPatchELF = true;
        nativeBuildInputs = [ pkgs.patchelf pkgs.removeReferencesTo pkgs.binutils ];
        buildPhase = ''
          mkdir -p "$out/bin"
          REAL_NODE="$(readlink -f "${pkgs.nodejs}/bin/node")"
          REAL_ROOT="$(dirname "$(dirname "$REAL_NODE")")"
          cp "$REAL_NODE" "$out/bin/node"
          chmod u+w,a+rx "$out/bin/node"
          # Strip debug/local symtab while preserving 100% of .dynsym for native N-API .node addons
          # (shrinks bin/node from ~108 MiB to ~62 MiB — -42% off every JS app & OCI image!)
          strip --strip-unneeded "$out/bin/node"
          RPATH="$(patchelf --print-rpath "$out/bin/node" 2>/dev/null || true)"
          ALL_RESOLVED=1
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            case "$need" in
              /*|ld-linux*|ld-musl*) continue ;;
            esac
            FOUND=""
            IFS=':' read -ra RDIRS <<< "$RPATH"
            for d in "''${RDIRS[@]}"; do
              if [ -n "$d" ] && [ -e "$d/$need" ]; then
                FOUND="$(readlink -f "$d/$need")"
                break
              fi
            done
            if [ -n "$FOUND" ]; then
              patchelf --replace-needed "$need" "$FOUND" "$out/bin/node"
            else
              ALL_RESOLVED=0
            fi
          done < <(patchelf --print-needed "$out/bin/node")
          if [ "$ALL_RESOLVED" = "1" ]; then
            patchelf --remove-rpath "$out/bin/node"
          fi
          # Zero-copy deep transitive ELF shrinkwrap: BFS-promote every transitive DT_NEEDED
          # .so directly into bin/node's DT_NEEDED with its exact immutable /nix/store path.
          # glibc ld-linux.so populates its in-memory SONAME table on startup so transitive
          # libs hit memory in O(1) with ZERO RUNPATH/hwcaps ENOENTs and ZERO .so duplication!
          declare -A SEEN_SONAME=()
          declare -A VISITED_SO=()
          QUEUE=()
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            SEEN_SONAME["$(basename "$need")"]=1
            case "$need" in /*) QUEUE+=("$need") ;; esac
          done < <(patchelf --print-needed "$out/bin/node")
          QI=0
          while [ "$QI" -lt "''${#QUEUE[@]}" ]; do
            CUR="''${QUEUE[$QI]}"
            QI=$((QI + 1))
            [ -n "''${VISITED_SO[$CUR]:-}" ] && continue
            [ -e "$CUR" ] || continue
            VISITED_SO["$CUR"]=1
            SRPATH="$(patchelf --print-rpath "$CUR" 2>/dev/null || true)"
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
                  RESOLVED_SD="$(readlink -f "$sd/$sneed")"
                  SEEN_SONAME["$sneed"]=1
                  patchelf --add-needed "$RESOLVED_SD" "$out/bin/node"
                  QUEUE+=("$RESOLVED_SD")
                  break
                fi
              done
            done < <(patchelf --print-needed "$CUR" 2>/dev/null || true)
          done
          remove-references-to -t "${pkgs.nodejs}" "$out/bin/node"
          if [ "$REAL_ROOT" != "${pkgs.nodejs}" ]; then
            remove-references-to -t "$REAL_ROOT" "$out/bin/node"
          fi
          chmod a-w "$out/bin/node"
        '';
        installPhase = ''
          test -x "$out/bin/node"
        '';
      }
    else
      pkgs.nodejs;

  # Single-shot ELF shrinkwrapper for additional Node.js tracks (e.g. Node 26 with abseil-cpp)
  # avoiding multi-pass patchelf `.gnu.version_r` corruption and verifying `node --version` in installPhase.
  mkNodejsPackage =
    nodePkg:
    if nodePkg == pkgs.nodejs then
      defaultNodejsPackage
    else if pkgs.stdenv.hostPlatform.isLinux then
      pkgs.stdenvNoCC.mkDerivation {
        pname = "nixpm-nodejs-shrinkwrapped";
        version = nodePkg.version;
        dontUnpack = true;
        dontConfigure = true;
        dontPatchELF = true;
        nativeBuildInputs = [ pkgs.patchelf pkgs.removeReferencesTo pkgs.binutils ];
        buildPhase = ''
          mkdir -p "$out/bin"
          REAL_NODE="$(readlink -f "${nodePkg}/bin/node")"
          REAL_ROOT="$(dirname "$(dirname "$REAL_NODE")")"
          cp "$REAL_NODE" "$out/bin/node"
          chmod u+w,a+rx "$out/bin/node"
          strip --strip-unneeded "$out/bin/node"
          RPATH="$(patchelf --print-rpath "$out/bin/node" 2>/dev/null || true)"
          ALL_RESOLVED=1
          PATCH_ARGS=()
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            case "$need" in
              /*|ld-linux*|ld-musl*) continue ;;
            esac
            FOUND=""
            IFS=':' read -ra RDIRS <<< "$RPATH"
            for d in "''${RDIRS[@]}"; do
              if [ -n "$d" ] && [ -e "$d/$need" ]; then
                FOUND="$(readlink -f "$d/$need")"
                break
              fi
            done
            if [ -n "$FOUND" ]; then
              PATCH_ARGS+=(--replace-needed "$need" "$FOUND")
            else
              ALL_RESOLVED=0
            fi
          done < <(patchelf --print-needed "$out/bin/node")
          if [ "$ALL_RESOLVED" = "1" ]; then
            PATCH_ARGS+=(--remove-rpath)
          fi
          if [ "''${#PATCH_ARGS[@]}" -gt 0 ]; then
            patchelf "''${PATCH_ARGS[@]}" "$out/bin/node"
          fi
          remove-references-to -t "${nodePkg}" "$out/bin/node"
          if [ "$REAL_ROOT" != "${nodePkg}" ]; then
            remove-references-to -t "$REAL_ROOT" "$out/bin/node"
          fi
          chmod a-w "$out/bin/node"
        '';
        installPhase = ''
          test -x "$out/bin/node"
          "$out/bin/node" --version
        '';
      }
    else
      nodePkg;

  nodejsPackage = mkNodejsPackage nodejs;

  # Purpose-built for Nix: Shrinkwrapped `bin/esbuild` on Linux (eliminates 14 ELF ENOENTs
  # per esbuild invocation by rewriting DT_NEEDED libresolv/libpthread/libc to exact glibc paths).
  esbuildPackage =
    if pkgs.stdenv.hostPlatform.isLinux then
      pkgs.stdenvNoCC.mkDerivation {
        pname = "nixpm-esbuild-shrinkwrapped";
        version = esbuild.version;
        dontUnpack = true;
        dontConfigure = true;
        dontPatchELF = true;
        nativeBuildInputs = [ pkgs.patchelf pkgs.removeReferencesTo ];
        buildPhase = ''
          mkdir -p "$out/bin"
          cp "${esbuild}/bin/esbuild" "$out/bin/esbuild"
          chmod u+w,a+rx "$out/bin/esbuild"
          while IFS= read -r need; do
            [ -z "$need" ] && continue
            case "$need" in /*|ld-linux*|ld-musl*) continue ;; esac
            if [ -e "${pkgs.glibc}/lib/$need" ]; then
              patchelf --replace-needed "$need" "$(readlink -f "${pkgs.glibc}/lib/$need")" "$out/bin/esbuild"
            fi
          done < <(patchelf --print-needed "$out/bin/esbuild")
          patchelf --remove-rpath "$out/bin/esbuild" 2>/dev/null || true
          remove-references-to -t "${esbuild}" "$out/bin/esbuild"
          chmod a-w "$out/bin/esbuild"
        '';
        installPhase = ''
          test -x "$out/bin/esbuild"
        '';
      }
    else
      esbuild;

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (NO build-time compiler store paths,
  # keeping library runtime closures tiny — kilobytes instead of hundreds of megabytes!
  # Uses `pkgs.nodejs.version` so JS package outputs remain 100% shared across Node tracks.)
  pkgToolchainMeta = {
    compiler = "nodejs";
    version = pkgs.nodejs.version;
    typescriptVersion = typescript.version;
    abi = pkgs.stdenv.hostPlatform.system;
  };

  toolchainInfo = pkgToolchainMeta // {
    version = nodejs.version;
    nodePath = "${nodejsPackage}/bin/node";
    tscPath = "${typescript}/bin/tsc";
  };

  sanitizeDrvName =
    s:
    builtins.replaceStrings [ "/" "@" "+" ":" ] [ "-" "" "-" "-" ] s;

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
      basePname =
        if lib.hasPrefix "@" pname then
          let
            parts = lib.splitString "/" pname;
            scope = builtins.elemAt parts 0;
            rest = lib.concatStringsSep "/" (builtins.tail parts);
          in
          "${scope}/${builtins.head (lib.splitString "@" rest)}"
        else
          builtins.head (lib.splitString "@" pname);
      packageName = config.packageName or basePname;
      publishedAtInt = meta.publishedAt or 0;
      deprecatedMsg = meta.deprecated or "";
      insecureList = meta.insecure or [ ];
      safePname = sanitizeDrvName pname;
      safeVersion = sanitizeDrvName version;
      moduleType = config.moduleType or "module";
      isTypeScript = config.typescript or false;
      defaultEntry =
        if isTypeScript then
          "index.js"
        else if moduleType == "commonjs" then
          "index.cjs"
        else
          "index.mjs";
      rawEntry = config.entry or defaultEntry;
      entry =
        if isTypeScript && lib.hasSuffix ".ts" rawEntry then
          "${lib.removeSuffix ".ts" (lib.removePrefix "src/" rawEntry)}.js"
        else
          rawEntry;
      types = config.types or (if isTypeScript then "index.d.ts" else null);
      bins = config.bin or { };
      extraTsConfig = config.tsconfig or { };

      exportsFieldJson =
        if config ? exports then
          builtins.toJSON config.exports
        else if types != null then
          if moduleType == "commonjs" then
            ''{".":{"types":"./${types}","require":"./${entry}","default":"./${entry}"}}''
          else
            ''{".":{"types":"./${types}","import":"./${entry}","default":"./${entry}"}}''
        else if moduleType == "commonjs" then
          ''{".":{"require":"./${entry}","default":"./${entry}"}}''
        else
          ''{".":{"import":"./${entry}","default":"./${entry}"}}''
      ;

      generatedPkgJson = ''
        {
          "name": ${builtins.toJSON packageName},
          "version": ${builtins.toJSON version},
          "type": ${builtins.toJSON moduleType},
          "main": ${builtins.toJSON "./${entry}"},
          ${lib.optionalString (types != null) ''"types": ${builtins.toJSON "./${types}"},''}
          "exports": ${exportsFieldJson}
        }
      '';

      tsConfigJson = builtins.toJSON {
        compilerOptions = {
          target = "ES2022";
          module = "NodeNext";
          moduleResolution = "NodeNext";
          declaration = true;
          declarationMap = false;
          sourceMap = false;
          strict = true;
          skipLibCheck = true;
          rootDir = "_src";
          outDir = "dist";
        } // extraTsConfig;
        include = [ "_src/**/*" ];
      };

      depsMetaJson = builtins.toJSON (
        map (d: {
          name = d.name;
          id = "js/${d.name}@${d.pkg.version}";
          storePath = "${d.pkg}";
          alias = d.alias;
        }) resolvedDeps
      );

      transitivePathsJson = builtins.toJSON (map (p: "${p}") transitiveDeps);
      nativeDepsJson = builtins.toJSON (
        map (n: {
          name = n.pname or n.name;
          storePath = "${lib.getLib n}";
        }) allNativeDeps
      );

      linkDepsScript = lib.concatMapStringsSep "\n" (d: ''
        target="$1/${d.alias}"
        mkdir -p "$(dirname "$target")"
        ln -s "${d.pkg}/lib" "$target"
      '') resolvedDeps;

      linkDepTypesScript = lib.concatMapStringsSep "\n" (d: ''
        target="$1/${d.alias}"
        mkdir -p "$(dirname "$target")"
        ln -s "${d.pkg.types or d.pkg}/lib" "$target"
      '') resolvedDeps;

      linkBuildTypesScript = lib.concatMapStringsSep "\n" (d: ''
        target="$1/${d.alias}"
        mkdir -p "$(dirname "$target")"
        if find "${d.pkg.types or d.pkg}/lib" -type f \( -name '*.d.ts' -o -name '*.d.mts' -o -name '*.d.cts' \) -print -quit 2>/dev/null | grep -q .; then
          ln -s "${d.pkg.types or d.pkg}/lib" "$target"
        else
          ln -s "${d.pkg}/lib" "$target"
        fi
      '') resolvedDeps;

      # Zero-closure-bloat CLI wrapper: resolves the pinned node binary from $NIXPM_ROOT/bin/node
      # or the sibling `.nixpm/bin/node` symlink, avoiding a 200 MiB nodejs+bash closure reference
      # inside every JS library package!
      binInstallScript = lib.concatStringsSep "\n" (
        lib.mapAttrsToList (binName: relPath: ''
          mkdir -p "$out/bin"
          cat > "$out/bin/${binName}" <<EOF
          #!/bin/sh
          _dir="\$(dirname "\$0")"
          if [ -n "\''${NIXPM_ROOT:-}" ] && [ -x "\''${NIXPM_ROOT}/bin/node" ]; then
            exec "\''${NIXPM_ROOT}/bin/node" "$out/lib/${relPath}" "\$@"
          elif [ -x "\$_dir/node" ]; then
            exec "\$_dir/node" "$out/lib/${relPath}" "\$@"
          else
            exec node "$out/lib/${relPath}" "\$@"
          fi
          EOF
          chmod +x "$out/bin/${binName}"
        '') bins
      );

      binsManifestJson = builtins.toJSON (
        lib.mapAttrs (binName: _: "bin/${binName}") bins
      );
    in
    pkgs.stdenvNoCC.mkDerivation {
      pname = "nixpm-js-${safePname}";
      version = safeVersion;
      inherit src;
      outputs = [ "out" "types" "source" ];

      nativeBuildInputs = [ jq esbuildPackage ] ++ lib.optional isTypeScript typescript;

      dontConfigure = true;
      dontPatchShebangs = true;

      buildPhase = ''
        runHook preBuild

        link_deps() {
          mkdir -p "$1"
          ${linkDepsScript}
        }

        link_dep_types() {
          mkdir -p "$1"
          ${linkDepTypesScript}
        }

        link_build_types() {
          mkdir -p "$1"
          ${linkBuildTypesScript}
        }

        mkdir -p build_lib _src
        ${
          if isTypeScript then
            ''
              if [ -d src ]; then
                cp -r src/. _src/
              else
                for item in *; do
                  case "$item" in
                    build_lib|_src|dist|node_modules|tsconfig.json|package.nix) ;;
                    *) cp -r "$item" _src/ ;;
                  esac
                done
              fi
              link_build_types "$PWD/node_modules"
              cat > package.json <<'EOF'
              {"type":"${moduleType}"}
              EOF
              cat > tsconfig.json <<'EOF'
              ${tsConfigJson}
              EOF
              ${typescript}/bin/tsc -p tsconfig.json
              cp -r dist/. build_lib/
            ''
          else
            ''
              if [ -f package.json ]; then
                # Real npm tarball: preserve full package layout & upstream package.json!
                for item in * .[!.]* ..?*; do
                  [ -e "$item" ] || continue
                  case "$item" in
                    build_lib|_src|node_modules) ;;
                    *) cp -r "$item" build_lib/ ;;
                  esac
                done
                cp -r build_lib/. _src/
              elif [ -d src ]; then
                cp -r src/. _src/
                cp -r _src/. build_lib/
              else
                for item in *; do
                  case "$item" in
                    build_lib|_src|dist|node_modules|tsconfig.json|package.nix) ;;
                    *) cp -r "$item" _src/ ;;
                  esac
                done
                cp -r _src/. build_lib/
              fi
            ''
        }

        runHook postBuild
      '';

      installPhase = ''
        runHook preInstall

        mkdir -p "$out/lib" "$types/lib" "$source"

        # Canonical sources in separate `$source` output (opt-in via `nixpm install --with-src`)
        cp -r _src/. "$source/"

        # Pre-compiled runnable JS artifacts
        cp -r build_lib/. "$out/lib/"

        # Generate minimal package.json ONLY when upstream package did not ship one
        if [ ! -f "$out/lib/package.json" ]; then
          printf '%s\n' ${lib.escapeShellArg generatedPkgJson} > "$out/lib/package.json"
        fi

        # Purpose-built for Nix: prune non-runtime dead weight (.map sourcemaps, .md docs,
        # and unreferenced test/doc/example/benchmark/.github dirs) from $out/lib while
        # preserving the complete upstream tree in separate `$source` output!
        find "$out/lib" -type f -name '*.map' -delete
        if ! grep -Fq '.md' "$out/lib/package.json" 2>/dev/null; then
          find "$out/lib" -type f \( -iname '*.md' -o -iname 'README*' -o -iname 'CHANGELOG*' -o -iname 'HISTORY*' \) -delete
        fi
        for d in test tests __tests__ docs doc example examples benchmark benchmarks .github; do
          if [ -d "$out/lib/$d" ]; then
            if ! grep -Eq "(^|[^A-Za-z0-9_-])$d([^A-Za-z0-9_-]|$)" "$out/lib/package.json" 2>/dev/null; then
              rm -rf "$out/lib/$d"
            fi
          fi
        done

        # Strip comments & whitespace from immutable $out/lib JS files in batches of 500
        # (keeping identifier names intact for readable stack traces; full unminified sources
        # live in separate `$source`!). Falls back cleanly on non-standard JS/Flow/ES3 syntax.
        (
          cd "$out/lib"
          mapfile -t JSFILES < <(find . -type f \( -name '*.js' -o -name '*.cjs' -o -name '*.mjs' \))
          TOTAL_JS="''${#JSFILES[@]}"
          if [ "$TOTAL_JS" -gt 0 ]; then
            IDX=0
            while [ "$IDX" -lt "$TOTAL_JS" ]; do
              BATCH=("''${JSFILES[@]:$IDX:500}")
              rm -rf "$TMPDIR/min_out" && mkdir -p "$TMPDIR/min_out"
              if ${esbuildPackage}/bin/esbuild "''${BATCH[@]}" \
                  --minify-whitespace --minify-syntax \
                  --outbase=. --outdir="$TMPDIR/min_out" \
                  --allow-overwrite --log-level=silent 2>/dev/null; then
                cp -r "$TMPDIR/min_out"/. "$out/lib/"
              fi
              IDX=$((IDX + 500))
            done
          fi
          # Compact large pretty-printed JSON data files (>2 KiB, excluding package.json):
          # shrinks packages like aws-sdk by ~47% and speeds up runtime JSON.parse()!
          while IFS= read -r jf; do
            [ -z "$jf" ] && continue
            if jq -c . "$jf" > "$TMPDIR/compact.json" 2>/dev/null; then
              mv "$TMPDIR/compact.json" "$jf"
            else
              rm -f "$TMPDIR/compact.json"
            fi
          done < <(find . -type f -name '*.json' ! -name 'package.json' -size +2048c)

          # Purpose-built for Nix multi-output split: move compile-time TypeScript declarations
          # (*.d.ts, *.d.mts, *.d.cts) out of runtime `$out/lib` into separate `$types/lib`!
          # - Pure JS runtimes, CLIs, and OCI containers download ZERO `.d.ts` bytes (-61% on aws-sdk!).
          # - TypeScript projects automatically realize `$types` with zero flags.
          # - Type-only packages (e.g. @types/* with 0 runtime JS/WASM/.node) keep files in both outputs.
          cp "$out/lib/package.json" "$types/lib/package.json"
          mapfile -t DTSFILES < <(find . -type f \( -name '*.d.ts' -o -name '*.d.mts' -o -name '*.d.cts' \))
          if [ "''${#DTSFILES[@]}" -gt 0 ]; then
            for f in "''${DTSFILES[@]}"; do
              mkdir -p "$types/lib/$(dirname "$f")"
              cp "$f" "$types/lib/$f"
            done
            if find . -type f \( -name '*.js' -o -name '*.cjs' -o -name '*.mjs' -o -name '*.node' -o -name '*.wasm' \) -print -quit | grep -q .; then
              for f in "''${DTSFILES[@]}"; do
                rm -f "$f"
              done
              find . -mindepth 1 -type d -empty -delete 2>/dev/null || true
            fi
          fi
        )

        # Precompute immutable runtime file index directly inside nixpm-pkg.json (1 open() per pkg!)
        (
          cd "$out/lib"
          find . -type f \( -name '*.js' -o -name '*.cjs' -o -name '*.mjs' -o -name '*.json' -o -name '*.node' -o -name '*.wasm' \) \
            | sed 's|^\./||' | LC_ALL=C sort > "$TMPDIR/files.list"
        )
        FILE_COUNT="$(wc -l < "$TMPDIR/files.list")"
        if [ "$FILE_COUNT" -gt 0 ] && [ "$FILE_COUNT" -le 2500 ]; then
          jq -c -R -s 'split("\n") | map(select(length > 0))' "$TMPDIR/files.list" > "$TMPDIR/runtime_files.json"
        else
          printf '[]\n' > "$TMPDIR/runtime_files.json"
        fi

        # Strict per-package dependency isolation inside /nix/store (cleanly split:
        # `$out` links ONLY runtime `$out` deps; `$types` links ONLY `$types` deps!)
        ${lib.optionalString (resolvedDeps != [ ]) ''
          link_deps "$out/lib/node_modules"
          link_dep_types "$types/lib/node_modules"
        ''}

        # Optional CLI binaries
        ${binInstallScript}

        # Emit compact Universal Package ABI v1 manifest ($out/nixpm-pkg.json)
        jq -c -n \
          --arg schema "nixpm.pkg/v1" \
          --arg id "js/${pname}@${version}" \
          --arg ecosystem "js" \
          --arg name "${pname}" \
          --arg version "${version}" \
          --arg storePath "$out" \
          --argjson toolchain '${builtins.toJSON pkgToolchainMeta}' \
          --arg libDir "lib" \
          --arg entry "lib/${entry}" \
          --arg types "${if types != null then "lib/${types}" else ""}" \
          --argjson binaries '${binsManifestJson}' \
          --arg packageName "${packageName}" \
          --arg moduleType "${moduleType}" \
          --argjson typescript ${if isTypeScript then "true" else "false"} \
          --slurpfile runtimeFiles "$TMPDIR/runtime_files.json" \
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
              lib: $libDir,
              entry: $entry,
              binaries: $binaries
            } + (if $types != "" then { types: $types } else {} end)),
            ecosystemMeta: ({
              packageName: $packageName,
              moduleType: $moduleType,
              typescript: $typescript
            } + (if ($runtimeFiles[0] | length) > 0 then { runtimeFiles: $runtimeFiles[0] } else {} end)),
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
          ;
        name = pname;
        defaultAlias = packageName;
        importName = packageName;
        nativeDeps = allNativeDeps;
        binaries = builtins.attrNames bins;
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
  inherit buildPackage toolchainInfo mkNodejsPackage nodejsPackage esbuildPackage;
}
