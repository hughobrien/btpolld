{
  description = "btpolld: BLE sensor poller and CI gate";

  inputs = {
    ci.url = "git+https://forgejo.wg/hughobrien/ci.git?ref=main";
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs =
    {
      self,
      ci,
      nixpkgs,
    }:
    let
      forAllSystems = nixpkgs.lib.genAttrs ci.lib.systems;
      version = "0.1.0";

      mkPackage =
        pkgs:
        pkgs.buildGo127Module {
          pname = "btpolld";
          inherit version;
          src = ./.;
          # When go.mod or go.sum change, set this to pkgs.lib.fakeHash,
          # push/build, and paste the `got:` hash from CI (`cycle errors <pr>`).
          vendorHash = "sha256-nDr9NDlxK0WdDhLnH/FCaeJgCLg+rBXn4WqozqQWJUM=";
          subPackages = [ "cmd/btpolld" ];
          ldflags = [
            "-s"
            "-w"
            "-X main.version=${version}"
          ];
          doCheck = true;
          meta = {
            description = "Bluetooth LE sensor poller pushing readings via remote write";
            license = pkgs.lib.licenses.gpl3Plus;
            platforms = pkgs.lib.platforms.unix;
            mainProgram = "btpolld";
          };
        };

      baseSettings = {
        push = [ "http://offsite:8428" ];
        poll.device = [
          {
            name = "den";
            type = "wave-plus";
            mac = "AA:BB:CC:00:11:01";
          }
        ];
      };

      moduleSystem =
        extra:
        nixpkgs.lib.nixosSystem {
          system = "x86_64-linux";
          modules = [
            self.nixosModules.default
            {
              boot.isContainer = true;
              system.stateVersion = "26.05";
              networking.hostName = "my-host";
              hardware.bluetooth.enable = true;
              services.btpolld = {
                enable = true;
                prometheus.enable = true;
                settings = baseSettings;
              };
            }
            extra
          ];
        };

      defaultModule =
        { pkgs, lib, ... }:
        {
          imports = [ ./nix/module.nix ];
          services.btpolld.package = lib.mkDefault self.packages.${pkgs.stdenv.hostPlatform.system}.default;
        };

      # Evaluation checks assertions, warnings, and unit fields without IFD;
      # the runCommand shell script inspects the generated TOML files.
      moduleCheckPkg =
        let
          inherit (nixpkgs) lib;
          pkgs = nixpkgs.legacyPackages.x86_64-linux;
          exec = c: c.systemd.services.btpolld.serviceConfig.ExecStart;
          stopPost = c: c.systemd.services.btpolld.serviceConfig.ExecStopPost;
          failed = c: map (a: a.message) (lib.filter (a: !a.assertion) c.assertions);

          vm = (moduleSystem { services.victoriametrics.enable = true; }).config;
          vmWildcardV4 =
            (moduleSystem {
              services.victoriametrics = {
                enable = true;
                listenAddress = "0.0.0.0:8428";
              };
            }).config;
          vmWildcardV6 =
            (moduleSystem {
              services.victoriametrics = {
                enable = true;
                listenAddress = "[::]:8428";
              };
            }).config;
          vmDup =
            (moduleSystem {
              services.victoriametrics.enable = true;
              services.btpolld.settings.push = [ "http://127.0.0.1:8428" ];
            }).config;
          vmCustomJob =
            (moduleSystem {
              services.victoriametrics.enable = true;
              services.btpolld.settings.job = "custom-job";
            }).config;
          prom =
            (moduleSystem {
              services.prometheus = {
                enable = true;
                extraFlags = [ "--web.enable-remote-write-receiver" ];
              };
            }).config;
          promV6 =
            (moduleSystem {
              services.prometheus = {
                enable = true;
                listenAddress = "::1";
                extraFlags = [ "--web.enable-remote-write-receiver" ];
              };
            }).config;
          promWildcardV6 =
            (moduleSystem {
              services.prometheus = {
                enable = true;
                listenAddress = "::";
                extraFlags = [ "--web.enable-remote-write-receiver" ];
              };
            }).config;
          promMissingFlag = (moduleSystem { services.prometheus.enable = true; }).config;
          withConfigFile =
            (moduleSystem {
              services.victoriametrics.enable = true;
              services.btpolld.configFile = "/run/btpolld.toml";
            }).config;
          noBluetooth =
            (moduleSystem {
              services.victoriametrics.enable = true;
              hardware.bluetooth.enable = lib.mkForce false;
            }).config;
          emptySettings =
            (moduleSystem {
              services.victoriametrics.enable = true;
              services.btpolld.settings = lib.mkForce { };
            }).config;
          noStore = (moduleSystem { }).config;
        in
        assert failed vm == [ ];
        assert vm.warnings == [ ];
        assert (vm.services.victoriametrics.prometheusConfig.scrape_configs or [ ]) == [ ];
        assert vm.services.prometheus.scrapeConfigs == [ ];
        assert lib.hasPrefix "+" (stopPost vm);
        assert lib.hasInfix "btpolld-restart-bluez" (stopPost vm);
        assert failed prom == [ ];
        assert prom.services.prometheus.scrapeConfigs == [ ];
        assert lib.any (lib.hasInfix "--web.enable-remote-write-receiver") (failed promMissingFlag);
        assert failed withConfigFile == [ ];
        assert
          withConfigFile.systemd.services.btpolld.serviceConfig.LoadCredential == [
            "config:/run/btpolld.toml"
          ];
        assert lib.hasInfix "\"--config\" %d/config" (exec withConfigFile);
        assert lib.any (lib.hasInfix "does not modify an external configFile") withConfigFile.warnings;
        assert lib.any (lib.hasInfix "hardware.bluetooth.enable = true") (failed noBluetooth);
        assert lib.any (lib.hasInfix "either configFile or settings") (failed emptySettings);
        assert lib.any (lib.hasInfix "no local metrics store") noStore.warnings;
        pkgs.runCommand "btpolld-module-check"
          {
            unit = vm.systemd.units."btpolld.service".unit;
            execVm = exec vm;
            execVmWildcardV4 = exec vmWildcardV4;
            execVmWildcardV6 = exec vmWildcardV6;
            execVmDup = exec vmDup;
            execVmCustomJob = exec vmCustomJob;
            execProm = exec prom;
            execPromV6 = exec promV6;
            execPromWildcardV6 = exec promWildcardV6;
          }
          ''
            toml_path() {
              printf '%s\n' "$1" | sed -n 's/.*"--config" "\([^"]*btpolld\.toml\)".*/\1/p'
            }
            check_has() {
              local file="$1" needle="$2"
              grep -Fq "$needle" "$file" || {
                echo "missing $needle in $file:" >&2
                cat "$file" >&2
                exit 1
              }
            }

            f=$(toml_path "$execVm")
            test -n "$f"
            check_has "$f" '"http://offsite:8428"'
            check_has "$f" '"http://127.0.0.1:8428"'
            check_has "$f" 'job = "btpolld"'

            f=$(toml_path "$execVmWildcardV4")
            test -n "$f"
            check_has "$f" '"http://127.0.0.1:8428"'

            f=$(toml_path "$execVmWildcardV6")
            test -n "$f"
            check_has "$f" '"http://[::1]:8428"'

            f=$(toml_path "$execVmDup")
            test -n "$f"
            count=$(grep -Fo '"http://127.0.0.1:8428"' "$f" | wc -l)
            test "$count" -eq 1 || {
              echo "expected 1 occurrence of http://127.0.0.1:8428 in $f, got $count:" >&2
              cat "$f" >&2
              exit 1
            }

            f=$(toml_path "$execVmCustomJob")
            test -n "$f"
            check_has "$f" 'job = "custom-job"'
            ! grep -Fq 'job = "btpolld"' "$f"

            f=$(toml_path "$execProm")
            test -n "$f"
            check_has "$f" '"http://127.0.0.1:9090"'

            f=$(toml_path "$execPromV6")
            test -n "$f"
            check_has "$f" '"http://[::1]:9090"'

            f=$(toml_path "$execPromWildcardV6")
            test -n "$f"
            check_has "$f" '"http://[::1]:9090"'

            mkdir -p "$out"
            ln -s "$unit" "$out/unit"
          '';
    in
    ci.lib.repo {
      inherit self nixpkgs;
      packages =
        p:
        [ p.go_1_27 ]
        # clang on Darwin shadows Xcode clang; only the Linux -race check needs it.
        ++ p.lib.optionals p.stdenv.hostPlatform.isLinux [ p.clang ];
      env.GOTOOLCHAIN = "local";
      checks = p: {
        vet = {
          command = "go vet ./...";
          quick = true;
          inBuildOf = mkPackage p;
        };
        test = {
          command = "go test ./...";
          quick = true;
          inBuildOf = mkPackage p;
        };
        race = {
          command = "CGO_ENABLED=1 CC=clang go test -race ./...";
          # The race detector needs clang, which is only in the devShell on Linux.
          linuxOnly = true;
          inBuildOf = mkPackage p;
        };
        module = {
          drv = moduleCheckPkg;
          linuxOnly = true;
        };
      };
      outputs = {
        nixosModules = {
          default = defaultModule;
          btpolld = defaultModule;
        };
        packages = forAllSystems (
          system:
          let
            pkg = mkPackage nixpkgs.legacyPackages.${system};
          in
          {
            default = pkg;
            btpolld = pkg;
          }
        );
        apps = forAllSystems (
          system:
          let
            pkgs = nixpkgs.legacyPackages.${system};
            pkg = self.packages.${system}.default;
            pkgApp = {
              type = "app";
              program = pkgs.lib.getExe pkg;
              inherit (pkg) meta;
            };
            mkApp =
              name: description: text:
              let
                drv = pkgs.writeShellApplication {
                  inherit name text;
                  runtimeInputs = [ pkgs.go_1_27 ];
                  derivationArgs.meta = {
                    inherit description;
                    mainProgram = name;
                  };
                };
              in
              {
                type = "app";
                program = pkgs.lib.getExe drv;
                inherit (drv) meta;
              };
          in
          {
            default = pkgApp;
            btpolld = pkgApp;
            build = mkApp "btpolld-build" "Build btpolld binary for the host platform" ''
              exec go build -o btpolld ./cmd/btpolld
            '';
            build-pi = mkApp "btpolld-build-pi" "Build static btpolld binary for Raspberry Pi Zero (armv6)" ''
              exec env CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -o btpolld-arm ./cmd/btpolld
            '';
          }
        );
      };
    };
}
