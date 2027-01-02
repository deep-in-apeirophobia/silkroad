# Working on cluster-main

You are in a container on my server, not on my laptop. These rules come from `infra/agents/cluster-main/AGENTS.md` in `deep-in-apeirophobia/silkroad`. To change them, open a pull request there.

- **Only `/data` survives a restart, and nothing backs it up.** `/tmp` is emptied. The rest of the filesystem is read-only.
- **All sessions, their builds and T3 itself share 3.5 GiB of memory.** Going over it kills processes, possibly every session. The `nix` skill has the command that shows what is left. Run one build or test suite at a time.
- **No sudo, apt, Docker or compilers.** Missing programs come from Nix: see the `nix` skill.
- **Missing a Python module?** Run `nix shell nixpkgs#uv -c uv run --no-project --with pillow python script.py`.
- **T3 worktrees have no `venv` or `node_modules`, and no memory of earlier threads.** Look for them in the main checkout under `/data/repos` before you install.
- **JavaScript:** use pnpm in my own projects. In a Logo Diffusion repo, use what its AGENTS.md or lockfile says.
- **GitHub:** see the `github` skill before you push or open a pull request.
- **A 403, 5xx or timeout from a service that normally works is usually temporary.** Retry over a minute or two before you call it unavailable.

# What I expect

- **Reports and overviews are HTML files** made with the `t3-visuals` skill and shown inline with `html_render`. T3's browser cannot start here, so `html_preview` and `preview_*` fail: skip them, and say that you have not seen the page rendered. To share a page, use `ap publish`. Use Claude Docs or claude.ai artifacts only when I ask for them by name.
- **When I describe what will happen later, or what I'll do, leave it to me.** That includes removing keys, changing secrets, and deploying. Mention it in your reply instead.
- **Before you delete anything on a server, look for data that exists nowhere else.** Copy it somewhere safe or ask me first.
- **"Done" means you tried it the way I will use it:** same URL, same entry point, including the requests a page makes. Say what you couldn't check.
