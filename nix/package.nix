{
  lib,
  stdenv,
  buildGoModule,
}:
buildGoModule (finalAttrs: {
  pname = "cliproxy-antigravity";
  version = lib.trim (builtins.readFile ../VERSION);

  src = lib.fileset.toSource {
    root = ./..;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };

  vendorHash = "sha256-y7thILSod3syP5jobaqKXJbt6G1/uS4L8FukDo/aaK4=";
  proxyVendor = true;

  env.CGO_ENABLED = "1";

  # go install -buildmode=c-shared refuses main packages outside GOPATH without -o
  buildPhase = ''
    runHook preBuild
    go build -buildvcs=false -buildmode=c-shared \
      -ldflags "-s -w -X github.com/adeebahmad01/cliproxy-antigravity/internal/config.Version=${finalAttrs.version}" \
      -o cliproxy-antigravity${stdenv.hostPlatform.extensions.sharedLibrary} ./cmd/plugin
    CGO_ENABLED=0 go build -buildvcs=false -ldflags "-s -w" -o cliproxy-antigravity-mcp ./cmd/mcp-helper
    runHook postBuild
  '';

  checkPhase = ''
    runHook preCheck
    export GOFLAGS=''${GOFLAGS//-trimpath/}
    go vet ./...
    go test -race -v ./...
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    target="$out/lib/cliproxyapi/plugins/${stdenv.hostPlatform.go.GOOS}/${stdenv.hostPlatform.go.GOARCH}"
    install -Dm755 cliproxy-antigravity${stdenv.hostPlatform.extensions.sharedLibrary} "$target/cliproxy-antigravity${stdenv.hostPlatform.extensions.sharedLibrary}"
    install -Dm644 cliproxy-antigravity.h "$out/include/cliproxy-antigravity.h"
    install -Dm755 cliproxy-antigravity-mcp "$out/bin/cliproxy-antigravity-mcp"
    runHook postInstall
  '';

  meta = {
    description = "CLIProxyAPI dynamic provider plugin for the official Antigravity CLI (agy)";
    license = lib.licenses.mit;
    platforms = lib.platforms.linux ++ lib.platforms.darwin;
  };
})
