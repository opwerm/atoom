//! The list of the limits, `common/testdata/limits.json`, compared with the code. The Go test is `socket/table_linux_test.go`.

use std::collections::BTreeMap;
use std::time::Duration;

use serde_json::Value;

use crate::gate::{self, Gate};
use crate::limits::{self, Limits};
use crate::{ServerConfig, TlsConfig, accept, net, server};

fn millis(d: Duration) -> u64 {
    u64::try_from(d.as_millis()).unwrap()
}

/// The entries of one part of the list, by name.
fn entries(part: &str) -> BTreeMap<String, Value> {
    let list: Value =
        serde_json::from_str(include_str!("../../common/testdata/limits.json")).unwrap();
    list[part]
        .as_array()
        .unwrap()
        .iter()
        .map(|e| (e["name"].as_str().unwrap().to_owned(), e.clone()))
        .collect()
}

#[test]
fn the_settings_are_those_of_the_list() {
    let unix = ServerConfig::new("s");
    let network = TlsConfig::new("", "", "");
    let gate = Gate::new(0, Duration::ZERO, gate::PLACE_HOLD, gate::CHECK_ALLOWANCE);
    let defaults = [
        ("streams_network", u64::from(network.max_concurrent_streams)),
        ("streams_unix", u64::from(unix.max_concurrent_streams)),
        ("frame", u64::from(network.max_frame_size)),
        ("answer_time", millis(network.answer_timeout)),
        ("receive_window", u64::from(network.receive_window)),
        ("max_unaccepted", gate.max as u64),
        ("accept_time", millis(gate.timeout.unwrap())),
        ("read_message", network.read_max_bytes as u64),
        ("default_deadline", millis(network.default_deadline)),
    ];
    let list = entries("settings");
    assert_eq!(list.len(), defaults.len());
    for (name, got) in defaults {
        let e = &list[name];
        let want = e.get("default_rust").unwrap_or(&e["default"]);
        assert_eq!(want.as_u64(), Some(got), "{name}");
    }
    assert_eq!(unix.max_frame_size, network.max_frame_size);
    assert_eq!(unix.answer_timeout, network.answer_timeout);
    assert_eq!(unix.read_max_bytes, network.read_max_bytes);
    assert_eq!(unix.default_deadline, network.default_deadline);

    let bound = |name: &str, key: &str| u32::try_from(list[name][key].as_u64().unwrap()).unwrap();
    let made = |streams, frame| {
        Limits::new(
            streams,
            frame,
            Duration::ZERO,
            limits::REFUSAL_TIMEOUT,
            limits::DEFAULT_MAX_CONCURRENT_STREAMS,
        )
    };
    for name in ["streams_network", "streams_unix"] {
        assert!(made(bound(name, "least"), 0).is_ok(), "{name}");
        assert!(made(bound(name, "greatest"), 0).is_ok(), "{name}");
        assert!(made(bound(name, "greatest") + 1, 0).is_err(), "{name}");
    }
    assert!(made(0, bound("frame", "least")).is_ok());
    assert!(made(0, bound("frame", "greatest")).is_ok());
    assert!(made(0, bound("frame", "least") - 1).is_err());
    assert!(made(0, bound("frame", "greatest") + 1).is_err());
    assert_eq!(bound("receive_window", "least"), limits::MIN_RECEIVE_WINDOW);
    assert_eq!(
        bound("receive_window", "greatest"),
        limits::MAX_RECEIVE_WINDOW
    );
    let least = bound("max_unaccepted", "least");
    let gate = Gate::new(
        i32::try_from(least).unwrap(),
        Duration::MAX,
        gate::PLACE_HOLD,
        gate::CHECK_ALLOWANCE,
    );
    assert_eq!(gate.max as u64, u64::from(least));
    assert_eq!(gate.timeout, None);
    let off = Gate::new(-1, Duration::ZERO, gate::PLACE_HOLD, gate::CHECK_ALLOWANCE);
    assert_eq!(off.max, 0);
}

#[test]
fn the_fixed_limits_are_those_of_the_list() {
    assert_eq!(net::GRACE, server::GRACE);
    // The same time on both listeners.
    assert_eq!(ServerConfig::new("s").head_timeout, net::HANDSHAKE_TIMEOUT);
    assert_eq!(accept::LOG_EVERY, gate::LOG_EVERY);
    let fixed = [
        ("refused_call_time", Some(millis(limits::REFUSAL_TIMEOUT))),
        ("idle_time", Some(millis(net::IDLE_TIMEOUT))),
        (
            "handshake_and_head_time",
            Some(millis(net::HANDSHAKE_TIMEOUT)),
        ),
        (
            "header_block_network",
            Some(u64::from(net::MAX_HEADER_BYTES)),
        ),
        (
            "http1_head_network",
            Some(u64::from(net::MAX_HEAD_BYTES_HTTP1)),
        ),
        ("http1_head_unix", Some(server::WRITE_BUFFER_BYTES as u64)),
        ("answer_piece_http2", Some(limits::PIECE as u64)),
        ("answer_piece_http1", Some(limits::PIECE as u64)),
        ("unsent_bytes", Some(u64::from(net::UNSENT_LOWAT))),
        (
            "calls_of_one_unaccepted",
            Some(u64::from(gate::CALLS_OF_ONE)),
        ),
        ("bytes_of_one_unaccepted", Some(gate::BYTES_OF_ONE as u64)),
        ("checking_allowance", Some(millis(gate::CHECK_ALLOWANCE))),
        ("place_kept", Some(millis(gate::PLACE_HOLD))),
        ("line_per_place", Some(gate::LINE_PER_PLACE as u64)),
        ("line_share_of_files", Some(gate::LINE_SHARE_OF_FILES)),
        ("line_at_least", Some(gate::LINE_AT_LEAST as u64)),
        ("line_without_a_file_limit", None),
        ("listen_queue", Some(u64::from(net::BACKLOG))),
        ("accept_pause_first", Some(millis(accept::FIRST_PAUSE))),
        ("accept_pause_longest", Some(millis(accept::LONGEST_PAUSE))),
        ("log_interval", Some(millis(accept::LOG_EVERY))),
        ("leave_time", Some(millis(net::GO_AWAY))),
        ("shutdown_grace", Some(millis(net::GRACE))),
    ];
    let list = entries("fixed");
    assert_eq!(list.len(), fixed.len());
    for (name, got) in fixed {
        let e = &list[name];
        let want = e.get("rust").unwrap_or(&e["value"]);
        assert_eq!(want.as_u64(), got, "{name}");
    }
}
