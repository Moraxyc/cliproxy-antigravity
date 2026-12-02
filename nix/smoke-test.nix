{
  lib,
  stdenv,
  cliproxy-antigravity,
  pluginPkg ? cliproxy-antigravity,
  name ? "${cliproxy-antigravity.pname}-abi-smoke-${cliproxy-antigravity.version}",
}:
stdenv.mkDerivation {
  inherit name;

  src = lib.fileset.toSource {
    root = ./..;
    fileset = lib.fileset.unions [
      ../scripts/abi_smoke.c
      ../cmd/plugin/abi.h
    ];
  };

  buildPhase = ''
    runHook preBuild
    $CC -O2 -Wall -Wextra -Werror scripts/abi_smoke.c -o abi_smoke ${lib.optionalString stdenv.hostPlatform.isLinux "-ldl"}
    runHook postBuild
  '';

  doCheck = true;

  checkPhase = ''
    runHook preCheck
    export HOME="$TMPDIR"
    export XDG_CONFIG_HOME="$TMPDIR"
    EXPECTED_PLUGIN_VERSION=${lib.escapeShellArg cliproxy-antigravity.version} \
      ./abi_smoke \
      ${pluginPkg}/lib/cliproxyapi/plugins/${stdenv.hostPlatform.go.GOOS}/${stdenv.hostPlatform.go.GOARCH}/cliproxy-antigravity${stdenv.hostPlatform.extensions.sharedLibrary}
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    touch "$out"
    runHook postInstall
  '';
}
