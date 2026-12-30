#!/usr/bin/env python3
"""Prints the notices that stand inside single source files of the program for GOOS and GOARCH.

Go's own library and some modules contain work of others, whose notice is a comment in the file and
not in the license of the whole. Every such comment of a file that is compiled in is printed once.
Embedded files have no such comments: somebody must look at them, and their notice is in npm/go-notices.txt."""
import json
import os
import re
import subprocess

COMMENT = re.compile(r"(?:^[ \t]*//[^\n]*\n)+|/\*.*?\*/", re.M | re.S)
NOTICE = re.compile(r"copyright|public domain|licen[cs]e", re.I)
# The license of Go is printed on its own.
OF_THE_WHOLE = re.compile(r"copyright[^\n]*The Go Authors[^\n]*|use of this source code[^\n]*\n[^\n]*license[^\n]*", re.I)
EMBEDS = {"github.com/santhosh-tekuri/jsonschema/v6"}

env = dict(os.environ, CGO_ENABLED="0")
command = ["go", "list", "-deps", "-json=ImportPath,Dir,Module,GoFiles,SFiles,EmbedFiles", "./cmd/realism-bench"]
packages = subprocess.run(command, env=env, check=True, capture_output=True, text=True).stdout
notices, decoder = {}, json.JSONDecoder()
while packages := packages.lstrip():
    package, end = decoder.raw_decode(packages)
    packages = packages[end:]
    if (package.get("Module") or {}).get("Main"):
        continue
    if package.get("EmbedFiles") and package["ImportPath"] not in EMBEDS:
        raise SystemExit(f"{package['ImportPath']} embeds files: find out whose they are, see npm/go-notices.txt")
    for name in package.get("GoFiles", []) + package.get("SFiles", []):
        with open(os.path.join(package["Dir"], name), encoding="utf-8", errors="replace") as file:
            for comment in COMMENT.findall(file.read()):
                if NOTICE.search(OF_THE_WHOLE.sub("", comment)):
                    lines = (re.sub(r"^\s*//\s?|^/\*|\*/$", "", line).rstrip() for line in comment.strip().split("\n"))
                    notices.setdefault("\n".join(lines).strip("\n"), []).append(f"{package['ImportPath']}/{name}")
if not notices:
    raise SystemExit("no notice was found in any source file, so the search is broken")
for text, files in notices.items():
    print(f"\n{'-' * 80}\n{', '.join(files)}\n\n{text}")
