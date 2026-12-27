//! A program that brings its own schema (record 0086): the same file the Go package runs (fields_test.go).

use std::collections::BTreeMap;

use atoom_policy::{Answer, Bundle, Class, Link, Set, uid};
use serde_json::{Value, json};

fn vectors() -> Value {
    let path = format!("{}/testdata/own-schema.json", env!("CARGO_MANIFEST_DIR"));
    serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap()
}

fn s(v: &Value) -> &str {
    v.as_str().unwrap()
}

fn rules(policies: &[(&str, &str)]) -> Bundle {
    Bundle {
        policies: policies
            .iter()
            .map(|(id, text)| ((*id).to_owned(), (*text).to_owned()))
            .collect(),
        ..Bundle::default()
    }
}

#[test]
fn a_field_that_the_program_does_not_provide_is_refused() {
    let v = vectors();
    let cases = v["refused"].as_array().unwrap();
    assert!(cases.len() >= 20);
    for c in cases {
        let b = rules(&[
            ("fine", "permit (principal, action, resource);"),
            ("rule", s(&c["policy"])),
        ]);
        let f = Set::compile_with(&b, s(&v["schema"])).expect_err(s(&c["policy"]));
        let want = format!(
            "reads or tests {}, which the program does not provide",
            s(&c["reads"])
        );
        assert_eq!(
            (f.class, f.id.as_str(), f.rule.as_ref()),
            (Class::Validation, "rule", want.as_str()),
            "{}",
            c["policy"]
        );
    }
}

#[test]
fn what_the_program_provides_is_loaded() {
    let v = vectors();
    let cases = v["loaded"].as_array().unwrap();
    assert!(cases.len() >= 10);
    for c in cases {
        if let Err(f) = Set::compile_with(&rules(&[("rule", s(c))]), s(&v["schema"])) {
            panic!("{c}: {f}");
        }
    }
}

#[test]
fn a_forbid_on_a_field_that_only_the_file_declares() {
    let v = vectors();
    let own = s(&v["schema"]);
    let mut b = rules(&[
        ("all", "permit (principal, action, resource);"),
        (
            "secret",
            "forbid (principal, action, resource) when { context has secret && context.secret };",
        ),
    ]);
    b.schema = own.replacen("client?: String", "client?: String, secret?: Bool", 1);
    assert!(
        read(&Set::compile(&b).unwrap(), "f").allow,
        "it forbids now: the reason for the option is gone"
    );
    let f = Set::compile_with(&b, own).unwrap_err();
    assert_eq!((f.class, f.id.as_str()), (Class::Validation, "secret"));
    let f = Set::compile_with(&rules(&[]), "entity {").unwrap_err();
    assert_eq!(f.class, Class::Schema);
}

fn read(set: &Set, folder: &str) -> atoom_policy::Decision {
    let action = uid("Action", "read").unwrap();
    let entities = set
        .entities_from_json(json!([
            {"uid": {"type": "User", "id": "a"}, "attrs": {"email": "a"}, "parents": []},
            {"uid": {"type": "Folder", "id": folder}, "attrs": {"name": folder, "owner": {"__entity": {"type": "User", "id": "a"}}}, "parents": []},
        ]))
        .unwrap();
    let context = set.context_from_json(&action, json!({"hour": 9})).unwrap();
    set.decide(
        uid("User", "a").unwrap(),
        action,
        uid("Folder", folder).unwrap(),
        context,
        &entities,
    )
    .unwrap()
}

#[test]
fn the_three_answers() {
    let v = vectors();
    let b = Bundle {
        policies: serde_json::from_value::<BTreeMap<String, String>>(
            v["answers"]["policies"].clone(),
        )
        .unwrap(),
        ..Bundle::default()
    };
    let set = Set::compile_with(&b, s(&v["schema"])).unwrap();
    let cases = v["answers"]["cases"].as_array().unwrap();
    assert!(cases.len() >= 6);
    for c in cases {
        let d = read(&set, s(&c["folder"]));
        let answer = match d.answer {
            Answer::Forbidden => "forbidden",
            Answer::NothingSaid => "nothing said",
            Answer::Allowed => "allowed",
        };
        assert_eq!(
            (d.allow, answer),
            (c["allow"].as_bool().unwrap(), s(&c["answer"])),
            "{c}"
        );
    }
    assert_eq!(Answer::default(), Answer::Forbidden);
}

/// Templates are the Rust engine's only: a template is held to the fields as a policy is, whatever its slots.
#[test]
fn a_template_is_held_to_the_fields_too() {
    let v = vectors();
    let of = |text: &str| {
        let mut b = rules(&[]);
        b.templates.insert("tpl".to_owned(), text.to_owned());
        b.links.push(Link {
            id: "link".to_owned(),
            template: "tpl".to_owned(),
            values: BTreeMap::from([(
                "?principal".to_owned(),
                atoom_policy::EntityRef {
                    ty: "User".to_owned(),
                    id: "a".to_owned(),
                },
            )]),
        });
        Set::compile_with(&b, s(&v["schema"])).map(|s| s.policy_ids().to_vec())
    };
    assert_eq!(
        of("permit (principal == ?principal, action, resource) when { principal has email };"),
        Ok(vec!["link".to_owned()])
    );
    for text in [
        "forbid (principal == ?principal, action, resource) when { context has extra };",
        "forbid (principal is User in ?principal, action, resource) when { context has extra };",
    ] {
        let f = of(text).unwrap_err();
        assert!(f.rule.contains("context.extra"), "{f}");
    }
}

#[test]
fn a_file_may_leave_the_schema_out() {
    for (payload, ok) in [
        (r#"{"policies":{}}"#, true),
        (r#"{"schema":"entity Other;","policies":{}}"#, true),
        (r#"{"schema":1,"policies":{}}"#, false),
        (r#"{"schema":""}"#, false),
        (r#"{"policies":{},"fields":{}}"#, false),
    ] {
        assert_eq!(
            Bundle::parse_rules(payload.as_bytes()).is_ok(),
            ok,
            "{payload}"
        );
    }
    assert!(Bundle::parse(br#"{"policies":{}}"#).is_err());
}
