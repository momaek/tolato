#!/usr/bin/env python3
"""Docs must not point at code or files that no longer exist.

Checks every tracked Markdown file:
  - relative links [text](path) resolve to a file in the repo;
  - `backticked/paths.ext` naming a source file match some tracked file
    (by suffix, so `handler/router.go` is fine).
Prose that describes removed code is the most common way agent-facing docs rot.
"""
import os
import re
import subprocess
import sys

root = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip()
os.chdir(root)
tracked = subprocess.check_output(["git", "ls-files"], text=True).split()
tracked_set = set(tracked)
docs = [f for f in tracked if f.endswith(".md")]

link_re = re.compile(r"\]\(([^)#\s]+)(?:#[^)]*)?\)")
code_re = re.compile(r"`([\w./-]+/[\w.-]+\.(?:go|ts|vue|sql|ya?ml|sh|json|mjs|py))(?::\d+(?:-\d+)?)?`")
errors = []
for doc in docs:
    base = os.path.dirname(doc)
    text = open(doc, encoding="utf-8").read()
    for target in link_re.findall(text):
        if re.match(r"^[a-z]+:", target):  # http:, mailto:, …
            continue
        path = os.path.normpath(os.path.join(base, target))
        if path not in tracked_set and not any(t.startswith(path + "/") for t in tracked):
            errors.append(f"{doc}: link to {target} does not resolve")
    for ref in code_re.findall(text):
        if not any(t == ref or t.endswith("/" + ref) for t in tracked):
            errors.append(f"{doc}: `{ref}` matches no file in the repo")

if errors:
    print("\n".join(errors))
    print(f"\n{len(errors)} stale reference(s) in docs")
    sys.exit(1)
print(f"doc refs ok ({len(docs)} markdown files)")
