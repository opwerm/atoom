//! What a policy reads that no request of the program's own schema can have (record 0086). The Go twin is `fields.go`; both run
//! `testdata/own-schema.json`.
//!
//! Strict validation does not find all of it: `context has extra` is only false when no `extra` is declared, and what stands behind an
//! `&&` after it is not looked at. So a `forbid` on such a field would load and forbid nothing.
//!
//! cedar-policy itself says whether a field is there. For each field that a policy reads, a probe has the head of the policy and the
//! body "the request has this field". When the validator warns that the probe can never hold, no request that the head names has it.

use std::collections::BTreeSet;

use cedar_policy::{Policy, PolicyId, PolicySet, ValidationMode, ValidationWarning, Validator};
use serde_json::{Value, json};

/// A field as a policy reads it: the variable, then the names.
type Path = Vec<String>;

/// The first thing, in the order of the policy, that no request can have; `None` when there is none. `policy` is a policy or a template
/// in the JSON form of Cedar.
///
/// A condition such as `principal is User` does not narrow the requests, and neither do the values of a link. A tag is refused always:
/// its name is a value, so a name that the program never sets cannot be found when the policy loads.
pub(crate) fn unprovided(policy: &Value, validator: &Validator) -> Option<String> {
    let mut reads = Reads::default();
    for c in policy["conditions"].as_array().into_iter().flatten() {
        reads.expression(&c["body"]);
    }
    if reads.paths.is_empty() {
        return reads.other;
    }
    let head = head(policy);
    let mut probes = PolicySet::new();
    // The first probe asks nothing: when even it can never hold, the policy is for no request at all, and that is not about a field.
    let bodies = std::iter::once(json!({"Value": true})).chain(reads.paths.iter().map(has));
    for (i, body) in bodies.enumerate() {
        let mut probe = head.clone();
        probe["conditions"] = json!([{"kind": "when", "body": body}]);
        let added = Policy::from_json(Some(PolicyId::new(i.to_string())), probe)
            .ok()
            .and_then(|p| probes.add(p).ok());
        if added.is_none() {
            // Not a head that Cedar reads: strict validation gives the reason, but the field is not let through.
            return Some(i.checked_sub(1).map_or_else(
                || "a field under a head that cannot be read".to_owned(),
                |n| reads.paths[n].join("."),
            ));
        }
    }
    let result = validator.validate(&probes, ValidationMode::Strict);
    let never: BTreeSet<usize> = result
        .validation_warnings()
        .filter_map(|w| match w {
            ValidationWarning::ImpossiblePolicy(w) => w.policy_id().to_string().parse().ok(),
            _ => None,
        })
        .collect();
    if never.contains(&0) {
        return None;
    }
    never
        .first()
        .map(|i| reads.paths[i - 1].join("."))
        .or(reads.other)
}

/// The head of a policy without the slots of a template: a slot names no type.
fn head(policy: &Value) -> Value {
    let mut head = json!({"effect": "permit"});
    for part in ["principal", "action", "resource"] {
        let mut scope = policy[part].clone();
        if scope.get("slot").is_some() {
            scope = json!({"op": "All"});
        } else if scope.pointer("/in/slot").is_some()
            && let Some(m) = scope.as_object_mut()
        {
            m.remove("in");
        }
        head[part] = scope;
    }
    head
}

/// `v has a && v.a has b && ...` for the path `v.a.b`.
fn has(path: &Path) -> Value {
    let mut at = json!({"Var": path[0]});
    let mut all: Option<Value> = None;
    for name in &path[1..] {
        let one = json!({"has": {"left": at, "attr": name}});
        at = json!({".": {"left": at, "attr": name}});
        all = Some(match all {
            None => one,
            Some(before) => json!({"&&": {"left": before, "right": one}}),
        });
    }
    all.unwrap_or(json!({"Value": true}))
}

/// What the conditions of a policy read.
#[derive(Default)]
struct Reads {
    paths: Vec<Path>,
    /// The first read that is not a field of principal, resource or context: a tag, or a field of something else.
    other: Option<String>,
}

impl Reads {
    /// Walks an expression in the JSON form of Cedar: an object of one member, the operator, with its operands.
    fn expression(&mut self, e: &Value) {
        let Some((op, of)) = e.as_object().and_then(|m| m.iter().next()) else {
            return;
        };
        match op.as_str() {
            "Value" | "Var" | "Slot" | "Unknown" => {}
            "." | "has" => {
                // `x has a.b.c` has the names in a list: each is a test of its own, in this order.
                let attr = &of["attr"];
                let names: Vec<&str> = attr
                    .as_array()
                    .map_or_else(|| vec![attr], |a| a.iter().collect())
                    .into_iter()
                    .filter_map(Value::as_str)
                    .collect();
                if let Some(mut path) = path_of(&of["left"]) {
                    for name in &names {
                        path.push((*name).to_owned());
                        if !self.paths.contains(&path) {
                            self.paths.push(path.clone());
                        }
                    }
                } else {
                    self.other(format!(
                        "the field {} of something other than principal, resource or context",
                        names.first().unwrap_or(&"")
                    ));
                    self.expression(&of["left"]);
                }
                if names.is_empty() {
                    self.other("a field whose name cannot be read".to_owned());
                }
            }
            "getTag" | "hasTag" => {
                self.other("a tag".to_owned());
                self.expression(&of["left"]);
                self.expression(&of["right"]);
            }
            // The names of a record are the policy's own.
            "Record" => of
                .as_object()
                .into_iter()
                .flat_map(|m| m.values())
                .for_each(|x| self.expression(x)),
            _ => match of {
                // A set, and the arguments of an extension function.
                Value::Array(a) => a.iter().for_each(|x| self.expression(x)),
                _ => ["left", "right", "arg", "if", "then", "else", "in"]
                    .iter()
                    .filter_map(|k| of.get(k))
                    .for_each(|x| self.expression(x)),
            },
        }
    }

    fn other(&mut self, what: String) {
        self.other.get_or_insert(what);
    }
}

/// The path of a chain of fields that begins at a variable.
fn path_of(e: &Value) -> Option<Path> {
    if let Some(v) = e.get("Var").and_then(Value::as_str) {
        return Some(vec![v.to_owned()]);
    }
    let of = e.get(".")?;
    let mut path = path_of(&of["left"])?;
    path.push(of["attr"].as_str()?.to_owned());
    Some(path)
}
