<img src="assets/icon.svg" width="64" height="64" alt="">

# agent-platform

Created in [T3 Code](https://t3.codes).

## ap on a workstation

Agents in the cluster get `ap` and its skill from the agent image. To give
agents on a laptop the same tool, install the flake's `ap` package. It
carries the CLI and the skill (`share/agent-platform/skills/ap`).

1. As the gateway admin, create an identity for the machine and note the key
   (it is shown once):

   ```sh
   curl -fsS -H "Authorization: Bearer $ADMIN_KEY" -H 'Content-Type: application/json' \
     -d '{"name":"laptop","kind":"agent"}' https://gateway.<tailnet>.ts.net/v1/identities
   ```

2. Put the gateway URL and the key in `~/.config/agent-platform/ap.env`, mode
   `0600`. `ap` reads this file for values the environment does not set, and
   refuses a file with a key that others can read:

   ```sh
   AP_GATEWAY_URL=https://gateway.<tailnet>.ts.net
   AP_API_KEY=ap_...
   ```

3. Install the CLI and the skill. Without Home Manager:

   ```sh
   nix profile install github:deep-in-apeirophobia/silkroad#ap
   ln -s ~/.nix-profile/share/agent-platform/skills/ap ~/.claude/skills/ap
   ```

   With Home Manager, add the flake as an input and import its module. The
   key stays in `ap.env`; it must not enter the Nix store.

   ```nix
   imports = [ inputs.silkroad.homeManagerModules.default ];
   programs.ap = {
     enable = true;
     gatewayUrl = "https://gateway.<tailnet>.ts.net";
   };
   ```

   To leave PATH alone, install only the skill (copy `skill/ap` to
   `~/.claude/skills/ap`). It tells agents how to run `ap` with
   `nix run github:deep-in-apeirophobia/silkroad#ap -- ...`, or through a
   project's flake dev shell or `.envrc`.

4. Check: `ap whoami` prints the identity and `auth: api_key`.
