{
  description = "Go layout formatter: gci, gofumpt and bracket and literal layout";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/81aaf405385a4a2b475fa9983647adf5e057f87b";

  outputs =
    { self, nixpkgs }:
    let
      eachSystem =
        f:
        nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (
          system: f nixpkgs.legacyPackages.${system}
        );
      # The parser must understand the Go version of the code being formatted.
      package =
        pkgs:
        (pkgs.buildGoModule.override { go = pkgs.go_1_27; }) {
          pname = "gofmtlayout";
          version = "0";
          src = nixpkgs.lib.fileset.toSource {
            root = ./.;
            fileset = nixpkgs.lib.fileset.unions [
              ./go.mod
              ./go.sum
              (nixpkgs.lib.fileset.fileFilter (file: file.hasExt "go") ./.)
            ];
          };
          vendorHash = "sha256-wfb3/Y64/csh66Z/JMrwhK10kwd/beEJOkaQVn7rANI=";
          env.CGO_ENABLED = 0;
          meta.mainProgram = "gofmtlayout";
        };
    in
    {
      packages = eachSystem (pkgs: {
        default = package pkgs;
      });

      checks = eachSystem (pkgs: {
        default = (package pkgs).overrideAttrs {
          preCheck = ''
            unformatted=$(gofmt -l *.go)
            test -z "$unformatted"
            go vet ./...
          '';
        };
      });

      devShells = eachSystem (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go_1_27
            pkgs.gofumpt
          ];
        };
      });
    };
}
