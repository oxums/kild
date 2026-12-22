"""The checks of a configuration against its schema: the keywords, codes and messages of sdk/BEHAVIOUR.md."""

import json
import operator
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any


@dataclass(frozen=True)
class Issue:
    """A problem in a configuration. path is a JSON pointer: "/token", or "" for the whole document."""

    path: str
    message: str
    code: str = ""


def check(schema: Mapping[str, Any], value: Any) -> list[Issue]:
    """What is wrong with value; nothing when it fits the schema."""
    return _check(schema, schema, value, "")


_broken = {
    "minimum": operator.lt,
    "maximum": operator.gt,
    "exclusiveMinimum": operator.le,
    "exclusiveMaximum": operator.ge,
    "minLength": operator.lt,
    "maxLength": operator.gt,
    "minItems": operator.lt,
    "maxItems": operator.gt,
}


def _check(root: Mapping[str, Any], s: Mapping[str, Any], v: Any, path: str) -> list[Issue]:
    out: list[Issue] = []

    def bad(code: str, message: str) -> None:
        out.append(Issue(path, message, code))

    def limits(got: float, *codes: str) -> None:
        for code in codes:
            want = s.get(code)
            if want is not None and _broken[code](got, want):
                bad(code, f"{code}: got {_number(got)}, want {_number(want)}")

    if ref := s.get("$ref"):
        out += _check(root, root.get("$defs", {}).get(ref.removeprefix("#/$defs/"), {}), v, path)
    if (want := s.get("type")) is not None:
        types = [want] if isinstance(want, str) else want
        if _type(v) not in types and not ("integer" in types and _integer(v)):
            bad("type", f"got {_type(v)}, want {' or '.join(types)}")
            return out  # nothing below fits a value of another type
    if "const" in s and not _same(s["const"], v):
        bad("const", f"value must be {_show(s['const'])}")
    if "enum" in s and not any(_same(e, v) for e in s["enum"]):
        bad("enum", f"value must be {'one of ' if len(s['enum']) > 1 else ''}{', '.join(map(_show, s['enum']))}")
    match _type(v):
        case "number":
            limits(v, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum")
        case "string":
            limits(len(v), "minLength", "maxLength")
        case "array":
            limits(len(v), "minItems", "maxItems")
            for i, item in enumerate(v):
                out += _check(root, s.get("items", {}), item, f"{path}/{i}")
        case "object":
            if missing := [_show(k) for k in s.get("required", []) if k not in v]:
                bad("required", f"missing {'property' if len(missing) == 1 else 'properties'} {', '.join(missing)}")
            known, others = s.get("properties", {}), s.get("additionalProperties", True)
            if others is False and (extra := [_show(k) for k in v if k not in known]):
                bad("additionalProperties", f"additional properties {', '.join(extra)} not allowed")
            for k, item in v.items():
                sub = known.get(k, others)
                if isinstance(sub, Mapping):
                    out += _check(root, sub, item, f"{path}/{k.replace('~', '~0').replace('/', '~1')}")
    return out


def _type(v: Any) -> str:
    match v:
        case None:
            return "null"
        case bool():  # before the numbers: True is an int in Python
            return "boolean"
        case int() | float():
            return "number"
        case str():
            return "string"
        case list():
            return "array"
    return "object"


def _integer(v: Any) -> bool:
    return _type(v) == "number" and v == v // 1


def _same(a: Any, b: Any) -> bool:
    """Equal as JSON: 1 is 1.0, but not true."""
    if _type(a) != _type(b):
        return False
    if isinstance(a, list):
        return len(a) == len(b) and all(map(_same, a, b))
    if isinstance(a, dict):
        return a.keys() == b.keys() and all(_same(a[k], b[k]) for k in a)
    return bool(a == b)


def _show(v: Any) -> str:
    return f"'{v}'" if isinstance(v, str) else json.dumps(v)


def _number(n: float) -> str:
    return str(int(n) if _integer(n) else n)
