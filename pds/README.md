# pds

The image for `pds.atrin.dev`: Bluesky's released PDS plus our changes,
published as `ghcr.io/deep-in-apeirophobia/silkroad-pds` by
`.github/workflows/image-pds.yml`.

| File | What |
|---|---|
| `Dockerfile` | the upstream release, pinned by digest, and how our changes go in |
| `telegram-login.mjs` | sign-in with Telegram codes (`docs/pds-login.md`) |
| `patches/*.patch` | changes to upstream's own code; none yet |
| `kustomization.yaml` | component that makes `infra/atproto` use this image |
| `test/run.sh` | builds the image and signs in to it from start to end |

## Changing the PDS

Prefer a module like `telegram-login.mjs`, which needs no upstream file
changed. When that is not possible, add a patch:

```sh
image=$(sed -n 's/^FROM //p' pds/Dockerfile)
work=$(mktemp -d) && mkdir "$work/a"
docker run --rm --entrypoint tar "$image" -C /app/node_modules/.pnpm -c \
  ./@atproto+pds@0.7.1 | tar -x -C "$work/a"
cp -r "$work/a" "$work/b"      # then edit files under $work/b
(cd "$work" && diff -ru --no-dereference a b) > pds/patches/0001-what-it-does.patch
```

Start the patch file with a sentence on why it exists and a link to the
upstream issue or pull request, so it is clear when it can go. The paths
contain the package version, so a patch fails the build after an upgrade until
someone has looked at it.

## Upgrading

1. Put the new digest in the `Dockerfile`.
2. Run `test/run.sh`. It stops if `@atproto/pds` is not the version in
   `TESTED_PDS` in `telegram-login.mjs`.
3. Read the upstream changelog between the two versions, update `TESTED_PDS`,
   and run it again.

A fork of `bluesky-social/atproto` would mean building their whole monorepo
and merging every release. That is worth it only if the patches grow large.
