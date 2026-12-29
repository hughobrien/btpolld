# SPDX-License-Identifier: GPL-3.0-or-later
#
# NixOS module for btpolld.
#
#   {
#     imports = [ inputs.btpolld.nixosModules.default ];
#     hardware.bluetooth.enable = true;
#     services.btpolld = {
#       enable = true;
#       prometheus.enable = true;
#       settings = {
#         poll.device = [
#           {
#             name = "den";
#             type = "wave-plus";
#             mac = "AA:BB:CC:00:11:01";
#           }
#         ];
#         broadcast.device = [
#           {
#             name = "probe";
#             type = "switchbot-thermometer";
#             mac = "AA:BB:CC:00:11:03";
#           }
#         ];
#       };
#     };
#   }

{
  config,
  lib,
  pkgs,
  utils,
  ...
}:

let
  cfg = config.services.btpolld;

  # The local metrics store, if any: VictoriaMetrics, else Prometheus. Both
  # accept remote write at <url>/api/v1/write.
  vm = config.services.victoriametrics;
  prom = config.services.prometheus;
  store =
    if vm.enable then
      "victoriametrics"
    else if prom.enable then
      "prometheus"
    else
      null;
  vmAddr =
    if lib.hasPrefix ":" vm.listenAddress then
      "127.0.0.1${vm.listenAddress}"
    else if lib.hasPrefix "0.0.0.0:" vm.listenAddress then
      "127.0.0.1:${lib.removePrefix "0.0.0.0:" vm.listenAddress}"
    else if lib.hasPrefix "[::]:" vm.listenAddress then
      "[::1]:${lib.removePrefix "[::]:" vm.listenAddress}"
    else
      vm.listenAddress;
  promHost =
    if prom.listenAddress == "0.0.0.0" || prom.listenAddress == "" then
      "127.0.0.1"
    else if prom.listenAddress == "::" || prom.listenAddress == "[::]" then
      "[::1]"
    else if lib.hasInfix ":" prom.listenAddress && !(lib.hasPrefix "[" prom.listenAddress) then
      "[${prom.listenAddress}]"
    else
      prom.listenAddress;
  storeUrl =
    if store == "victoriametrics" then
      "http://${vmAddr}"
    else
      "http://${promHost}:${toString prom.port}";
  pushLocal = cfg.prometheus.enable && store != null;

  existingPush = cfg.settings.push or [ ];
  effectivePush =
    if pushLocal && !(lib.elem cfg.prometheus.url existingPush) then
      existingPush ++ [ cfg.prometheus.url ]
    else
      existingPush;
  effectiveSettings =
    cfg.settings
    // lib.optionalAttrs (pushLocal && effectivePush != [ ]) {
      push = effectivePush;
    }
    // lib.optionalAttrs (pushLocal && !(cfg.settings ? job)) {
      job = cfg.prometheus.jobName;
    };

  tomlFormat = pkgs.formats.toml { };
  generatedConfig = tomlFormat.generate "btpolld.toml" effectiveSettings;

  # Exit status 3: bluetoothd is stuck, and only restarting it clears that.
  # Restart bluetoothd at most once per 30 minutes so a missing device cannot
  # cause a restart storm.
  restartBluez = pkgs.writeShellApplication {
    name = "btpolld-restart-bluez";
    runtimeInputs = [
      pkgs.systemd
      pkgs.coreutils
    ];
    text = ''
      if [ "''${EXIT_STATUS:-}" != 3 ]; then
        exit 0
      fi
      up=$(systemctl show -P ActiveEnterTimestampMonotonic bluetooth.service || true)
      up=''${up:-0}
      uptime_s=$(cut -d. -f1 /proc/uptime)
      age=$((uptime_s - up / 1000000))
      if [ "$age" -ge 1800 ]; then
        echo "restarting bluetoothd"
        systemctl --no-block restart bluetooth.service
      else
        echo "bluetoothd restarted ''${age}s ago; not again yet"
      fi
    '';
  };

  sandbox = {
    NoNewPrivileges = true;
    ProtectSystem = "strict";
    ProtectHome = true;
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectKernelLogs = true;
    ProtectControlGroups = true;
    ProtectClock = true;
    ProtectHostname = true;
    ProtectProc = "invisible";
    RestrictNamespaces = true;
    RestrictRealtime = true;
    RestrictSUIDSGID = true;
    LockPersonality = true;
    MemoryDenyWriteExecute = true;
    SystemCallArchitectures = "native";
  };
