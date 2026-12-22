import json

import pytest

from kild_component import Issue
from kild_component.schema import check


@pytest.mark.parametrize(
    ("schema", "value", "want"),
    [
        ({"type": "integer"}, "2.0", []),
        ({"type": "integer"}, "2.5", [("", "type", "got number, want integer")]),
        ({"type": "integer"}, "true", [("", "type", "got boolean, want integer")]),
        ({"type": "integer"}, "1e999", [("", "type", "got number, want integer")]),
        ({"type": ["string", "null"]}, "[]", [("", "type", "got array, want string or null")]),
        ({"type": "string"}, "null", [("", "type", "got null, want string")]),
        ({"enum": [1, "a"]}, "true", [("", "enum", "value must be one of 1, 'a'")]),
        ({"enum": [1]}, "1.0", []),
        ({"enum": ["a"]}, '"b"', [("", "enum", "value must be 'a'")]),
        ({"const": [1, {"a": False}]}, '[1, {"a": 0}]', [("", "const", 'value must be [1, {"a": false}]')]),
        ({"minimum": 1.5}, "1", [("", "minimum", "minimum: got 1, want 1.5")]),
        ({"minimum": 1}, "0.0", [("", "minimum", "minimum: got 0, want 1")]),
        ({"maximum": 65535}, "65536", [("", "maximum", "maximum: got 65536, want 65535")]),
        ({"maximum": 1e6}, "1e20", [("", "maximum", "maximum: got 100000000000000000000, want 1000000")]),
        ({"exclusiveMaximum": 2}, "2", [("", "exclusiveMaximum", "exclusiveMaximum: got 2, want 2")]),
        ({"maxLength": 1}, '"\U0001f600"', []),
        ({"minLength": 2}, '"\U0001f600"', [("", "minLength", "minLength: got 1, want 2")]),
        ({"minItems": 2}, "[1]", [("", "minItems", "minItems: got 1, want 2")]),
        ({"items": {"type": "string"}}, '["a", 1]', [("/1", "type", "got number, want string")]),
        ({"required": ["b", "a", "c"]}, '{"a": 1}', [("", "required", "missing properties 'b', 'c'")]),
        ({"additionalProperties": False}, '{"x": 1}', [("", "additionalProperties", "additional properties 'x' not allowed")]),
        ({"additionalProperties": {"type": "string"}}, '{"x": 1}', [("/x", "type", "got number, want string")]),
        ({"properties": {"a/b~c": {"type": "string"}}}, '{"a/b~c": 1}', [("/a~1b~0c", "type", "got number, want string")]),
        ({"$ref": "#/$defs/p", "$defs": {"p": {"maximum": 9}}}, "10", [("", "maximum", "maximum: got 10, want 9")]),
        # A value of the wrong type gets no further checks.
        ({"type": "string", "enum": ["a"]}, "1", [("", "type", "got number, want string")]),
    ],
)
def test_check(schema: dict[str, object], value: str, want: list[tuple[str, str, str]]) -> None:
    assert check(schema, json.loads(value)) == [Issue(path, message, code) for path, code, message in want]
