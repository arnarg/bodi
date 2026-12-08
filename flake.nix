{
  description = "bodi: a household chat bot on Signal, built from modules";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    gomod2nix = {
      url = "github:nix-community/gomod2nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      gomod2nix,
    }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f system);
      pkgsFor =
        system:
        import nixpkgs {
          inherit system;
          overlays = [ gomod2nix.overlays.default ];
        };
    in
    {
      packages = forAllSystems (
        system:
        let
          pkgs = pkgsFor system;
        in
        {
          default = self.packages.${system}.bodi;
          bodi = pkgs.callPackage ./package.nix { };
          gomod2nix = pkgs.gomod2nix;
        }
      );

      overlays.default = final: _prev: {
        bodi = self.packages.${final.stdenv.hostPlatform.system}.bodi;
      };

      nixosModules.default = {
        imports = [ ./nix/module.nix ];
        nixpkgs.overlays = [ self.overlays.default ];
      };

      devShells = forAllSystems (
        system:
        let
          pkgs = pkgsFor system;
        in
        {
          # mkShell, not mkShellNoCC: cgo needs a C compiler for `go test -race`.
          default = pkgs.mkShell {
            packages = [
              pkgs.go
              pkgs.gomod2nix
              pkgs.signal-cli
            ];
          };
        }
      );
    };
}
