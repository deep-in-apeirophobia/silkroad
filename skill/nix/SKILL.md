---
name: nix
description: Get compilers, language runtimes and other tools in this environment with Nix. Use when a command such as node, pnpm, go, cargo, gcc, psql or redis-server is missing, or before running a project's build, tests or linters here. There is no apt, sudo or Docker.
---

# Tools through Nix

This container has git, python3, make and little else. Get the rest from Nix;
do not try `apt`, `sudo`, Docker or `curl | sh` installers.

1. **The repository has a `flake.nix`**: use its environment.

   ```sh
   nix develop -c go test ./...
   ```

2. **It has none**: name the tools you need, from `nixpkgs`.

   ```sh
   nix shell nixpkgs#nodejs_22 nixpkgs#pnpm -c pnpm install
   nix shell nixpkgs#nodejs_22 nixpkgs#pnpm -c pnpm test
   ```

   To check that a package exists, and its version, run
   `nix eval --raw nixpkgs#nodejs_22.version`. Never run `nix search` or
   `nix flake check` on nixpkgs: they need more memory than this environment
   has. Match the version the project asks for (`.nvmrc`, `engines`, `go.mod`,
   `rust-toolchain.toml`).

- Each command starts a new environment, so put `nix develop -c` or
  `nix shell ... -c` before every command that needs the tools.
- The first run downloads packages and can take minutes. Give it a long
  timeout. Later runs are fast; the store survives restarts.
- **Running out of memory restarts this whole environment**, with every agent
  session in it, not just your command. Check the room left before a large
  build:

  ```sh
  echo $(( ($(cat /sys/fs/cgroup/memory.max) - $(awk '$1 == "anon" {print $2}' /sys/fs/cgroup/memory.stat)) >> 20 )) MiB
  ```

  Run one build or test suite at a time and limit parallel workers
  (`cargo build -j 2`, `jest -w 1`, `go test -p 2`). Leave release builds,
  Docker images and browser tests to CI.
- If Nix starts compiling a large package (a compiler, a browser), stop it and
  pick a version that is in the binary cache.
- Do not add a `flake.nix` to a repository unless you were asked to.
- Databases run without Docker. Stop them when the tests finish. Postgres
  needs its socket in a directory you can write to:

  ```sh
  D=$(mktemp -d)
  nix shell nixpkgs#postgresql_17 -c initdb -D "$D/pg" -U postgres
  nix shell nixpkgs#postgresql_17 -c pg_ctl -D "$D/pg" -o "-k $D -p 5433" -l "$D/log" -w start
  # postgres://postgres@127.0.0.1:5433/postgres
  nix shell nixpkgs#postgresql_17 -c pg_ctl -D "$D/pg" -w stop
  ```

  Redis: `nix shell nixpkgs#redis -c redis-server --port 6380 --save "" --daemonize yes`,
  and `redis-cli -p 6380 shutdown nosave` to stop it.