in
{
  options.services.btpolld = {
    enable = lib.mkEnableOption "btpolld — Bluetooth LE sensor poller";

    package = lib.mkOption {
      type = lib.types.package;
      default =
        pkgs.btpolld
          or (throw "services.btpolld.package is unset. Set it explicitly, e.g. `services.btpolld.package = inputs.btpolld.packages.\${pkgs.stdenv.hostPlatform.system}.default;`.");
      defaultText = lib.literalExpression "pkgs.btpolld";
      description = "The btpolld package providing /bin/btpolld.";
    };

    settings = lib.mkOption {
      inherit (tomlFormat) type;
      default = { };
      example = lib.literalExpression ''
        {
          push = [ "http://metrics.example:8428" ];
          job = "btpolld";
          poll = {
            interval = "15m";
            device = [
              {
                name = "den";
                type = "wave-plus";
                mac = "AA:BB:CC:00:11:01";
              }
            ];
          };
          broadcast = {
            interval = "1m";
            device = [
              {
                name = "probe";
                type = "switchbot-thermometer";
                mac = "AA:BB:CC:00:11:03";
                labels.kind = "fridge";
              }
            ];
          };
        }
      '';
      description = ''
        TOML settings matching btpolld's config schema (`push`, `job`, `poll`,
        `broadcast`, `family`). Ignored when `configFile` is set. Values here
        are world-readable in the Nix store; use `configFile` if push URLs
        carry credentials.
      '';
    };

    configFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      example = "/run/secrets/btpolld.toml";
      description = ''
        Path to an existing TOML configuration file. Takes precedence over
        `settings`. Loaded via systemd `LoadCredential`, so root-only files
        work without loosening permissions.
      '';
    };

    prometheus = {
      enable = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = ''
          When true and a local metrics store is enabled
          (`services.victoriametrics`, else `services.prometheus`), append its
          URL to the generated config's `push` list (when `configFile` is null)
          and default `job` to `jobName` if unset in `settings`. Prometheus
          needs `--web.enable-remote-write-receiver` in its `extraFlags`.
          btpolld serves no `/metrics`, so no scrape job is registered.
        '';
      };
      url = lib.mkOption {
        type = lib.types.str;
        default = storeUrl;
        defaultText = lib.literalExpression ''"http://<listen address of services.victoriametrics or services.prometheus>"'';
        description = "Base URL of the local metrics store.";
      };
      jobName = lib.mkOption {
        type = lib.types.str;
        default = "btpolld";
        description = "Default `job` label when `settings` does not specify `job`.";
      };
    };

    extraArgs = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Extra command-line arguments passed to btpolld.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users.btpolld = {
      isSystemUser = true;
      group = "btpolld";
      description = "btpolld daemon user";
    };
    users.groups.btpolld = { };

    systemd.services.btpolld = {
      description = "Bluetooth LE sensors to remote write";
      wants = [
        "bluetooth.service"
        "network-online.target"
      ];
      after = [
        "bluetooth.service"
        "network-online.target"
      ]
      ++ lib.optional (store != null) "${store}.service";
      wantedBy = [ "multi-user.target" ];

      serviceConfig = sandbox // {
        # systemd's quoting, not the shell's: a % or $ in a path or argument
        # must not be expanded. Only %d (the credentials directory) is left
        # for systemd.
        ExecStart = lib.concatStringsSep " " (
          map utils.escapeSystemdExecArg [
            "${cfg.package}/bin/btpolld"
            "--config"
          ]
          ++ [
            (if cfg.configFile != null then "%d/config" else utils.escapeSystemdExecArg "${generatedConfig}")
          ]
          ++ map utils.escapeSystemdExecArg cfg.extraArgs
        );
        LoadCredential = lib.optional (cfg.configFile != null) "config:${cfg.configFile}";
        User = "btpolld";
        Group = "btpolld";
        Restart = "on-failure";
        RestartSec = "30s";
        ExecStopPost = "+${restartBluez}/bin/btpolld-restart-bluez";
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        SystemCallFilter = [
          "@system-service"
          "~@privileged"
        ];
      };
    };

    warnings =
      lib.optional (cfg.prometheus.enable && store == null)
        "services.btpolld.prometheus.enable is set but there is no local metrics store: enable services.victoriametrics or services.prometheus, or nothing is pushed locally."
      ++
        lib.optional (cfg.prometheus.enable && cfg.configFile != null)
          "services.btpolld.prometheus.enable does not modify an external configFile; add the local metrics store URL to services.btpolld.configFile yourself.";

    assertions = [
      {
        assertion = config.hardware.bluetooth.enable;
        message = "services.btpolld requires hardware.bluetooth.enable = true.";
      }
      {
        assertion = cfg.configFile != null || cfg.settings != { };
        message = "services.btpolld requires either configFile or settings to be set.";
      }
      {
        assertion =
          !(pushLocal && store == "prometheus")
          || lib.elem "--web.enable-remote-write-receiver" prom.extraFlags;
        message = "services.btpolld.prometheus.enable pushes to Prometheus: add \"--web.enable-remote-write-receiver\" to services.prometheus.extraFlags.";
      }
    ];
  };
}
