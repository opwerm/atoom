//! A request that holds a name the contract does not have is refused, not served as if the name were not there: a misspelled or a
//! newer condition, dropped in silence, gives a wider or another answer than the caller asked for (record 0104).
//!
//! The name is an undeclared field, or an undeclared value of an enum, at any depth, in JSON and in binary, in a unary call and in
//! every message of a stream. Map keys are data, and both spellings of a declared field are known (`time_ms`, `timeMs`). The refusal
//! is `invalid_argument` with the reason [`REASON_UNKNOWN_NAME`]; its `field_path` is where the name stands, and never holds a value.
//! A client goes on ignoring what it does not know in an answer.
//!
//! [`serve`](crate::serve), [`serve_tls`](crate::serve_tls) and [`in_process`](crate::in_process) add [`UnknownNames`] to every
//! service they make; a host that makes a `ConnectRpcService` of its own adds it itself, as it adds [`NoEcho`](crate::NoEcho). It
//! runs after the guard, so a caller that the guard turns away learns nothing of the contract, and before the host's own
//! interceptors, so that they decide nothing from a request that is refused. In process there is no guard: a host's rule of who
//! may call is one of those interceptors, and does not see a call that is refused here.
//!
//! A `google.protobuf.Any` is not opened, in JSON or in binary: no contract of atoom has one, and a host that has one checks what
//! it unpacks.

use std::sync::{Arc, LazyLock, OnceLock};

use atoom_common::refusal;
use buffa_descriptor::{DescriptorPool, MessageIndex, PoolError};
use connectrpc::interceptor::{
    Interceptor, Next, NextStream, PayloadStream, StreamRequest, StreamResponse, UnaryRequest,
    UnaryResponse, async_trait,
};
use connectrpc::{CodecFormat, ConnectError, ErrorCode, Payload};
use futures::StreamExt;

use self::walk::Verdict;

mod walk;

/// The reason word of a request that holds a name the contract does not have.
pub const REASON_UNKNOWN_NAME: &str = "unknown_name";

/// The packages whose contracts promise that a served request stays served (record 0079): lenient until the host says otherwise.
const LENIENT: [&str; 2] = ["atoom.key.v1alpha1", "atoom.seal.v1alpha1"];

/// The contracts of this repository, as `build.rs` describes them.
static CONTRACTS: LazyLock<DescriptorPool> = LazyLock::new(|| {
    DescriptorPool::decode(include_bytes!(concat!(env!("OUT_DIR"), "/contracts.bin")))
        .expect("the descriptor set the build made")
});

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
enum Mode {
    /// Every contract but those of [`LENIENT`].
    #[default]
    Refuse,
    RefuseEvery,
    Accept,
}

/// The rule on unknown names: an interceptor, and a setting of a server ([`ServerConfig::with_unknown_names`](crate::ServerConfig),
/// as of `TlsConfig` and `InProcessConfig`).
///
/// The default refuses them in every contract of atoom but `atoom.key.v1alpha1` and `atoom.seal.v1alpha1`. It knows a method by
/// its description: a contract of the host's own is checked only when the host gives its descriptor set
/// ([`UnknownNames::with_contracts`]), and a method with no description is left as it is.
#[derive(Clone, Default)]
pub struct UnknownNames {
    mode: Mode,
    own: Vec<Arc<DescriptorPool>>,
}

/// The mode, and how many sets of the host's own: not the descriptions, which are long.
impl std::fmt::Debug for UnknownNames {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("UnknownNames")
            .field("mode", &self.mode)
            .field("own_contracts", &self.own.len())
            .finish()
    }
}

impl UnknownNames {
    /// The switch that turns the rule off: unknown names are ignored, as before.
    #[must_use]
    pub fn accept() -> Self {
        Self {
            mode: Mode::Accept,
            own: Vec::new(),
        }
    }

    /// The rule for every contract, `key` and `seal` too.
    #[must_use]
    pub fn refuse_in_every_contract() -> Self {
        Self {
            mode: Mode::RefuseEvery,
            own: Vec::new(),
        }
    }

    /// The same rule, over contracts of the host's own too: `set` is an encoded `google.protobuf.FileDescriptorSet` with its
    /// imports, as `protoc --include_imports --descriptor_set_out` or `connectrpc_build`'s `emit_descriptor_set` writes it.
    ///
    /// # Errors
    ///
    /// When `set` is not a descriptor set that stands by itself.
    pub fn with_contracts(mut self, set: &[u8]) -> Result<Self, PoolError> {
        self.own.push(Arc::new(DescriptorPool::decode(set)?));
        Ok(self)
    }

