{
  description = "btpolld: BLE sensor poller and CI gate";

  inputs = {
    ci.url = "git+https://forgejo.wg/hughobrien/ci.git?ref=main";
    nixpkgs.follows = "ci/nixpkgs";
  };

  outputs =
    {
      self,
      ci,
      nixpkgs,
    }:
    let
      forAllSystems = nixpkgs.lib.genAttrs ci.lib.systems;
      # The module's build environment (vendored dependencies) for the Go checks; not an output.
      goPkg =
        pkgs:
        pkgs.buildGo127Module {
          pname = "btpolld-tests";
          version = "0";
          src = ./.;
          # When go.mod or go.sum change, set this to pkgs.lib.fakeHash,
          # push/build, and paste the `got:` hash from CI (`cycle errors <pr>`).
          vendorHash = "sha256-nDr9NDlxK0WdDhLnH/FCaeJgCLg+rBXn4WqozqQWJUM=";
        };
    in
    ci.lib.repo {
      inherit self;
      packages =
        p:
        [ p.go_1_27 ]
        # clang on Darwin shadows Xcode clang; only the Linux -race check needs it.
        ++ p.lib.optionals p.stdenv.hostPlatform.isLinux [ p.clang ];
      env.GOTOOLCHAIN = "local";
      checks = p: {
        gofmt = {
          command = "drift=$(gofmt -l . | grep -v '^vendor/' || true); [ -z \"$drift\" ] || { echo \"gofmt drift: $drift\"; exit 1; }";
          quick = true;
          inBuildOf = goPkg p;
        };
        vet = {
          command = "go vet ./...";
          quick = true;
          inBuildOf = goPkg p;
        };
        test = {
          command = "go test ./...";
          quick = true;
          inBuildOf = goPkg p;
        };
        race = {
          command = "CGO_ENABLED=1 CC=clang go test -race ./...";
          # The race detector needs clang, which is only in the devShell on Linux.
          linuxOnly = true;
          inBuildOf = goPkg p;
        };
      };
      outputs.apps = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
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
          build = mkApp "btpolld-build" "Build btpolld binary for the host platform" ''
            exec go build -o btpolld ./cmd/btpolld
          '';
          build-pi = mkApp "btpolld-build-pi" "Build static btpolld binary for Raspberry Pi Zero (armv6)" ''
            exec env CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -o btpolld-arm ./cmd/btpolld
          '';
        }
      );
    };
}
