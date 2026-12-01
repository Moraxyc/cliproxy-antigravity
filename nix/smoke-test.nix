{
  lib,
  stdenv,
  python3,
  cliproxy-antigravity,
  pluginPkg ? cliproxy-antigravity,
  name ? "${cliproxy-antigravity.pname}-abi-smoke-${cliproxy-antigravity.version}",
}:
stdenv.mkDerivation {
  inherit name;

  src = lib.fileset.toSource {
    root = ./..;
    fileset = ../scripts/abi_smoke.py;
  };

  nativeBuildInputs = [ python3 ];

  doCheck = true;

  checkPhase = ''
    runHook preCheck
    export HOME="$TMPDIR"
    export XDG_CONFIG_HOME="$TMPDIR"
    EXPECTED_PLUGIN_VERSION=${lib.escapeShellArg cliproxy-antigravity.version} \
      python3 scripts/abi_smoke.py \
      ${pluginPkg}/lib/cliproxyapi/plugins/${stdenv.hostPlatform.go.GOOS}/${stdenv.hostPlatform.go.GOARCH}/cliproxy-antigravity${stdenv.hostPlatform.extensions.sharedLibrary}
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    touch "$out"
    runHook postInstall
  '';
}
