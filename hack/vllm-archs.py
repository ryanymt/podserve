"""Print the architectures a vLLM release supports, sorted.

Usage: python3 -I hack/vllm-archs.py <path to vllm/model_executor/models/registry.py>
       python3 -I hack/vllm-archs.py --tables <path to registry.py>

Without a flag it prints the text-generation table's names, one per line
(catalog/vllm-<version>-architectures.txt). With --tables (v0.5, P07 T2) it prints `TABLE ARCH` for the
tables podserve serves from (testdata/vllm-<version>-tables.txt), which the test of
catalog/kinds.yaml checks each hand-kept name against.

It reads the dict literals with `ast` (the file is parsed, never imported or executed). vLLM's other
tables (speculative decoding, fallbacks, and so on) are left out.
"""
import ast
import sys

TABLES = {
    "text": "_TEXT_GENERATION_MODELS",
    "embedding": "_EMBEDDING_MODELS",
    "classification": "_SEQUENCE_CLASSIFICATION_MODELS",
    "multimodal": "_MULTIMODAL_MODELS",
}


def table(source: str, name: str) -> list[str]:
    tree = ast.parse(source)
    for node in tree.body:
        target = None
        if isinstance(node, ast.Assign) and len(node.targets) == 1:
            target, value = node.targets[0], node.value
        elif isinstance(node, ast.AnnAssign):
            target, value = node.target, node.value
        if isinstance(target, ast.Name) and target.id == name:
            if not isinstance(value, ast.Dict):
                raise SystemExit(f"{name} is not a dict literal")
            # A None key is a `**{...}` entry: only its own literal keys can be read.
            keys = [k.value for k in value.keys if isinstance(k, ast.Constant) and isinstance(k.value, str)]
            if name == TABLES["text"] and len(keys) != len(value.keys):
                raise SystemExit(f"{name} has a non-string key")
            return sorted(set(keys))
    raise SystemExit(f"{name} not found")


if __name__ == "__main__":
    args = sys.argv[1:]
    tables = args[:1] == ["--tables"]
    if tables:
        args = args[1:]
    if len(args) != 1:
        raise SystemExit(__doc__)
    with open(args[0], encoding="utf-8") as f:
        text = f.read()
    if tables:
        for label, name in TABLES.items():
            for arch in table(text, name):
                print(label, arch)
    else:
        for arch in table(text, TABLES["text"]):
            print(arch)
