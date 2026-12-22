//! The checks of a configuration against its JSON Schema: the keywords and the words of
//! sdk/BEHAVIOUR.md. The host checks the whole schema before.

use serde_json::{Value, json};

use crate::Issue;

/// The configuration as JSON; an empty one is `{}`.
pub(crate) fn parse(config: &[u8]) -> Result<Value, Issue> {
    if config.trim_ascii().is_empty() {
        return Ok(json!({}));
    }
    let mut v = serde_json::from_slice(config).map_err(|e| Issue::new("", format!("config is not valid JSON: {e}"), "json"))?;
    whole(&mut v);
    Ok(v)
}

/// 2.0 is an integer for the schema, and must be one for serde too.
fn whole(v: &mut Value) {
    match v {
        Value::Array(a) => a.iter_mut().for_each(whole),
        Value::Object(o) => o.values_mut().for_each(whole),
        Value::Number(n) if n.is_f64() => {
            if let Some(f) = n.as_f64().filter(|f| f.fract() == 0.0 && f.abs() < 9e15) {
                *v = json!(f as i64);
            }
        }
        _ => {}
    }
}

/// The problems of `config`; a missing schema (null) takes any object.
pub(crate) fn check(schema: &Value, config: &Value) -> Vec<Issue> {
    let any = json!({"type": "object"});
    let root = if schema.is_null() { &any } else { schema };
    let mut out = Vec::new();
    walk(root, root, config, "", &mut out);
    out
}

fn walk(root: &Value, s: &Value, v: &Value, path: &str, out: &mut Vec<Issue>) {
    if let Some(target) = s["$ref"].as_str().and_then(|r| r.strip_prefix("#/$defs/")).and_then(|name| root["$defs"].get(name)) {
        walk(root, target, v, path, out);
    }
    let mut add = |code: &str, message: String| out.push(Issue::new(path, message, code));

    let got = match v {
        Value::Null => "null",
        Value::Bool(_) => "boolean",
        Value::Number(_) => "number",
        Value::String(_) => "string",
        Value::Array(_) => "array",
        Value::Object(_) => "object",
    };
    let want: Vec<&str> = match &s["type"] {
        Value::Array(types) => types.iter().filter_map(Value::as_str).collect(),
        one => one.as_str().into_iter().collect(),
    };
    let integer = v.as_f64().is_some_and(|f| f.fract() == 0.0);
    if !want.is_empty() && !want.iter().any(|&w| w == got || w == "integer" && integer) {
        return add("type", format!("got {got}, want {}", want.join(" or ")));
    }
    if let Some(c) = s.get("const").filter(|c| *c != v) {
        add("const", format!("value must be {}", show(c)));
    }
    if let Some(values) = s["enum"].as_array().filter(|e| !e.contains(v)) {
        let one_of = if values.len() == 1 { "" } else { "one of " };
        add("enum", format!("value must be {one_of}{}", list(values)));
    }

    type Bad = fn(f64, f64) -> bool;
    let mut limit = |code: &str, got: f64, bad: Bad| {
        if let Some(want) = s[code].as_f64().filter(|want| bad(got, *want)) {
            add(code, format!("{code}: got {got}, want {want}"));
        }
    };
    let (less, more): (Bad, Bad) = (|got, want| got < want, |got, want| got > want);
    match v {
        Value::Number(n) => {
            let n = n.as_f64().unwrap_or_default();
            limit("minimum", n, less);
            limit("maximum", n, more);
            limit("exclusiveMinimum", n, |got, want| got <= want);
            limit("exclusiveMaximum", n, |got, want| got >= want);
        }
        Value::String(text) => {
            let n = text.chars().count() as f64;
            limit("minLength", n, less);
            limit("maxLength", n, more);
        }
        Value::Array(items) => {
            limit("minItems", items.len() as f64, less);
            limit("maxItems", items.len() as f64, more);
            for (i, item) in items.iter().enumerate() {
                walk(root, &s["items"], item, &format!("{path}/{i}"), out);
            }
        }
        Value::Object(fields) => {
            let missing: Vec<&Value> =
                s["required"].as_array().into_iter().flatten().filter(|r| !fields.contains_key(r.as_str().unwrap_or_default())).collect();
            if !missing.is_empty() {
                add("required", format!("missing {} {}", if missing.len() == 1 { "property" } else { "properties" }, list(missing)));
            }
            let (known, more) = (&s["properties"], &s["additionalProperties"]);
            let extra: Vec<Value> = fields.keys().filter(|k| known.get(k).is_none()).map(|k| json!(k)).collect();
            if *more == false && !extra.is_empty() {
                add("additionalProperties", format!("additional properties {} not allowed", list(&extra)));
            }
            for (k, field) in fields {
                walk(root, known.get(k).unwrap_or(more), field, &format!("{path}/{}", k.replace('~', "~0").replace('/', "~1")), out);
            }
        }
        _ => {}
    }
}

