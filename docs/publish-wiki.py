#!/usr/bin/env python3
"""Mirror docs/ into the repository's GitHub wiki.

docs/ is the source of truth (reviewed in pull requests, opened as an
Obsidian vault). The wiki is a generated, flat copy:

- every docs/**/*.md becomes a wiki page named after its file (Home.md is
  the wiki's home page); two files with the same name are an error;
- relative links to other docs pages become wiki links
  (../systems/Services.md#secrets -> Services#secrets); relative links to
  other files in the repository become GitHub URLs on the default branch;
- _Sidebar.md and _Footer.md are generated;
- fenced code blocks (Mermaid included) are copied unchanged.

Usage:
  python3 docs/publish-wiki.py --out DIR   write the wiki pages to DIR only
  python3 docs/publish-wiki.py --push      clone the wiki, replace its pages,
                                           commit and push (your git credentials)

The wiki repository exists only after its first page has been created in
the browser (Wiki -> Create the first page).
"""

import argparse
import os
import posixpath
import re
import subprocess
import sys
import tempfile

DOCS = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(DOCS)

# Sidebar sections, in order: (folder relative to docs/, heading).
SECTIONS = [
    ("architecture", "Architecture"),
    ("systems", "Systems"),
    ("reference", "Reference"),
    ("", "Contracts"),
]

LINK = re.compile(r"(!?\[[^\]]*\]\()([^)\s]+)((?:\s+\"[^\"]*\")?\))")
FENCE = re.compile(r"^\s*(```|~~~)")


def git(*args, cwd=ROOT):
    return subprocess.run(
        ["git", *args], cwd=cwd, check=True, capture_output=True, text=True
    ).stdout.strip()


def github_repo():
    """owner/name from the origin remote."""
    url = git("remote", "get-url", "origin")
    m = re.search(r"github\.com[:/]([^/]+/[^/]+?)(?:\.git)?/?$", url)
    if not m:
        sys.exit(f"origin is not a GitHub repository: {url}")
    return m.group(1)


def collect_pages():
    """Map wiki page name -> path relative to docs/, for every Markdown file."""
    pages = {}
    for dirpath, dirnames, filenames in os.walk(DOCS):
        dirnames[:] = sorted(d for d in dirnames if not d.startswith("."))
        for f in sorted(filenames):
            if not f.endswith(".md"):
                continue
            rel = os.path.relpath(os.path.join(dirpath, f), DOCS).replace(os.sep, "/")
            name = f[:-3]
            if name in pages:
                sys.exit(f"two pages would both be '{name}' in the wiki: {pages[name]} and {rel}")
            pages[name] = rel
    if "Home" not in pages:
        sys.exit("docs/Home.md is missing; the wiki needs a home page")
    return pages


def rewrite_target(target, src_rel, by_path, blob_base):
    """Rewrite one link target found in the page at docs/<src_rel>."""
    if re.match(r"^[a-zA-Z][a-zA-Z0-9+.-]*:", target) or target.startswith("#"):
        return target  # absolute URL, mailto:, or an anchor on the same page
    path, sep, anchor = target.partition("#")
    if not path:
        return target
    resolved = posixpath.normpath(posixpath.join(posixpath.dirname(src_rel), path))
    if resolved in by_path:
        return by_path[resolved] + sep + anchor
    repo_path = posixpath.normpath(posixpath.join("docs", resolved))
    if repo_path.startswith("../"):
        return target  # outside the repository; leave it alone
    return f"{blob_base}/{repo_path}" + sep + anchor


def convert(text, src_rel, by_path, blob_base):
    out, in_fence = [], False
    for line in text.splitlines(keepends=True):
        if FENCE.match(line):
            in_fence = not in_fence
            out.append(line)
            continue
        if in_fence:
            out.append(line)
            continue
        out.append(
            LINK.sub(
                lambda m: m.group(1) + rewrite_target(m.group(2), src_rel, by_path, blob_base) + m.group(3),
                line,
            )
        )
    return "".join(out)


def title_of(path):
    with open(path, encoding="utf-8") as f:
        for line in f:
            if line.startswith("# "):
                return line[2:].strip()
    return os.path.basename(path)[:-3].replace("-", " ")


def sidebar(pages):
    lines = ["**[Home](Home)**", ""]
    for folder, heading in SECTIONS:
        entries = [
            (title_of(os.path.join(DOCS, rel)), name)
            for name, rel in pages.items()
            if posixpath.dirname(rel) == folder and name != "Home"
        ]
        if not entries:
            continue
        lines.append(f"**{heading}**")
        lines.append("")
        lines += [f"- [{t}]({n})" for t, n in sorted(entries)]
        lines.append("")
    return "\n".join(lines)


def build(out_dir, repo, branch):
    pages = collect_pages()
    by_path = {rel: name for name, rel in pages.items()}
    blob_base = f"https://github.com/{repo}/blob/{branch}"
    for name, rel in pages.items():
        with open(os.path.join(DOCS, rel), encoding="utf-8") as f:
            text = f.read()
        with open(os.path.join(out_dir, name + ".md"), "w", encoding="utf-8") as f:
            f.write(convert(text, rel, by_path, blob_base))
    with open(os.path.join(out_dir, "_Sidebar.md"), "w", encoding="utf-8") as f:
        f.write(sidebar(pages))
    with open(os.path.join(out_dir, "_Footer.md"), "w", encoding="utf-8") as f:
        f.write(
            f"Generated from [`docs/`]({blob_base}/docs) by `docs/publish-wiki.py`. "
            "Edit the files there, not this wiki.\n"
        )
    return len(pages)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    mode = ap.add_mutually_exclusive_group(required=True)
    mode.add_argument("--out", help="write the wiki pages to this directory (created if missing)")
    mode.add_argument("--push", action="store_true", help="clone the wiki, replace its pages, commit and push")
    ap.add_argument("--branch", default="main", help="branch source links point to (default main)")
    args = ap.parse_args()

    repo = github_repo()

    if args.out:
        os.makedirs(args.out, exist_ok=True)
        n = build(args.out, repo, args.branch)
        print(f"wrote {n} pages, _Sidebar.md and _Footer.md to {args.out}")
        return

    rev = git("rev-parse", "--short", "HEAD")
    with tempfile.TemporaryDirectory() as tmp:
        wiki = os.path.join(tmp, "wiki")
        url = f"https://github.com/{repo}.wiki.git"
        try:
            git("clone", "--depth", "1", url, wiki, cwd=tmp)
        except subprocess.CalledProcessError as e:
            sys.exit(f"cannot clone {url}: {e.stderr.strip()}\n"
                     "Create the first wiki page in the browser, and check your git credentials.")
        # Replace every page; keep the wiki's .git and any non-Markdown files.
        for f in os.listdir(wiki):
            if f.endswith(".md"):
                os.remove(os.path.join(wiki, f))
        n = build(wiki, repo, args.branch)
        git("add", "-A", cwd=wiki)
        if not git("status", "--porcelain", cwd=wiki):
            print("wiki already up to date")
            return
        git("commit", "-m", f"Sync from docs/ at {rev}", cwd=wiki)
        git("push", cwd=wiki)
        print(f"pushed {n} pages to {url}")


if __name__ == "__main__":
    main()
