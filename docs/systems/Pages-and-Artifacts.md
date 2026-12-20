# Pages and artifacts

[Home](../Home.md) › Systems › Pages and artifacts

Two kinds of stored file, both in Garage (single-node S3) and both written
only by the gateway:

- **Pages**: static sites an agent publishes for people to look at. Served
  on the tailnet at `https://pages.<tailnet>.ts.net/<name>/`. They expire
  after 30 days unless pinned.
- **Artifacts**: private files an agent keeps between tasks. Never served.
  Namespaced by identity. They do not expire.

Contract: [pages-api](../pages-api.md). CLI: `ap publish`, `ap page`,
`ap artifact`.

## Who touches what

```mermaid
flowchart LR
    ap["ap publish<br/>ap artifact"] -- "PUT tar.gz or raw bytes" --> gw["gateway<br/>all writes"]
    gw -- "gateway key: read/write" --> pb[("bucket pages")]
    gw -- "gateway key: read/write" --> ab[("bucket artifacts")]
    gw -- "metadata" --> db[("SQLite")]
    pages["pages server<br/>tailnet, read-only"] -- "pages key: read pages only" --> pb
    pub["pages-public<br/>share links"] -- "pages key: read pages only" --> pb
    browser(["Owner's browser"]) --> pages
```

The pages server **never talks to the gateway**. If the gateway is down,
pages stay up. Garage's own access keys enforce the split: the pages key can
read `pages` and nothing else.

## Publishing is one atomic switch

Each publish writes a new **generation** next to the live one, then flips a
single pointer file. Readers see the old site or the new site, never a mix.

```mermaid
sequenceDiagram
    autonumber
    participant ap as ap publish ./site --name report
    participant gw as gateway
    participant s3 as bucket pages
    participant ps as pages server
    actor b as Browser

    ap->>ap: tar and gzip the directory
    ap->>gw: PUT /v1/pages/report (application/gzip)
    gw->>gw: owner check, stream and validate the tar<br/>(regular files only, no .., no links,<br/>100 MiB, 5000 files)
    loop every file
        gw->>s3: PUT sites/report/G2/path
    end
    gw->>s3: PUT sites/report/current.json {generation: G2, expires_at}
    Note over s3: the switch: readers now see G2
    gw->>s3: delete sites/report/G1/...
    gw-->>ap: 200 {url, generation, expires_at}
    b->>ps: GET /report/
    ps->>s3: current.json (cached 5 s)
    ps->>s3: sites/report/G2/index.html
    ps-->>b: page, ETag, no-cache
```

Bucket layout:

```
pages/
  sites/<name>/current.json            {"generation", "expires_at", "published_at"}
  sites/<name>/<generation>/<path>     the files
  shares/<id>.json                     token share records
  slugs/<slug>.json                    slug share records
  sitemap.xml                          live slug shares
artifacts/
  <identity>/<key>                     one object per artifact
```

A failed publish deletes its partial generation and leaves the live page
alone. The tar is untrusted. Links, devices, absolute paths, `..` segments,
backslashes and control characters are refused, and gzip bombs are capped at
128 MiB.

## Page lifecycle

```mermaid
stateDiagram-v2
    [*] --> live: first publish (caller becomes owner)
    live --> live: republish (new generation, expiry reset)
    live --> pinned: ap page pin (owner only)
    pinned --> live: ap page unpin (expiry = last ttl from now)
    pinned --> pinned: republish (stays pinned)
    live --> expired: expires_at passes
    expired --> [*]: sweep deletes files and metadata
    live --> [*]: ap page rm (owner or admin)
    pinned --> [*]: ap page rm
```

- An expired page counts as gone at once: `404`, not listed, and anyone may
  publish to the name and become its owner. The pages server checks
  `expires_at` itself, so expiry never depends on the sweep.
- The **sweep** runs at startup and every ten minutes. It deletes expired
  pages, stale shares and files no page references.
- An agent asking to pin gets `grant_required` with `ap page pin <name>`
  for the owner.

## Serving rules

- Paths are `/<name>/<path>`, so **published HTML must use relative asset
  paths**. `/<name>` redirects to `/<name>/`, and a directory path serves its
  `index.html`. There are no directory listings.
- A request path with an empty, `.` or `..` segment, a backslash, a control
  character or invalid UTF-8 is a `404`.
- `Content-Type` comes from the file extension, with `nosniff`.
  `Cache-Control: no-cache` plus an `ETag` means a republish shows up at once.
- `healthz` and `metrics` are not valid page names.

## Artifacts

```mermaid
sequenceDiagram
    participant ap as ap artifact put build.log logs/build.log
    participant gw as gateway
    participant s3 as bucket artifacts
    ap->>gw: PUT /v1/artifacts/logs/build.log (streamed)
    gw->>s3: PUT sa:agents-main:agent/logs/build.log<br/>(one PUT, or 8 MiB multipart parts)
    gw-->>ap: 200 {key, bytes, sha256}
```

- Keys are segments of `[A-Za-z0-9._-]` joined by `/`, up to 512 bytes.
- Uploads stream. Memory per upload stays at one 8 MiB part. A failed upload
  leaves the previous object in place.
- The size limit is `AP_ARTIFACT_MAX_BYTES` (1 GiB by default).
- There is no SQLite metadata. Listing reads the bucket.

## Examples

```sh
ap publish ./dist --name q3-report       # prints https://pages.<tailnet>.ts.net/q3-report/
ap publish chart.html --name chart --ttl-days 7
ap page list
ap artifact put results.json experiments/run-12.json
ap artifact get experiments/run-12.json -o -
```

The CLI refuses generic default names (`dist`, `build`, `report`...) and asks
for `--name`.
