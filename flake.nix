{
  description = "katl-orchestrator development shell";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { nixpkgs, ... }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forSystems (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            git
            go
            gofumpt
            golangci-lint
            lychee
            nixfmt
            protobuf
            protoc-gen-go
            protoc-gen-go-grpc
          ];
        };
      });
    };
}
