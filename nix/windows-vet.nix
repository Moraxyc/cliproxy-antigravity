{
  stdenv,
  go,
  cliproxy-antigravity,
}:
stdenv.mkDerivation {
  name = "${cliproxy-antigravity.pname}-windows-vet-${cliproxy-antigravity.version}";
  inherit (cliproxy-antigravity) src;

  nativeBuildInputs = [ go ];

  configurePhase = ''
    runHook preConfigure
    export HOME="$TMPDIR"
    export GOCACHE="$TMPDIR/go-cache"
    export GOPATH="$TMPDIR/go"
    export GOPROXY="file://${cliproxy-antigravity.goModules}"
    export GOSUMDB=off
    runHook postConfigure
  '';

  doCheck = true;

  checkPhase = ''
    runHook preCheck
    CGO_ENABLED=0 GOOS=windows go vet ./internal/...
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    touch "$out"
    runHook postInstall
  '';
}
