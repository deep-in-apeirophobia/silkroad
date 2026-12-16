{
  description = "agent-platform: the ap CLI, the comms gateway and the pages server";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      version = self.shortRev or self.dirtyShortRev or "dev";
      hasGateway = builtins.pathExists ./gateway/go.mod;
      hasPages = builtins.pathExists ./pages/go.mod;
    in
    {
      packages = forAllSystems (pkgs:
        let
          ap = pkgs.buildGoModule {
            pname = "ap";
            inherit version;
            src = ./cli;
            # As for the gateway below: update when cli/go.sum changes.
            vendorHash = "sha256-i9/7BGDMvMIbVBaYM4cMUtLzK7m7ZEdsYuvOKlLzSAo=";
            subPackages = [ "cmd/ap" ];
            env.CGO_ENABLED = "0";
            ldflags = [ "-s" "-w" ];
            # The agent skill ships with the CLI, so one package installs
            # both (see "ap on a workstation" in README.md).
            postInstall = ''
              mkdir -p $out/share/agent-platform/skills
              cp -r ${./skill/ap} $out/share/agent-platform/skills/ap
            '';
            meta = {
              description = "agent-platform command-line tool";
              mainProgram = "ap";
            };
          };
        in
        {
          inherit ap;
          default = ap;
        }
        # gateway/ is built on another branch; only expose it once it exists.
        // nixpkgs.lib.optionalAttrs hasGateway {
          gateway = pkgs.buildGoModule {
            pname = "gateway";
            inherit version;
            src = ./gateway;
            # Hash of the vendored modules. Update it whenever gateway/go.sum
            # changes: set it to nixpkgs.lib.fakeHash, build, and copy the
            # hash nix reports.
            vendorHash = "sha256-KYvSDfGR6Xx3Q6CuzQ9J7GxH+Nqja7Pv8DGBq6v0vxQ=";
            env.CGO_ENABLED = "0";
            ldflags = [ "-s" "-w" ];
          };
        }
        # pages/ is built on another branch; only expose it once it exists.
        // nixpkgs.lib.optionalAttrs hasPages {
          pages = pkgs.buildGoModule {
            pname = "pages";
            inherit version;
            src = ./pages;
            # Standard library only; update this if pages/go.mod gains
            # dependencies (set it to nixpkgs.lib.fakeHash, build, and copy
            # the hash nix reports).
            vendorHash = null;
            env.CGO_ENABLED = "0";
            ldflags = [ "-s" "-w" ];
          };
        });

      # buildGoModule runs `go test` in its check phase, so this runs the CLI tests.
      checks = forAllSystems (pkgs: { ap = self.packages.${pkgs.stdenv.hostPlatform.system}.ap; });

      # Home Manager module: installs ap, links its skill into Claude Code's
      # user skills, and sets the gateway URL. The API key is not managed
      # here (it must stay out of the Nix store): put AP_API_KEY=... in
      # ~/.config/agent-platform/ap.env, mode 0600.
      homeManagerModules.default = { config, lib, pkgs, ... }:
        let
          cfg = config.programs.ap;
          base = self.packages.${pkgs.stdenv.hostPlatform.system}.ap;
          wrapped =
            if cfg.gatewayUrl == null then base
            else pkgs.symlinkJoin {
              name = "ap-${base.version}";
              paths = [ base ];
              nativeBuildInputs = [ pkgs.makeWrapper ];
              postBuild = ''
                wrapProgram $out/bin/ap --set-default AP_GATEWAY_URL ${lib.escapeShellArg cfg.gatewayUrl}
              '';
              meta.mainProgram = "ap";
            };
        in
        {
          options.programs.ap = {
            enable = lib.mkEnableOption "the agent-platform ap CLI";
            gatewayUrl = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              default = null;
              example = "https://gateway.tail1234.ts.net";
              description = "Gateway URL used when AP_GATEWAY_URL is not set in the environment.";
            };
            claudeSkill = lib.mkOption {
              type = lib.types.bool;
              default = true;
              description = "Link the ap skill to ~/.claude/skills/ap.";
            };
          };
          config = lib.mkIf cfg.enable {
            home.packages = [ wrapped ];
            home.file.".claude/skills/ap" = lib.mkIf cfg.claudeSkill {
              source = "${base}/share/agent-platform/skills/ap";
            };
          };
        };

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls pkgs.file ];
          env.CGO_ENABLED = "0";
        };
      });
    };
}
