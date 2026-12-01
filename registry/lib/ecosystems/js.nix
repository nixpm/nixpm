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
      allNativeDeps,
      config,
      meta,
    }:
    let
      packageName = config.packageName or pname;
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
      entry = config.entry or defaultEntry;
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

      binInstallScript = lib.concatStringsSep "\n" (
        lib.mapAttrsToList (binName: relPath: ''
          mkdir -p "$out/bin"
          cat > "$out/bin/${binName}" <<EOF
          #!${pkgs.runtimeShell}
          exec "${nodejs}/bin/node" "$out/lib/${relPath}" "\$@"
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

      nativeBuildInputs = [ jq ] ++ lib.optional isTypeScript typescript;

      dontConfigure = true;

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

        mkdir -p "$out/lib" "$out/src" "$out/include"

        # Canonical sources (for IDE navigation & debugging)
        cp -r _src/. "$out/src/"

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
          ;
        name = pname;
        defaultAlias = packageName;
        importName = packageName;
        nativeDeps = allNativeDeps;
        binaries = builtins.attrNames bins;
        description = meta.description or "";
        license = meta.license or "";
      };

      meta = meta;
    };
in
{
  inherit buildPackage toolchainInfo;
}
