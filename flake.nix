{
  description = "katl-orchestrator development shell";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs, ... }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forSystems (
        pkgs:
        let
          inherit (pkgs.lib) fileset;
          name = "seter-control-plane";
          dataPath = "/data";
          identity = "65532:65532";
          inputs = fileset.unions [
            ./go.mod
            ./go.sum
            ./agent/agent.go
            ./agent/config.go
            ./agent/price.go
            ./agent/profile.go
            ./api/v1
            ./cmd/seter-control-plane
            ./controlplane
            ./deploy/grafana
            ./internal/apiserver
            ./measures
          ];
          buildFiles = fileset.fileFilter (
            file:
            builtins.elem file.name [
              "go.mod"
              "go.sum"
              "measures.json"
            ]
            || (file.hasExt "go" && !pkgs.lib.hasSuffix "_test.go" file.name)
          ) ./.;
          source = fileset.toSource {
            root = ./.;
            fileset = fileset.intersection inputs buildFiles;
          };
          binary = pkgs.buildGoModule {
            pname = name;
            version = "0";
            src = source;
            vendorHash = "sha256-l9vDj/32FcpWbbpw/vSpToBdPX8JSQ2WB9gZSETh4gs=";
            env.CGO_ENABLED = "0";
            subPackages = [ "cmd/${name}" ];
            doCheck = false;
          };
        in
        {
          seter-control-plane-image = pkgs.dockerTools.streamLayeredImage {
            inherit name;
            tag = "build";
            created = "1970-01-01T00:00:01Z";
            includeStorePaths = false;
            extraCommands = ''
              mkdir -p bin .${dataPath}
              cp ${binary}/bin/${name} bin/${name}
            '';
            fakeRootCommands = ''
              chown ${identity} .${dataPath}
            '';
            config = {
              Entrypoint = [ "/bin/${name}" ];
              User = identity;
              Volumes.${dataPath} = { };
              Env = [ "TMPDIR=${dataPath}" ];
            };
          };
        }
      );

      devShells = forSystems (
        pkgs:
        let
          image = self.packages.${pkgs.stdenv.hostPlatform.system}.seter-control-plane-image;
          imageBuilder = pkgs.writeShellScriptBin "build-seter-control-plane-image" ''
            exec "${image}" "$@"
          '';
        in
        {
          default = pkgs.mkShell {
            SETER_IMAGE_POLICY = "${pkgs.skopeo}/etc/containers/default-policy.json";
            packages = with pkgs; [
              git
              go
              gofumpt
              golangci-lint
              imageBuilder
              jq
              lychee
              nixfmt
              protobuf
              protoc-gen-go
              protoc-gen-go-grpc
              skopeo
            ];
          };
        }
      );
    };
}