fn show(v: &Value) -> String {
    v.as_str().map_or_else(|| v.to_string(), |s| format!("'{s}'"))
}

fn list<'a>(values: impl IntoIterator<Item = &'a Value>) -> String {
    values.into_iter().map(show).collect::<Vec<_>>().join(", ")
}

#[cfg(test)]
mod tests {
    use super::*;

    fn problems(schema: &Value, config: &str) -> Vec<String> {
        let found = match parse(config.as_bytes()) {
            Ok(v) => check(schema, &v),
            Err(e) => vec![e],
        };
        found.iter().map(|i| format!("{} {} {}", i.path, i.code, i.message)).collect()
    }

    #[test]
    fn says_what_the_other_sdks_say() {
        let schema = json!({
            "type": "object", "additionalProperties": false, "required": ["name", "zone"], "$defs": {"port": {"type": "integer", "minimum": 1, "maximum": 65535}},
            "properties": {
                "name": {"type": "string", "minLength": 2, "maxLength": 3}, "zone": {"enum": ["a", "b", 3]}, "only": {"enum": ["a"]}, "const": {"const": "a"},
                "port": {"$ref": "#/$defs/port"}, "ratio": {"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 1.5}, "maybe": {"type": ["string", "null"]},
                "tags": {"type": "array", "minItems": 1, "maxItems": 2, "items": {"type": "string"}},
                "a/b~c": {"type": "object", "additionalProperties": {"type": "boolean"}}
            }
        });
        for (config, want) in [
            (r#"{"name":"ok","zone":"a"}"#, vec![]),
            ("", vec![" required missing properties 'name', 'zone'"]),
            (r#"{"name":"ok"}"#, vec![" required missing property 'zone'"]),
            (r#"{"name":"ok","zone":3,"foo":1}"#, vec![" additionalProperties additional properties 'foo' not allowed"]),
            (
                r#"{"name":"ok","zone":"c","only":1,"const":"b"}"#,
                vec!["/const const value must be 'a'", "/only enum value must be 'a'", "/zone enum value must be one of 'a', 'b', 3"],
            ),
            (r#"{"name":"é","zone":"a"}"#, vec!["/name minLength minLength: got 1, want 2"]),
            (r#"{"name":"éééé","zone":"a"}"#, vec!["/name maxLength maxLength: got 4, want 3"]),
            (r#"{"name":"ééé","zone":"a","port":2.0}"#, vec![]),
            (r#"{"name":"ok","zone":"a","port":1.5}"#, vec!["/port type got number, want integer"]),
            (r#"{"name":"ok","zone":"a","port":65536}"#, vec!["/port maximum maximum: got 65536, want 65535"]),
            (r#"{"name":"ok","zone":"a","port":0}"#, vec!["/port minimum minimum: got 0, want 1"]),
            (r#"{"name":"ok","zone":"a","ratio":0}"#, vec!["/ratio exclusiveMinimum exclusiveMinimum: got 0, want 0"]),
            (r#"{"name":"ok","zone":"a","ratio":1.5}"#, vec!["/ratio exclusiveMaximum exclusiveMaximum: got 1.5, want 1.5"]),
            (r#"{"name":"ok","zone":"a","maybe":1}"#, vec!["/maybe type got number, want string or null"]),
            (r#"{"name":"ok","zone":"a","tags":[]}"#, vec!["/tags minItems minItems: got 0, want 1"]),
            (r#"{"name":"ok","zone":"a","tags":["a",1,"c"]}"#, vec!["/tags maxItems maxItems: got 3, want 2", "/tags/1 type got number, want string"]),
            (r#"{"name":"ok","zone":"a","a/b~c":{"x":1}}"#, vec!["/a~1b~0c/x type got number, want boolean"]),
            ("[]", vec![" type got array, want object"]),
            ("null", vec![" type got null, want object"]),
            ("{", vec![" json config is not valid JSON: EOF while parsing an object at line 1 column 1"]),
        ] {
            assert_eq!(problems(&schema, config), want, "{config}");
        }
        assert_eq!(problems(&Value::Null, "3"), [" type got number, want object"]);
    }

    #[test]
    fn whole_numbers_fit_integers() {
        assert_eq!(parse(br#"{"a":[2.0,1.5,1e300]}"#).unwrap(), json!({"a": [2, 1.5, 1e300]}));
    }
}
