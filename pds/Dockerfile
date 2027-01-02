# The PDS we run: Bluesky's released image plus our changes. Everything that
# differs from upstream is in this directory. See README.md.
# Build context: this directory (pds/).
FROM ghcr.io/bluesky-social/pds:0.4@sha256:3d8625e1294ccd4642fdc9a1e23eb6f502847e582f9599262761beaac57dbdfa

# Changes to upstream's own code, in file name order. A patch that no longer
# applies fails the build. The image has no patch tool, so borrow a static one.
RUN --mount=type=bind,source=patches,target=/tmp/patches \
    --mount=type=bind,from=docker.io/library/busybox:1.37.0-musl@sha256:ab3c17bffe320906cb217e1ef8d840a2c188a4a133b53216f6f10acb6360981d,source=/bin/busybox,target=/tmp/busybox \
    set -e; cd /app/node_modules/.pnpm; \
    for p in /tmp/patches/*.patch; do [ -e "$p" ] || continue; echo "$p"; /tmp/busybox patch -p1 < "$p"; done

COPY telegram-login.mjs /app/

# Upstream's command with --import added. The module does nothing until its
# TELEGRAM_LOGIN_* settings are there.
CMD ["node", "--enable-source-maps", "--import", "./telegram-login.mjs", "index.ts"]