    /// The description of the method at `path` (`/package.Service/Method`), when the rule holds for it.
    fn method(&self, path: Option<&str>) -> Option<Method<'_>> {
        if self.mode == Mode::Accept {
            return None;
        }
        let (service, method) = path?.strip_prefix('/')?.split_once('/')?;
        if self.mode == Mode::Refuse
            && service
                .rsplit_once('.')
                .is_some_and(|(package, _)| LENIENT.contains(&package))
        {
            return None;
        }
        let contracts: &DescriptorPool = &CONTRACTS;
        self.own
            .iter()
            .map(AsRef::as_ref)
            .chain([contracts])
            .find_map(|pool| {
                let m = pool.service_by_name(service)?.method(method)?;
                Some(Method {
                    pool,
                    input: m.input(),
                    both_ways: m.is_client_streaming() && m.is_server_streaming(),
                })
            })
    }
}

#[derive(Clone, Copy)]
struct Method<'a> {
    pool: &'a DescriptorPool,
    input: MessageIndex,
    both_ways: bool,
}

/// The refusal of one request message, if it has one.
fn check(
    pool: &DescriptorPool,
    input: MessageIndex,
    message: &Payload,
) -> Result<(), ConnectError> {
    let verdict = match message.format() {
        CodecFormat::Json => walk::json(pool, input, message.bytes()),
        CodecFormat::Proto => walk::binary(pool, input, message.bytes()),
        // A third encoding would not be checked: refuse what cannot be read here.
        _ => return Err(ConnectError::unimplemented("an encoding that is not known")),
    };
    match verdict {
        Verdict::Pass => Ok(()),
        Verdict::Unknown(path) => Err(refusal::new(
            ErrorCode::InvalidArgument,
            REASON_UNKNOWN_NAME,
            &path,
        )),
        // Deeper than any contract goes: a request that is not of its schema.
        Verdict::Deep => Err(refusal::new(ErrorCode::InvalidArgument, "schema", "")),
    }
}

#[async_trait]
impl Interceptor for UnknownNames {
    async fn intercept_unary(
        &self,
        req: UnaryRequest,
        next: Next<'_>,
    ) -> Result<UnaryResponse, ConnectError> {
        if let Some(m) = self.method(req.ctx.path()) {
            check(m.pool, m.input, &req.payload)?;
        }
        next.run(req).await
    }

    async fn intercept_streaming(
        &self,
        req: StreamRequest,
        inbound: PayloadStream,
        next: NextStream<'_>,
    ) -> Result<StreamResponse, ConnectError> {
        let Some(m) = self.method(req.ctx.path()) else {
            return next.run(req, inbound).await;
        };
        // The stream outlives this frame: it keeps the pool alive for itself.
        let pool = self
            .own
            .iter()
            .find(|p| std::ptr::eq(&***p, m.pool))
            .cloned();
        let input = m.input;
        // The first refusal of this call. A handler that drops the error of its stream does not answer as if all was well.
        let refused = Arc::new(OnceLock::<ConnectError>::new());
        let seen = Arc::clone(&refused);
        let mut inbound: PayloadStream = Box::pin(inbound.map(move |item| {
            let message = item?;
            let pool: &DescriptorPool = match &pool {
                Some(own) => own,
                None => &CONTRACTS,
            };
            check(pool, input, &message).map_err(|e| seen.get_or_init(|| e).clone())?;
            Ok(message)
        }));
        // Where the caller sends before it hears, the first message is read before the handler starts, so that a request with an
        // unknown name in it never reaches one. A call of both ways may wait for an answer first, and is not held.
        if !m.both_ways {
            // Fused: a stream that has ended here is not asked again.
            let mut rest = inbound.fuse();
            let first = rest.next().await;
            if let Some(e) = refused.get() {
                return Err(e.clone());
            }
            inbound = Box::pin(futures::stream::iter(first).chain(rest));
        }
        let response = next.run(req, inbound).await;
        if let Some(e) = refused.get() {
            return Err(e.clone());
        }
        Ok(response?.map_body(|body| -> PayloadStream {
            // A refusal of a message read while the answer goes out ends the answer.
            let mut told = false;
            let last = futures::stream::poll_fn(move |_| {
                let e = (!told).then(|| refused.get().cloned()).flatten();
                told = true;
                std::task::Poll::Ready(e.map(Err))
            });
            Box::pin(body.chain(last))
        }))
    }
}

#[cfg(test)]
mod tests;
