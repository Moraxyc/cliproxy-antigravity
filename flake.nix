{
  description = "CLIProxyAPI dynamic provider plugin for the official Antigravity CLI (agy)";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    systems.url = "github:nix-systems/default";
    flake-parts = {
      url = "github:hercules-ci/flake-parts";
      inputs.nixpkgs-lib.follows = "nixpkgs";
    };
  };

  outputs =
    inputs@{ flake-parts, ... }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      imports = [
        inputs.flake-parts.flakeModules.easyOverlay
        inputs.flake-parts.flakeModules.partitions
      ];

      systems = import inputs.systems;

      partitionedAttrs = {
        checks = "dev";
        devShells = "dev";
        formatter = "dev";
      };

      partitions.dev = {
        extraInputsFlake = ./dev;
        module = ./dev/flake-module.nix;
      };

      perSystem =
        {
          config,
          pkgs,
          ...
        }:
        {
          packages = {
            cliproxy-antigravity = pkgs.callPackage ./nix/package.nix { };
            default = config.packages.cliproxy-antigravity;
          }
          // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
            portable-linux-amd64 = pkgs.callPackage ./nix/portable.nix {
              inherit (config.packages) cliproxy-antigravity;
              goos = "linux";
              goarch = "amd64";
              zigTarget = "x86_64-linux-gnu.2.28";
              ext = ".so";
            };
            portable-linux-arm64 = pkgs.callPackage ./nix/portable.nix {
              inherit (config.packages) cliproxy-antigravity;
              goos = "linux";
              goarch = "arm64";
              zigTarget = "aarch64-linux-gnu.2.28";
              ext = ".so";
            };
            portable-windows-amd64 = pkgs.callPackage ./nix/portable.nix {
              inherit (config.packages) cliproxy-antigravity;
              goos = "windows";
              goarch = "amd64";
              zigTarget = "x86_64-windows-gnu";
              ext = ".dll";
            };
            portable-windows-arm64 = pkgs.callPackage ./nix/portable.nix {
              inherit (config.packages) cliproxy-antigravity;
              goos = "windows";
              goarch = "arm64";
              zigTarget = "aarch64-windows-gnu";
              ext = ".dll";
            };
          };

          overlayAttrs = {
            inherit (config.packages) cliproxy-antigravity;
          };
        };
    };
}
