{ pkgs, claude-code, codex }:
let
  package = pkg: name: {
    root = "${pkgs.lib.getBin pkg}";
    executable = pkgs.lib.getExe' pkg name;
  };
in
pkgs.writeText "kindling-runtime.json" (builtins.toJSON {
  ca = "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt";
  probeShell = pkgs.lib.getExe' pkgs.bash "bash";
  tools = map (pkg: "${pkgs.lib.getBin pkg}") [
    pkgs.bash
    pkgs.coreutils
  ];
  harnesses = {
    claude = package claude-code "claude";
    codex = package codex "codex";
  };
})
