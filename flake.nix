{
  description = "seter development shell and control plane image";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { nixpkgs, ... }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      imageTools =
        pkgs: with pkgs; [
          gnutar
          umoci
        ];
    in
    {
      packages = forSystems (
        pkgs:
        let
          controlPlane = pkgs.buildGoModule {
            pname = "seter-control-plane";
            version = "0";
            src = pkgs.lib.cleanSource ./.;
            subPackages = [ "cmd/seter-control-plane" ];
            vendorHash = "sha256-V1OE8LgYebmT0RqqZ9hze0pP0ZKOlkLfrHIONiy3DBA=";
            env = {
              CGO_ENABLED = 0;
              GOFLAGS = "-buildvcs=false";
            };
            doCheck = false;
          };
        in
        {
          seter-control-plane-image =
            pkgs.runCommand "seter-control-plane-image" { nativeBuildInputs = imageTools pkgs; }
              ''
                bash ${./scripts/build-control-plane-image} \
                  ${controlPlane}/bin/seter-control-plane ${pkgs.stdenv.hostPlatform.go.GOARCH} "$out"
              '';
        }
      );

      devShells = forSystems (pkgs: {
        default = pkgs.mkShell {
          packages =
            imageTools pkgs
            ++ (with pkgs; [
              git
              go
              gofumpt
              golangci-lint
              grpcurl
              gzip
              jq
              lychee
              nixfmt
              protobuf
              protoc-gen-go
              protoc-gen-go-grpc
              skopeo
              (wrapHelm kubernetes-helm { plugins = [ kubernetes-helmPlugins.helm-unittest ]; })
              sqlite
            ]);
        };
      });
    };
}
