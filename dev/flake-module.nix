{ inputs, ... }:
{
  imports = [
    inputs.treefmt-nix.flakeModule
  ];

  perSystem =
    { config, pkgs, ... }:
    {
      treefmt = {
        projectRootFile = "flake.nix";
        programs = {
          gofmt.enable = true;
          nixfmt.enable = true;
        };
      };

      checks = {
        dev-shell = config.devShells.default;
        accounts-page = pkgs.callPackage ../nix/accounts-page-test.nix {
          inherit (config.packages) cliproxy-antigravity;
        };
        windows-vet = pkgs.callPackage ../nix/windows-vet.nix {
          inherit (config.packages) cliproxy-antigravity;
        };
      }
      //
        pkgs.lib.optionalAttrs
          (pkgs.lib.meta.availableOn pkgs.stdenv.hostPlatform config.packages.cliproxy-antigravity)
          {
            package = config.packages.cliproxy-antigravity;
            smoke = pkgs.callPackage ../nix/smoke-test.nix {
              inherit (config.packages) cliproxy-antigravity;
            };
          }
      // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
        inherit (config.packages)
          portable-linux-amd64
          portable-linux-arm64
          portable-windows-amd64
          portable-windows-arm64
          ;
      }
      // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.system == "x86_64-linux") {
        smoke-portable = pkgs.callPackage ../nix/smoke-test.nix {
          inherit (config.packages) cliproxy-antigravity;
          pluginPkg = config.packages.portable-linux-amd64;
          name = "${config.packages.cliproxy-antigravity.pname}-portable-abi-smoke-${config.packages.cliproxy-antigravity.version}";
        };
      }
      // pkgs.lib.optionalAttrs (pkgs.stdenv.hostPlatform.system == "aarch64-linux") {
        smoke-portable = pkgs.callPackage ../nix/smoke-test.nix {
          inherit (config.packages) cliproxy-antigravity;
          pluginPkg = config.packages.portable-linux-arm64;
          name = "${config.packages.cliproxy-antigravity.pname}-portable-abi-smoke-${config.packages.cliproxy-antigravity.version}";
        };
      };

      devShells.default = pkgs.mkShell {
        packages = with pkgs; [
          go
          gopls
          gcc
          python3
          nodejs
          git
        ];
      };
    };
}
