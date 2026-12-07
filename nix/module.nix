# NixOS module for bodi. signal-cli runs as bodi's child process (JSON-RPC
# over stdio, no listening port), so there is a single service.
#
# Settings may reference variables from `environmentFile` as ${NAME} or
# ${NAME:-default}, so phone numbers, ACIs and group ids can live next to
# the secrets instead of in the world-readable Nix store. In Nix, escape
# the dollar: "\${BOT_NUMBER}" (or ''${BOT_NUMBER} inside '' strings).
#
# Register the bot number once, before enabling the service (or with it
# stopped). `bodi` on PATH is a wrapper that passes the generated config
# and loads the environment file; run it with sudo (it drops to the bodi
# user):
#   sudo bodi signal-cli register [--voice] [--captcha …]
#   sudo bodi signal-cli verify CODE
#   sudo bodi signal-cli setPin PIN         # registration lock
#   sudo bodi signal-cli updateProfile --given-name Bodi
# Add the bot to your groups from a phone, then find their ids with
#   sudo bodi signal-cli -o json listGroups
# (or start the service: it logs every group it isn't bound to) and bind
# them to profiles in services.bodi.settings.profiles.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.bodi;
  yaml = pkgs.formats.yaml { };
  stateDir = "/var/lib/bodi";

  settings = lib.recursiveUpdate {
    data_dir = stateDir;
    chat.transport = "signal";
    signal = {
      command = lib.getExe cfg.signalCliPackage;
      config_dir = "${stateDir}/signal-cli";
    };
  } cfg.settings;

  configFile = yaml.generate "bodi.yaml" settings;

  # `bodi` for admins: the real binary with the generated config and the
  # environment file (the config may reference its variables). Run it as
  # root (`sudo bodi …`): it reads the env file, then drops to the bodi
  # user so signal-cli's data keeps the right owner.
  wrapper = pkgs.writeShellScriptBin "bodi" ''
    set -euo pipefail
    ${lib.optionalString (cfg.environmentFile != null) ''
      if [ -r ${lib.escapeShellArg (toString cfg.environmentFile)} ]; then
        set -a
        . ${lib.escapeShellArg (toString cfg.environmentFile)}
        set +a
      else
        echo "bodi: can't read ${toString cfg.environmentFile}; run with sudo" >&2
        exit 1
      fi
    ''}
    cd ${stateDir} 2>/dev/null || true
    if [ "$(id -u)" = 0 ]; then
      exec ${pkgs.util-linux}/bin/runuser -u bodi -- env HOME=${stateDir} ${lib.getExe cfg.package} -config ${configFile} "$@"
    fi
    exec ${lib.getExe cfg.package} -config ${configFile} "$@"
  '';
in
{
  options.services.bodi = {
    enable = lib.mkEnableOption "bodi, the household chat bot";

    package = lib.mkPackageOption pkgs "bodi" { };

    signalCliPackage = lib.mkPackageOption pkgs "signal-cli" { };

    settings = lib.mkOption {
      inherit (yaml) type;
      default = { };
      example = lib.literalExpression ''
        {
          timezone = "Atlantic/Reykjavik";
          signal.account = "+3545551234";
          llm.model = "anthropic/claude-sonnet-5.5";
          household.members = [
            { name = "Arnar"; chat_id = "+354…"; }
            { name = "Leo"; role = "child"; birthdate = "2022-03-01"; allergies = [ "peanut" ]; }
          ];
          profiles = [
            { name = "meals"; conversations = [ "group:…" ]; prompt_file = ./prompts/meals.md; tools = [ "meals.*" "people.list" ]; }
            { name = "assistant"; conversations = [ "dm:*" ]; prompt_file = ./prompts/assistant.md; tools = [ "memory.*" "people.*" "meals.search_recipes" "meals.get_recipe" ]; }
          ];
          modules = {
            meals = { diet = "vegetarian"; classify_model = "…"; };
            memory = { consolidate_model = "…"; };
          };
        }
      '';
      description = ''
        bodi configuration (see bodi.example.yaml). `data_dir`,
        `chat.transport` and `signal.command`/`signal.config_dir` are
        filled in by the module. Nix paths (e.g. `prompt_file`) are copied
        to the store.
      '';
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      example = "/nix/persist/etc/bodi/env";
      description = ''
        File with secrets: BODI_LLM_API_KEY=…, and per module e.g.
        BODI_NORISH_API_KEY=…. Settings may also reference any variable
        defined here as ''${NAME} (the bot number, members' chat ids,
        group ids, …). Loaded by systemd for the service and by the
        `bodi` admin wrapper (run it with sudo).
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [ wrapper ];

    users.users.bodi = {
      isSystemUser = true;
      group = "bodi";
      home = stateDir;
    };
    users.groups.bodi = { };

    systemd.services.bodi = {
      description = "bodi household chat bot";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      environment.HOME = stateDir; # signal-cli (JVM) wants a home
      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} -config ${configFile} serve";
        EnvironmentFile = lib.optional (cfg.environmentFile != null) cfg.environmentFile;
        User = "bodi";
        Group = "bodi";
        StateDirectory = "bodi";
        StateDirectoryMode = "0700"; # signal-cli keys live here: back it up
        WorkingDirectory = stateDir;
        Restart = "always";
        RestartSec = 10;
        # Give signal-cli (a child) time to flush its store on stop.
        TimeoutStopSec = 30;
        NoNewPrivileges = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        RestrictNamespaces = true;
        LockPersonality = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        CapabilityBoundingSet = "";
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        # No MemoryDenyWriteExecute: the JVM JIT needs W+X pages.
      };
    };
  };
}
