{
  lib,
  stdenv,
  go,
  zig,
  cliproxy-antigravity,
  goos,
  goarch,
  zigTarget,
  ext,
}:
let
  helper = "cliproxy-antigravity-mcp${lib.optionalString (goos == "windows") ".exe"}";
in
stdenv.mkDerivation {
  pname = "cliproxy-antigravity-portable-${goos}-${goarch}";
  inherit (cliproxy-antigravity) version src;

  nativeBuildInputs = [
    go
    zig
  ];

  configurePhase = ''
    runHook preConfigure
    export HOME="$TMPDIR"
    export GOCACHE="$TMPDIR/go-cache"
    export GOPATH="$TMPDIR/go"
    export GOPROXY="file://${cliproxy-antigravity.goModules}"
    export GOSUMDB=off
    export ZIG_GLOBAL_CACHE_DIR="$TMPDIR/zig-global"
    export ZIG_LOCAL_CACHE_DIR="$TMPDIR/zig-local"
    runHook postConfigure
  '';

  buildPhase = ''
    runHook preBuild
    export CGO_ENABLED=1
    export GOOS=${lib.escapeShellArg goos}
    export GOARCH=${lib.escapeShellArg goarch}
    export GOAMD64=v1
    export GOARM64=v8.0
    export CC="zig cc -target ${zigTarget}"
    export CXX="zig c++ -target ${zigTarget}"
    go build -buildvcs=false -buildmode=c-shared -trimpath \
      -ldflags "-s -w -X github.com/adeebahmad01/cliproxy-antigravity/internal/config.Version=${cliproxy-antigravity.version}" \
      -o cliproxy-antigravity${ext} ./cmd/plugin
    CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-s -w" -o ${helper} ./cmd/mcp-helper
    runHook postBuild
  '';

  installPhase = ''
    runHook preInstall
    target="$out/lib/cliproxyapi/plugins/${goos}/${goarch}"
    install -Dm755 cliproxy-antigravity${ext} "$target/cliproxy-antigravity${ext}"
    install -Dm644 cliproxy-antigravity.h "$out/include/cliproxy-antigravity.h"
    install -Dm755 ${helper} "$out/bin/${helper}"
    runHook postInstall
  '';

  dontStrip = true;
  dontPatchELF = true;

  meta = {
    description = "Portable ${goos}/${goarch} build of cliproxy-antigravity";
    platforms = lib.platforms.linux;
  };
}
