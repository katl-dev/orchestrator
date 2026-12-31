{
  description = "seter development shell, control plane image and Kindling";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  inputs.llm-agents.url = "github:numtide/llm-agents.nix";
  # The formatter is its own flake and module, so it builds whatever state the
  # rest of the repository is in.
  inputs.gofmtlayout = {
    url = "path:./tools/gofmtlayout";
    inputs.nixpkgs.follows = "nixpkgs";
  };

  outputs =
    {
      nixpkgs,
      llm-agents,
      gofmtlayout,
      ...
    }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      harnessPackages = pkgs: llm-agents.packages.${pkgs.stdenv.hostPlatform.system};
      imageTools =
        pkgs: with pkgs; [
          gnutar
          umoci
        ];
      imageCABundle = pkgs: "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt";
    in
    {
      packages = forSystems (
        pkgs:
        let
          src = pkgs.lib.cleanSource ./.;
          goModule =
            attrs:
            pkgs.buildGoModule (
              {
                version = "0";
                inherit src;
                vendorHash = "sha256-V/sAnG+R75II+IxTta3zWYimSsWH44EyguZqpvGlr7I=";
                env = {
                  CGO_ENABLED = 0;
                  GOFLAGS = "-buildvcs=false";
                };
                doCheck = false;
              }
              // attrs
            );
          controlPlane = goModule {
            pname = "seter-control-plane";
            subPackages = [ "cmd/seter-control-plane" ];
          };
          kindlingRuntime = import ./kindling/internal/agent/runtime.nix {
            inherit pkgs;
            inherit (harnessPackages pkgs) claude-code codex;
          };
          # This repository uses SHA-256 Git objects.
          kindlingSourceTree = pkgs.runCommand "kindling-source-tree" { nativeBuildInputs = [ pkgs.git ]; } ''
            bash ${src}/kindling/source-tree ${src} sha256 > "$out"
          '';
        in
        {
          kindling = goModule {
            pname = "kindling";
            subPackages = [ "kindling" ];
            ldflags = [
              "-X github.com/katl-dev/orchestrator/kindling/internal/agent.runtimeManifest=${kindlingRuntime}"
              "-X github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate.sourceTreeFile=${kindlingSourceTree}"
            ];
          };
          seter-control-plane-image =
            pkgs.runCommand "seter-control-plane-image" { nativeBuildInputs = imageTools pkgs; }
              ''
                bash ${./scripts/build-control-plane-image} \
                  ${controlPlane}/bin/seter-control-plane ${pkgs.stdenv.hostPlatform.go.GOARCH} ${imageCABundle pkgs} "$out"
              '';
        }
      );

      devShells = forSystems (
        pkgs:
        let
          goWithCache = pkgs.writeShellScriptBin "go" ''
            if [ -n "''${SETER_CACHE:-}" ]; then
              # Git metadata for the linked worktree is outside the sandbox.
              export GOCACHE="''${GOCACHE-$SETER_CACHE/go-build}"
              export GOMODCACHE="''${GOMODCACHE-$SETER_CACHE/gomod}"
              export GOFLAGS="''${GOFLAGS--buildvcs=false}"
            fi
            exec ${pkgs.go}/bin/go "$@"
          '';
          go = pkgs.symlinkJoin {
            name = "go-with-seter-cache";
            paths = [ pkgs.go ];
            postBuild = ''
              rm "$out/bin/go"
              ln -s ${goWithCache}/bin/go "$out/bin/go"
            '';
          };
          sandboxTestTools = [
            pkgs.bash
            pkgs.coreutils
            pkgs.util-linux
          ];
          shellArgs = {
            GOTOOLCHAIN = "local";
            GOTELEMETRY = "off";
            SETER_EXPERIMENT_PYTHON = pkgs.lib.getExe' pkgs.python3 "python3";
            SETER_IMAGE_CA_BUNDLE = imageCABundle pkgs;
            SETER_SANDBOX_TEST_PATH = pkgs.lib.makeBinPath sandboxTestTools;
            SETER_SANDBOX_TEST_CLOSURE = "${pkgs.closureInfo { rootPaths = sandboxTestTools; }}/store-paths";
            packages =
              imageTools pkgs
              ++ [
                go
                gofmtlayout.packages.${pkgs.stdenv.hostPlatform.system}.default
              ]
              ++ (with pkgs; [
                bubblewrap
                git
                gofumpt
                golangci-lint
                grpcurl
                gzip
                jq
                lychee
                nixfmt
                passt
                protobuf
                protoc-gen-go
                protoc-gen-go-grpc
                skopeo
                (wrapHelm kubernetes-helm { plugins = [ kubernetes-helmPlugins.helm-unittest ]; })
                sqlite
              ]);
          };
          harnesses = harnessPackages pkgs;
        in
        {
          default = pkgs.mkShell shellArgs;
          local = pkgs.mkShell (
            shellArgs
            // {
              packages = shellArgs.packages ++ [
                harnesses.claude-code
                harnesses.codex
              ];
              SETER_RUNNER_BWRAP = pkgs.lib.getExe' pkgs.bubblewrap "bwrap";
              SETER_RUNNER_PASTA = pkgs.lib.getExe' pkgs.passt "pasta";
              SETER_RUNNER_ENV = pkgs.lib.getExe' pkgs.coreutils "env";
              SETER_RUNNER_UNSHARE = pkgs.lib.getExe' pkgs.util-linux "unshare";
              SETER_RUNNER_CA_BUNDLE = imageCABundle pkgs;
            }
          );
        }
      );
    };
}
