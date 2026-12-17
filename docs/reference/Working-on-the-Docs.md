# Working on these docs

[Home](../Home.md) › Reference › Working on these docs

`docs/` is the single source for three readers:

```mermaid
flowchart LR
    src["docs/ in Git<br/>reviewed in pull requests"] --> gh["GitHub repository view"]
    src --> obs["Obsidian vault<br/>open docs/ as a vault"]
    src -- "docs/publish-wiki.py" --> wiki["GitHub wiki<br/>generated copy"]
```

Edit the files in `docs/`, never the wiki. The wiki is overwritten each
time it is published.

## Open in Obsidian

1. Obsidian → **Open folder as vault** → choose `docs/`.
2. The shared settings in `docs/.obsidian/app.json` are picked up
   automatically:
   - **Markdown links with relative paths** (`[Text](../systems/Services.md)`),
     not `[[wikilinks]]`. GitHub and the wiki script understand them.
     Obsidian's `[[Page|Alias]]` order is the reverse of the GitHub wiki's
     `[[Alias|Page]]`, so wikilinks would break somewhere.
   - **Strict line breaks**, so hard-wrapped paragraphs render as they do on
     GitHub.
   - Links are updated automatically when a note is renamed.
3. Everything else in `.obsidian/` (workspace, plugins, themes) stays on
   your machine. It is ignored by Git.

Mermaid diagrams render natively in Obsidian's reading view and live preview.
Graph view shows how the pages connect.

## Conventions

- **File names** are `Title-Case-With-Hyphens.md` and unique across `docs/`,
  because the GitHub wiki is flat. Contracts keep their existing lowercase
  names, which code refers to.
- **Folders**: `architecture/` (how the whole fits together), `systems/`
  (one capability each), `reference/` (lookup). Contracts stay at the top of
  `docs/`.
- **Every page starts** with an H1 and a breadcrumb line back to
  [Home](../Home.md).
- **Links to source files** outside `docs/` use full GitHub URLs
  (`https://github.com/deep-in-apeirophobia/silkroad/blob/main/...`). A
  relative link out of the vault would be dead in Obsidian. Inline code
  paths (`gateway/internal/server`) are fine for names that need no link.
- **Diagrams are Mermaid**, never images, so they can be diffed and
  reviewed. Use `flowchart`, `sequenceDiagram`, `stateDiagram-v2` and `pie`,
  which GitHub, the wiki and Obsidian all render.
- **Contracts are exact; wiki pages explain.** When the two disagree, the
  contract wins. Fix the wiki page.
- Write like the rest of the repository: short sentences, the owner, the
  gateway, no marketing.

### Mermaid pitfalls

- Quote labels that contain punctuation: `A["gateway (Go)"]`.
- Use `<br/>` for line breaks in labels.
- Do not use the bare word `end` as a node id, or put HTML links in labels.
  GitHub strips the links.
- Avoid semicolons in sequence diagram messages.
- Check a diagram in Obsidian or in the GitHub preview before merging. CI
  renders every diagram with `mmdc` and fails the PR if one does not render.

## Publish to the GitHub wiki

The GitHub wiki is a separate Git repository (`silkroad.wiki.git`).
Create its first page once in the browser (**Wiki → Create the first
page**). After that, `.github/workflows/wiki.yml` keeps it in step:

```mermaid
flowchart LR
    pr["PR touching docs/<br/>or README.md"] --> check["check job<br/>links and anchors,<br/>page names, wiki build,<br/>every Mermaid diagram renders"]
    check -- "merged to main" --> publish["publish job<br/>publish-wiki.py --push<br/>with GITHUB_TOKEN"]
    publish --> wiki["GitHub wiki"]
```

The same steps by hand:

```sh
python3 docs/publish-wiki.py --check                   # links, anchors, page names
python3 docs/publish-wiki.py --mermaid /tmp/mmd        # one .mmd per diagram, for mmdc
python3 docs/publish-wiki.py --out /tmp/wiki-preview   # dry run: write the wiki files only
python3 docs/publish-wiki.py --push                    # clone the wiki, replace, commit, push
```

The script:

- flattens `docs/**/*.md` to wiki pages named after each file, and fails if
  two files share a name;
- rewrites relative links to wiki page links (`../systems/Services.md#secrets`
  becomes `Services#secrets`), and other relative links into the repository
  to GitHub URLs;
- generates `_Sidebar.md` from the folders and each page's H1, and a
  `_Footer.md` saying the page is generated;
- leaves fenced code blocks, including Mermaid, untouched.

By hand it pushes with your own Git credentials; in CI with the workflow's
`GITHUB_TOKEN`. Agents in `cluster-main` cannot push to the wiki: it is not
one of the repositories the GitHub App serves. Edits made in the wiki's web
editor are overwritten by the next sync.
