{
  lib,
  stdenv,
  nodejs,
  cliproxy-antigravity,
}:
stdenv.mkDerivation {
  name = "${cliproxy-antigravity.pname}-accounts-page-test-${cliproxy-antigravity.version}";

  src = lib.fileset.toSource {
    root = ./..;
    fileset = lib.fileset.unions [
      ../scripts/accounts_page_test.mjs
      ../internal/agy/assets/accounts_page.html
    ];
  };

  nativeBuildInputs = [ nodejs ];

  doCheck = true;

  checkPhase = ''
    runHook preCheck
    node --test scripts/accounts_page_test.mjs
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    touch "$out"
    runHook postInstall
  '';
}
