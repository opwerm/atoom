//! Where a program was started: as a function of AWS Lambda, as an extension beside one, or anywhere else (record 0085). The twin of the Go
//! package `atoom.id/common/place`, over the same table. Only a main asks: a driver, a block or a library never does (record 0021).

use std::path::Path;

/// The variable in which Lambda gives a function or an extension the address (host:port) of its APIs.
pub const RUNTIME_API_ENV: &str = "AWS_LAMBDA_RUNTIME_API";

/// Where a program was started.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Place {
    /// Every place that is not Lambda. There the command line says everything.
    Elsewhere,
    /// The runtime of a function.
    LambdaFunction,
    /// A program beside a function, started from `/opt/extensions`.
    LambdaExtension,
}

/// The directory that Lambda starts extensions from, and nothing else.
const EXTENSIONS: &str = "/opt/extensions";

/// The place of this process.
pub fn here() -> Place {
    let program = std::env::args_os().next().unwrap_or_default();
    from(Path::new(&program), |name| {
        std::env::var_os(name).is_some_and(|v| !v.is_empty())
    })
}

/// [`here`] over another program name (the first word of the command line) and another answer to "is this variable set". Lambda reserves
/// all three variables, so nobody can set them in the configuration of a function. On Lambda a program started from the directory of the
/// extensions is one, whatever the variables say: AWS's base images set `LAMBDA_TASK_ROOT` for every process. One of the last two is
/// enough for a function, because a function from another image may lack `LAMBDA_TASK_ROOT`.
pub fn from(program: &Path, set: impl Fn(&str) -> bool) -> Place {
    if !set(RUNTIME_API_ENV) {
        Place::Elsewhere
    } else if program.parent() == Some(Path::new(EXTENSIONS)) {
        Place::LambdaExtension
    } else if set("_HANDLER") || set("LAMBDA_TASK_ROOT") {
        Place::LambdaFunction
    } else {
        Place::LambdaExtension
    }
}

/// The arguments that an environment variable holds: a JSON array of strings, or nothing. The error names the variable, not its value.
pub fn parse_args(variable: &str, value: &str) -> Result<Vec<String>, String> {
    if value.trim().is_empty() {
        return Ok(Vec::new());
    }
    serde_json::from_str(value).map_err(|_| format!("{variable} is not a JSON array of strings"))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn table() -> serde_json::Value {
        serde_json::from_str(include_str!("../testdata/place.json")).unwrap()
    }

    fn strings(v: &serde_json::Value) -> Vec<String> {
        let all = v.as_array().map(Vec::as_slice).unwrap_or_default();
        all.iter().map(|s| s.as_str().unwrap().to_owned()).collect()
    }

    #[test]
    fn places() {
        let table = table();
        let rows = table["places"].as_array().unwrap();
        assert!(!rows.is_empty());
        for row in rows {
            let set = strings(&row["set"]);
            let want = match row["place"].as_str().unwrap() {
                "elsewhere" => Place::Elsewhere,
                "lambda-function" => Place::LambdaFunction,
                "lambda-extension" => Place::LambdaExtension,
                other => panic!("{other}"),
            };
            let program = Path::new(row["program"].as_str().unwrap_or_default());
            assert_eq!(from(program, |k| set.iter().any(|s| s == k)), want, "{row}");
        }
    }

    #[test]
    fn args() {
        let table = table();
        let rows = table["args"].as_array().unwrap();
        assert!(!rows.is_empty());
        for row in rows {
            let got = parse_args("X_ARGS", row["value"].as_str().unwrap());
            if row["error"].as_bool().unwrap_or_default() {
                assert!(got.is_err(), "{row}");
            } else {
                assert_eq!(got, Ok(strings(&row["args"])), "{row}");
            }
        }
    }
}
