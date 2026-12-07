{
  lib,
  buildGoApplication,
}:
buildGoApplication {
  pname = "bodi";
  version = "0.12.0";

  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.intersection (lib.fileset.gitTracked ./.) (
      lib.fileset.unions [
        # Generated sqlc code is committed, so the build needs no codegen.
        (lib.fileset.fileFilter (file: file.hasExt "go") ./.)
        # .sql for the goose embeds; testdata for the norish spec contract test.
        (lib.fileset.fileFilter (file: file.hasExt "sql") ./.)
        ./internal/modules/meals/norish/testdata
        ./go.mod
        ./go.sum
      ]
    );
  };

  modules = ./gomod2nix.toml;
  subPackages = [ "cmd/bodi" ];
  CGO_ENABLED = "0";

  meta = {
    description = "Household chat bot on Signal, built from modules";
    mainProgram = "bodi";
  };
}
