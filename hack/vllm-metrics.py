"""Print the Prometheus series names a vLLM release exposes, one per line, sorted.

Usage: python3 -I hack/vllm-metrics.py <path to vllm/v1/metrics/loggers.py>

Parses the file with `ast` (never imports or executes it). It finds every call to
`self._gauge_cls(...)`, `self._counter_cls(...)` or `self._histogram_cls(...)` with a literal
`name="vllm:..."`, and prints the names Prometheus actually exposes for that metric type:
- gauge:     the name as declared
- counter:   the name with `_total` (prometheus_client appends it unless the name already ends so)
             and `_created` (the series start time)
- histogram: the name with `_bucket`, `_sum`, `_count` and `_created`
A gauge whose name is a variable counts when the same function assigns that variable a literal "vllm:..."
(vllm:cache_config_info, an info metric made as a gauge).
Dashboards must query these exposed names, not the declared ones.
"""
import ast
import sys

SUFFIXES = {
    "_gauge_cls": ("",),
    "_counter_cls": ("_total", "_created"),
    "_histogram_cls": ("_bucket", "_sum", "_count", "_created"),
}


def assigned_gauges(func: ast.FunctionDef) -> set[str]:
    values, used = {}, set()
    for node in ast.walk(func):
        if isinstance(node, ast.Assign) and isinstance(node.value, ast.Constant) and isinstance(node.value.value, str):
            for target in node.targets:
                if isinstance(target, ast.Name) and node.value.value.startswith("vllm:"):
                    values.setdefault(target.id, set()).add(node.value.value)
        if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == "_gauge_cls":
            used |= {kw.value.id for kw in node.keywords if kw.arg == "name" and isinstance(kw.value, ast.Name)}
    return {name for variable in used for name in values.get(variable, ())}


def exposed_names(source: str) -> list[str]:
    names = set()
    tree = ast.parse(source)
    for func in ast.walk(tree):
        if isinstance(func, ast.FunctionDef):
            names |= assigned_gauges(func)
    for node in ast.walk(tree):
        if not (isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute)):
            continue
        kind = node.func.attr
        if kind not in SUFFIXES:
            continue
        for kw in node.keywords:
            if kw.arg == "name" and isinstance(kw.value, ast.Constant) and isinstance(kw.value.value, str):
                name = kw.value.value
                if not name.startswith("vllm:"):
                    continue
                base = name
                if kind == "_counter_cls" and base.endswith("_total"):
                    base = base[: -len("_total")]  # prometheus_client strips it, then re-adds it
                for suffix in SUFFIXES[kind]:
                    names.add(base + suffix)
    if not names:
        raise SystemExit("no vllm: metrics found")
    return sorted(names)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(__doc__)
    with open(sys.argv[1], encoding="utf-8") as f:
        for name in exposed_names(f.read()):
            print(name)
