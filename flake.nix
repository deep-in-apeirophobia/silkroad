{
  description = "agent-platform: the ap CLI and the comms gateway";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      version = self.shortRev or self.dirtyShortRev or "dev";
      hasGateway = builtins.pathExists ./gateway/go.mod;
    in
    {
      packages = forAllSystems (pkgs:
        let
          ap = pkgs.buildGoModule {
            pname = "ap";
            inherit version;
            src = ./cli;
            # Standard library only; update this if cli/go.mod gains dependencies.
            vendorHash = null;
            subPackages = [ "cmd/ap" ];
            env.CGO_ENABLED = "0";
            ldflags = [ "-s" "-w" ];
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
            # Set to the hash nix reports on first build (or null if the
            # gateway has no dependencies).
            vendorHash = nixpkgs.lib.fakeHash;
            env.CGO_ENABLED = "0";
            ldflags = [ "-s" "-w" ];
          };
        });

      # buildGoModule runs `go test` in its check phase, so this runs the CLI tests.
      checks = forAllSystems (pkgs: { ap = self.packages.${pkgs.stdenv.hostPlatform.system}.ap; });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls pkgs.file ];
          env.CGO_ENABLED = "0";
        };
      });
    };
}
