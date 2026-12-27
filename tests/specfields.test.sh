#!/usr/bin/env bash
# The field tables of ModelService and Adapter in docs/design/modelservice.md are hand-written. This
# checks each against its generated CRD (`go run ./hack/specfields`, design-vs-code pair C1): the same paths, the same
# types (Go names in the doc: int32 = integer, bool = boolean), and the same defaults. A default
# written in backticks must equal the CRD's default (a trailing "(choose)" note is ignored); one
# written in prose, such as "(required)" or "the repo id `ORG/MODEL`", means the CRD has none.
set -euo pipefail
cd "$(dirname "$0")/.."
extract=$(go run ./hack/specfields)
python3 -I - "docs/design/modelservice.md" <<PY
import re, sys
doc = open(sys.argv[1]).read()
blocks = {b.split()[0]: b.split("<!-- specfields:end -->", 1)[0] for b in doc.split("<!-- specfields:begin ")[1:]}
def rows(text):
    out = {}
    for line in text.splitlines():
        cells = [c.strip() for c in line.strip().strip("|").split("|")]
        if len(cells) >= 3 and cells[0].startswith("\`spec."):
            out[cells[0].strip("\`")] = (cells[1], cells[2])
    return out
tables = {t.split()[0]: rows(t) for t in ("\n" + """$extract""").split("\n## ")[1:]}
types = {"int32": "integer", "bool": "boolean"}
errs = []
if set(tables) != set(blocks) or set(tables) != {"ModelService", "Adapter"}:
    errs.append(f"kinds: {sorted(tables)} from the CRDs, {sorted(blocks)} in the document")
for kind in sorted(set(tables) & set(blocks)):
    code, want = tables[kind], rows(blocks[kind])
    for path in sorted(set(code) | set(want)):
        at = f"{kind} {path}"
        if path not in want: errs.append(f"{at}: in the CRD, missing from the table"); continue
        if path not in code: errs.append(f"{at}: in the table, missing from the CRD"); continue
        dt, dd = want[path]; ct, cd = code[path]
        if types.get(dt, dt) != ct: errs.append(f"{at}: type {dt} in the table, {ct} in the CRD")
        m = re.fullmatch(r"\`([^\`]*)\`(?: \(choose\))?", dd)
        expect = m.group(1) if m else ""
        if expect != cd: errs.append(f"{at}: default {dd!r} in the table, {cd!r} in the CRD")
for e in errs: print("specfields:", e)
if errs: sys.exit(1)
print(f"specfields: ok ({', '.join(f'{k} {len(t)} fields' for k, t in tables.items())})")
PY
