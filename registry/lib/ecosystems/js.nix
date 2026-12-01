# Minimal JavaScript / TypeScript Ecosystem Builder (nixpm.pkg/v1)
#
# - ZERO npm, yarn, or pnpm.
# - Compiles TypeScript (when config.typescript = true) inside the Nix sandbox
#   using the pinned `pkgs.typescript` compiler.
# - Enforces strict dependency isolation by symlinking ONLY direct dependencies
#   into `$out/lib/node_modules/<alias> -> <dep>/lib`. Because Node.js resolves
#   imports relative to realpath by default, diamond dependencies coexist cleanly
#   and phantom dependencies are impossible.
{ pkgs }:

let
  inherit (pkgs) lib nodejs typescript jq;

  # Pure ABI metadata embedded in $out/nixpm-pkg.json (NO build-time compiler store paths,
  # keeping library runtime closures tiny — kilobytes instead of hundreds of megabytes!)
  pkgToolchainMeta = {
    compiler = "nodejs";
    version = nodejs.version;
    typescriptVersion = typescript.version;
    abi = pkgs.stdenv.hostPlatform.system;
  };

  toolchainInfo = pkgToolchainMeta // {
    nodePath = "${nodejs}/bin/node";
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
          sourceMap = true;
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
      outputs = [ "out" "source" ];

      nativeBuildInputs = [ jq ] ++ lib.optional isTypeScript typescript;

      dontConfigure = true;
      dontPatchShebangs = true;

      buildPhase = ''
        runHook preBuild

        link_deps() {
          mkdir -p "$1"
          ${linkDepsScript}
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
              link_deps "$PWD/node_modules"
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

        mkdir -p "$out/lib" "$out/include" "$source"

        # Canonical sources in separate `$source` output (opt-in via `nixpm install --with-src`)
        cp -r _src/. "$source/"

        # Pre-compiled runnable JS + .d.ts artifacts
        cp -r build_lib/. "$out/lib/"

        # Generate minimal package.json ONLY when upstream package did not ship one
        if [ ! -f "$out/lib/package.json" ]; then
          printf '%s\n' ${lib.escapeShellArg generatedPkgJson} > "$out/lib/package.json"
        fi

        # Strict per-package dependency isolation inside /nix/store
        ${lib.optionalString (resolvedDeps != [ ]) ''
          link_deps "$out/lib/node_modules"
        ''}

        # Optional CLI binaries
        ${binInstallScript}

        # Emit Universal Package ABI v1 manifest ($out/nixpm-pkg.json)
        jq -n \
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
            ecosystemMeta: {
              packageName: $packageName,
              moduleType: $moduleType,
              typescript: $typescript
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
  inherit buildPackage toolchainInfo;
}
