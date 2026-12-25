//! A JSON request the server cannot read is refused with an error that holds no value of it (`atoom_socket::NoEcho`). The other
//! shapes of a request are tested in `atoom-socket`.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use atoom_socket::{check_no_echo, in_process};
use atoom_store_memory::MemoryEngine;

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_malformed_request_is_not_echoed() {
    let client = in_process(MemoryEngine::new().router());
    for procedure in [
        "/atoom.store.v1alpha1.ItemService/Get",
        "/atoom.store.v1alpha1.ItemService/Transact",
    ] {
        check_no_echo(client.clone(), procedure)
            .await
            .expect(procedure);
    }
}
