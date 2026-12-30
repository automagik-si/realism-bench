#!/usr/bin/env python3
"""Prints the notices that stand inside single source files of the program for GOOS and GOARCH.

Go's own library and some modules contain work of others, whose notice is a comment in the file and
not in the license of the whole. Every such comment of a file that is compiled in is printed once."""
import json
import os
import re
import subprocess

COMMENT = re.compile(r"(?:^[ \t]*//[^\n]*\n)+|/\*.*?\*/", re.M | re.S)
NOTICE = re.compile(r"copyright|public domain|licensed under", re.I)
OF_THE_WHOLE = re.compile(r"copyright[^\n]*The Go Authors[^\n]*", re.I)  # its license is printed on its own

env = dict(os.environ, CGO_ENABLED="0")
command = ["go", "list", "-deps", "-json=ImportPath,Dir,Module,GoFiles,SFiles", "./cmd/realism-bench"]
packages = subprocess.run(command, env=env, check=True, capture_output=True, text=True).stdout
notices, decoder = {}, json.JSONDecoder()
while packages := packages.lstrip():
    package, end = decoder.raw_decode(packages)
    packages = packages[end:]
    if (package.get("Module") or {}).get("Main"):
        continue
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
